// Package admin implements the admin console business logic (DESIGN §16):
// operator login (JWT), 普通用户 (license) CRUD, MD5 凭证生成与轮换, 审计查询。
// v0.6 起无额度配置; v0.7 起新增手机号/密钥时间字段并移除 IP 白名单 (IP 准入交由
// 阿里云 ECS 安全组)。
package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/datahub/relay/internal/common/jwt"
	"github.com/datahub/relay/internal/domain/allowlist"
	"github.com/datahub/relay/internal/domain/model"
	"github.com/datahub/relay/internal/domain/port"
	"github.com/datahub/relay/internal/domain/report"
)

var (
	ErrInvalidCredentials = errors.New("用户名或密码错误")
	ErrUserNotFound       = errors.New("用户不存在")
	ErrValidation         = errors.New("参数校验失败")
	// ErrUpstreamCallsUnavailable：未装配逐源明细仓储（或未给 requestId）时的下钻请求。
	ErrUpstreamCallsUnavailable = errors.New("逐源明细不可用")
)

// Config holds admin session knobs.
type Config struct {
	JWTSecret string
	TokenTTL  time.Duration
}

// Service coordinates the admin repositories. route 标记本后台服务的路由作用域
// (x1/v9/v8/zlf/blk)：用户列表/CRUD 作用于该路由所属域的共享 license，但统计
// (成功查得数/调用次数) 与操作日志按 route 独立 (共享 license 的 v8/v9 互不影响)。
type Service struct {
	route  string
	admins port.AdminUserRepository
	users  port.UserAdminRepository
	audits port.AuditRepository
	// calls 是逐源明细仓储（upstream_call），供审计按源下钻；可为 nil。
	calls port.UpstreamCallRepository
	// reports 生成出账/对账 Excel；可为 nil（导出接口返回不可用）。
	reports *report.Service
	cfg     Config
	// onLicenseChange 在用户被修改/删除/轮换密钥后回调（参数为 appKey），用于
	// 即时失效鉴权层的 license 缓存（auth.Service.Invalidate），保证停用/换钥
	// 不必等缓存 TTL 过期。可为 nil。
	onLicenseChange func(appKey string)
	// allowGate 是全局上游白名单闸；可为 nil（接口返回不可用）。
	allowGate *allowlist.Gate
}

func New(route string, admins port.AdminUserRepository, users port.UserAdminRepository, audits port.AuditRepository, cfg Config) *Service {
	if cfg.TokenTTL <= 0 {
		cfg.TokenTTL = 8 * time.Hour
	}
	return &Service{route: route, admins: admins, users: users, audits: audits, cfg: cfg}
}

// WithLicenseChangeHook 注册 license 变更回调（装配层接 auth 缓存失效）。
func (s *Service) WithLicenseChangeHook(fn func(appKey string)) *Service {
	s.onLicenseChange = fn
	return s
}

// WithUpstreamAllowGate 挂接全局上游白名单闸，供管理页开关。
func (s *Service) WithUpstreamAllowGate(g *allowlist.Gate) *Service {
	s.allowGate = g
	return s
}

// GetUpstreamAllowlist 返回开关状态与名单统计。
func (s *Service) GetUpstreamAllowlist() (*model.UpstreamAllowlistView, error) {
	if s.allowGate == nil {
		return nil, errors.New("上游白名单未装配")
	}
	v := s.allowGate.View()
	return &v, nil
}

// SetUpstreamAllowlistEnabled 热切换全局上游白名单开关，并写一条审计记录。
func (s *Service) SetUpstreamAllowlistEnabled(ctx context.Context, enabled bool, operator string) (*model.UpstreamAllowlistView, error) {
	if s.allowGate == nil {
		return nil, errors.New("上游白名单未装配")
	}
	before := s.allowGate.Enabled()
	if err := s.allowGate.SetEnabled(ctx, enabled); err != nil {
		return nil, err
	}
	if s.audits != nil {
		msg := fmt.Sprintf("上游白名单开关: %v → %v (operator=%s)", before, enabled, operator)
		_ = s.audits.AppendAudit(ctx, &model.AuditRecord{
			RequestID: fmt.Sprintf("admin-allowlist-%d", time.Now().UnixNano()),
			Version:   s.route,
			AppKey:    "admin",
			BusiMsg:   msg,
			ErrMsg:    msg,
			CreatedAt: time.Now(),
		})
	}
	v := s.allowGate.View()
	return &v, nil
}

// notifyLicenseChange 触发变更回调（nil 安全）。
func (s *Service) notifyLicenseChange(appKey string) {
	if s.onLicenseChange != nil {
		s.onLicenseChange(appKey)
	}
}

// --- §16.1 auth ---

// BootstrapAdmin creates the initial admin from config if it does not exist.
func (s *Service) BootstrapAdmin(ctx context.Context, username, password string) error {
	if username == "" || password == "" {
		return nil
	}
	existing, err := s.admins.FindAdmin(ctx, username)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	return s.admins.PutAdmin(ctx, &model.AdminUser{
		Username:     username,
		PasswordHash: HashPassword(password),
		Role:         "ADMIN",
		CreatedAt:    time.Now(),
	})
}

// Login verifies credentials and returns a signed JWT + expiry (unix seconds).
func (s *Service) Login(ctx context.Context, username, password string) (string, int64, error) {
	a, err := s.admins.FindAdmin(ctx, username)
	if err != nil {
		return "", 0, err
	}
	if a == nil || !VerifyPassword(password, a.PasswordHash) {
		return "", 0, ErrInvalidCredentials
	}
	return jwt.Sign(s.cfg.JWTSecret, a.Username, s.cfg.TokenTTL)
}

// VerifyToken validates a bearer token and returns the subject (username).
func (s *Service) VerifyToken(token string) (string, error) {
	c, err := jwt.Verify(s.cfg.JWTSecret, token)
	if err != nil {
		return "", err
	}
	return c.Sub, nil
}

// --- §16.2 user management ---

// CreateUserInput is the new-user payload from the admin UI.
type CreateUserInput struct {
	Name   string
	Mobile string
}

// CreateUserResult returns the created user plus the one-time plaintext secret.
type CreateUserResult struct {
	User   *model.UserDetail `json:"user"`
	Secret string            `json:"secret"` // 仅本次返回, 之后不可读
}

func (s *Service) ListUsers(ctx context.Context) ([]*model.UserDetail, error) {
	return s.users.ListUsers(ctx, s.route)
}

// SearchUsers filters users by uuid(appKey)/名称/手机号 substring.
func (s *Service) SearchUsers(ctx context.Context, keyword string) ([]*model.UserDetail, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return s.users.ListUsers(ctx, s.route)
	}
	return s.users.SearchUsers(ctx, keyword, s.route)
}

func (s *Service) GetUser(ctx context.Context, licenseID string) (*model.UserDetail, error) {
	u, err := s.users.GetUser(ctx, licenseID, s.route)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrUserNotFound
	}
	return u, nil
}

func (s *Service) CreateUser(ctx context.Context, in CreateUserInput) (*CreateUserResult, error) {
	secret := GenerateSecret()
	now := time.Now()
	detail := &model.UserDetail{
		LicenseID:       "LIC-" + strings.ToUpper(randAlpha(10)),
		AppKey:          GenerateAppKey(),
		Name:            strings.TrimSpace(in.Name),
		Mobile:          strings.TrimSpace(in.Mobile),
		Status:          "ACTIVE",
		ClientUUID:      randAlpha(24),
		SecretCreatedAt: now,
		ValidTo:         now.AddDate(10, 0, 0), // 与存储层 3650 天授权期一致
		CreatedAt:       now,
	}
	if err := s.users.CreateUser(ctx, detail, secret); err != nil {
		return nil, err
	}
	return &CreateUserResult{User: detail, Secret: secret}, nil
}

// UpdateUserInput carries the editable fields (empty value = leave unchanged)。
// Rates 为 nil 时不改合同价；非 nil 时整份覆盖（某档填 0 = 该档走全局缺省费率）。
// AllowInvoice / AllowTax 为 nil 时不改对应接口开关。
type UpdateUserInput struct {
	Status       string
	Mobile       string
	Rates        *model.FeeRates
	AllowInvoice *bool
	AllowTax     *bool
	// AllowlistExempt 为 nil 时不改「解除白名单限制」开关。
	AllowlistExempt *bool
	// SyPrivileged 为 nil 时不改「税友特权」开关。
	SyPrivileged *bool
}

func (s *Service) UpdateUser(ctx context.Context, licenseID string, in UpdateUserInput) (*model.UserDetail, error) {
	cur, err := s.users.GetUser(ctx, licenseID, s.route)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, ErrUserNotFound
	}
	status := in.Status
	if status == "" {
		status = cur.Status
	}
	mobile := strings.TrimSpace(in.Mobile)
	if mobile == "" {
		mobile = cur.Mobile
	}
	if err := s.users.UpdateUser(ctx, licenseID, status, mobile); err != nil {
		return nil, err
	}
	if in.Rates != nil {
		if err := s.users.SetRates(ctx, licenseID, *in.Rates); err != nil {
			return nil, err
		}
	}
	if in.AllowInvoice != nil || in.AllowTax != nil {
		invoice, tax := cur.AllowInvoice, cur.AllowTax
		if in.AllowInvoice != nil {
			invoice = *in.AllowInvoice
		}
		if in.AllowTax != nil {
			tax = *in.AllowTax
		}
		if err := s.users.SetDimSwitch(ctx, licenseID, invoice, tax); err != nil {
			return nil, err
		}
	}
	if in.AllowlistExempt != nil {
		if err := s.users.SetAllowlistExempt(ctx, licenseID, *in.AllowlistExempt); err != nil {
			return nil, err
		}
	}
	if in.SyPrivileged != nil {
		if err := s.users.SetSyPrivileged(ctx, licenseID, *in.SyPrivileged); err != nil {
			return nil, err
		}
	}
	s.notifyLicenseChange(cur.AppKey)
	return s.users.GetUser(ctx, licenseID, s.route)
}

func (s *Service) DeleteUser(ctx context.Context, licenseID string) error {
	cur, err := s.users.GetUser(ctx, licenseID, s.route)
	if err != nil {
		return err
	}
	if cur == nil {
		return ErrUserNotFound
	}
	if err := s.users.DeleteUser(ctx, licenseID); err != nil {
		return err
	}
	s.notifyLicenseChange(cur.AppKey)
	return nil
}

// RotateSecret regenerates the user's secret and returns the new plaintext once.
func (s *Service) RotateSecret(ctx context.Context, licenseID string) (string, error) {
	cur, err := s.users.GetUser(ctx, licenseID, s.route)
	if err != nil {
		return "", err
	}
	if cur == nil {
		return "", ErrUserNotFound
	}
	secret := GenerateSecret()
	if err := s.users.RotateSecret(ctx, licenseID, secret); err != nil {
		return "", err
	}
	s.notifyLicenseChange(cur.AppKey)
	return secret, nil
}

// --- §16.3 audits ---

func (s *Service) ListAudits(ctx context.Context, f model.AuditFilter) ([]*model.AuditRecord, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	// 按本后台服务的路由作用域过滤：共享 license 的 v8/v9 操作日志互不混淆。
	f.Version = s.route
	return s.audits.ListAudits(ctx, f)
}

func (s *Service) CountAudits(ctx context.Context, f model.AuditFilter) (int64, error) {
	f.Version = s.route
	return s.audits.CountAudits(ctx, f)
}

// WithUpstreamCalls 挂接逐源明细仓储，开启审计的「按源下钻」。
func (s *Service) WithUpstreamCalls(r port.UpstreamCallRepository) *Service {
	s.calls = r
	return s
}

// ListUpstreamCalls 返回某次请求的逐源调用明细（成本对账的原子记录）：调了哪些源、
// 各自的上游订单号/请求号、耗时与成本，以及未调用的源和跳过的原因。
func (s *Service) ListUpstreamCalls(ctx context.Context, requestID string) ([]*model.UpstreamCallRecord, error) {
	if s.calls == nil {
		return nil, ErrUpstreamCallsUnavailable
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, ErrUpstreamCallsUnavailable
	}
	return s.calls.ListUpstreamCalls(ctx, model.UpstreamCallFilter{
		Version:   s.route,
		RequestID: requestID,
		Limit:     200,
	})
}

// --- §16.4 usage stats (按年/月/日 请求次数与成功次数) ---

// UsageStats 返回本路由作用域下、按 (用户, 时间桶) 聚合的请求/成功次数趋势。
// 默认粒度按日；Limit 兜底防止桶数过多。作用域 (version) 强制注入，杜绝越权。
func (s *Service) UsageStats(ctx context.Context, f model.StatsFilter) ([]*model.UsageStat, error) {
	switch f.Granularity {
	case model.GranularityYear, model.GranularityMonth, model.GranularityDay:
		// 合法粒度，保持不变。
	default:
		f.Granularity = model.GranularityDay
	}
	if f.Limit <= 0 || f.Limit > 2000 {
		f.Limit = 2000
	}
	f.Version = s.route
	return s.audits.UsageStats(ctx, f)
}

// SourceStats 下钻统计页的某一行（某用户 + 某时间桶）：该区间内各源分别查得/查无/
// 失败/未调用多少次。区间边界由调用方按桶标签算好，故此处不重复分桶。
// 未装配逐源明细仓储时返回 ErrUpstreamCallsUnavailable，由接口层降级为空列表——
// 统计主表来自 audit_log，不应因明细缺失而整页失败。
func (s *Service) SourceStats(ctx context.Context, f model.SourceStatFilter) ([]*model.SourceStat, error) {
	if s.calls == nil {
		return nil, ErrUpstreamCallsUnavailable
	}
	f.AppKey = strings.TrimSpace(f.AppKey)
	if f.AppKey == "" {
		return nil, ErrValidation
	}
	f.Version = s.route
	return s.calls.SourceStats(ctx, f)
}
