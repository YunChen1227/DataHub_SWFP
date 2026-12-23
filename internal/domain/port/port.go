// Package port declares the outbound interfaces (hexagonal "ports") the domain
// depends on. Infrastructure adapters implement them; the domain never imports
// infrastructure, keeping the dependency arrow pointing inward.
package port

import (
	"context"

	"github.com/datahub/relay/internal/domain/model"
)

// LicenseRepository loads license/identity rows (DESIGN §11.1).
type LicenseRepository interface {
	FindByAppKey(ctx context.Context, appKey string) (*model.LicenseView, error)
}

// QuotaRepository tracks per-route 统计 (DESIGN §7). 无额度限制，仅累计计数。
// 计数按 (licenseID, route) 独立：共享同一 license 的 v8/v9 各自独立统计。
// 所有累加必须原子，避免并发漏计。route = 路由名 (x1/v9/v8/zlf/blk)。
type QuotaRepository interface {
	// ServiceUsed returns the cumulative 成功查得数 (busiCode 10) for (license, route).
	ServiceUsed(ctx context.Context, licenseID, route string) (used int64, err error)
	// IncServiceUsed increments the 成功查得数 by 1 for (license, route).
	IncServiceUsed(ctx context.Context, licenseID, route string) error
	// TotalCalls returns the cumulative 调用上游次数 (CalledUpstream) for (license, route).
	TotalCalls(ctx context.Context, licenseID, route string) (calls int64, err error)
	// IncTotalCalls increments the 调用上游次数 by 1 for (license, route).
	IncTotalCalls(ctx context.Context, licenseID, route string) error

	// --- 计费口径（与上面的调用口径严格分开，互不换算）---
	// 免费期内的查询照常累加 ServiceUsed/TotalCalls，但不产生计费，所以
	// BillingCounters 与 ServiceUsed/TotalCalls 之间没有任何加减关系。

	// BillingCounters reads 该客户的计费统计：三档标准各自的计费笔数 + 累计应收。
	BillingCounters(ctx context.Context, licenseID, route string) (model.BillingCounters, error)
	// AddBilling 累加一笔计费：standard 对应档位的笔数 +1、累计应收 += amountFen。
	// 必须原子，避免并发漏计。standard 为 none 时不应调用。
	AddBilling(ctx context.Context, licenseID, route string, standard model.FeeStandard, amountFen int64) error
}

// LedgerRepository is the append-only billing台账 store (DESIGN §11.3).
type LedgerRepository interface {
	// FindByReqid returns the ledger for (appKey, route, reqid) or (nil, nil) if
	// absent. route 隔离共享 license 的 v8/v9 幂等键。
	FindByReqid(ctx context.Context, appKey, route, reqid string) (*model.Ledger, error)
	// Append inserts a new PENDING ledger and back-fills the assigned ID.
	Append(ctx context.Context, l *model.Ledger) error
	// Settle 终态化台账：状态 + 成功查得标记 + 计费标准/金额 + 上游成本与代表标识。
	Settle(ctx context.Context, id int64, s model.LedgerSettlement) error
	// ListByState powers the re-query worker and reconciliation job.
	ListByState(ctx context.Context, state model.BillingState, limit int) ([]*model.Ledger, error)
}

// UpstreamCallRepository 存「每个上游子源一行」的调用明细：一次 swfp 查询产生多行,
// 各带自己的上游订单号/请求号与成本，供向各家上游分别对账（1:N 关系装不进台账的
// 一对上游标识列，必须独立子表——设计_多源计费与上游对账 §2.1）。
type UpstreamCallRepository interface {
	AppendUpstreamCalls(ctx context.Context, calls []*model.UpstreamCallRecord) error
	ListUpstreamCalls(ctx context.Context, f model.UpstreamCallFilter) ([]*model.UpstreamCallRecord, error)
	// SourceStats 按源汇总某用户某区间内的调用结果分布，回答后台统计页的
	// 「这些请求是哪个源查成功的」。
	SourceStats(ctx context.Context, f model.SourceStatFilter) ([]*model.SourceStat, error)
}

// PayloadRepository 留存每次请求的原始数据（request_payload / upstream_payload）。
// AppendPayload 把请求行与其各源行一起写入，按 request_id（及 source_label）幂等：
// 已存在的行忽略，故失败后整条重放是安全的。
type PayloadRepository interface {
	AppendPayload(ctx context.Context, p *model.RequestPayload) error
}

// ReportRepository 为出账/对账导出取明细，按时间正序返回。
type ReportRepository interface {
	// DownstreamRows 返回区间内全部有效请求（credit_code <> ''：通过鉴权与参数校验、
	// 实际发起查询的请求，含查得/查无/上游失败），并带上免费期佐证与零数据判定。
	DownstreamRows(ctx context.Context, f model.ReportFilter) ([]*model.DownstreamRow, error)
	// UpstreamCalls 返回区间内某 provider 实际发出的调用（不含 skipped）。
	UpstreamCalls(ctx context.Context, f model.ReportFilter) ([]*model.UpstreamCallRow, error)
	// UpstreamHistory 返回某 provider 在 To 之前、针对给定税号集合的全部 ok 调用
	// （含源级零数据判定），供推算一年计费窗口。creditCodes 为空则不返回。
	UpstreamHistory(ctx context.Context, f model.ReportFilter, creditCodes []string) ([]*model.UpstreamHistoryRow, error)
}

// SubjectBillingRepository 实现「主体年度计费」的免费期状态机 (设计_主体年度计费.md)：
// 同一客户 + 同一社会信用代码 + 同一类目，首次查得计费一次，此后一年内免费。
//
// ApplyCoverage 是唯一的money-critical原子操作，实现方**必须**保证并发下「恰好一次
// 计费」：两个请求同时命中同一个尚未计费的主体时，只能有一个 verdict 的 Charged 为
// true。PG 实现依赖单条 INSERT ... ON CONFLICT DO UPDATE 的行级锁，不需要应用层锁。
//
// RecordCharge 与它分开是有意的：前者是必须原子的判定，后者是可重建的追加写流水
// （billing_charge 的每一列都能从 billing_ledger 恢复），失败只记日志不阻塞结算。
type SubjectBillingRepository interface {
	// ApplyCoverage 对 req.Got 里的每个类目判定并推进免费期窗口，返回逐类目结论。
	// Got 为空集时返回空结果且不写库（查无/失败不动窗口）。
	ApplyCoverage(ctx context.Context, req model.CoverageRequest) (*model.CoverageResult, error)
	// RecordCharge 追加一条计费事件；按 (licenseID, route, reqid) 幂等。
	RecordCharge(ctx context.Context, c *model.SubjectCharge) error
	// SubjectCoverage 读某主体两个类目的免费期状态（对客自查 + 后台）。
	SubjectCoverage(ctx context.Context, licenseID, route, creditCode string) (*model.SubjectCoverage, error)
	// CountActiveCoverage 返回该客户当前处于免费期的主体数（去重后的企业家数）。
	CountActiveCoverage(ctx context.Context, licenseID, route string) (int64, error)
}

// UpstreamPort talks to a data provider (DESIGN §6). The active provider is
// selected by the upstream Router (当前唯一伽马); each provider normalizes
// its native response into model.UpstreamResult.
type UpstreamPort interface {
	Query(ctx context.Context, req *model.UpstreamRequest) (*model.UpstreamResult, error)
	// Requery is the idempotent re-query by reqid (never double-charges).
	Requery(ctx context.Context, reqid string) (*model.RequeryResult, error)
}

// SecretProvider supplies the客户下游 MD5 secret from KMS/Vault (DESIGN §11.4);
// never logged. Upstream provider credentials are injected via process config.
type SecretProvider interface {
	AppSecret(ctx context.Context, licenseID string) (string, error)
}

// SignatureVerifier validates the client MD5 signature (DESIGN §8.1 / PDF §3.1).
type SignatureVerifier interface {
	Verify(req *model.SignedRequest, appSecret string) bool
}

// --- Admin console ports (DESIGN §16) ---

// AdminUserRepository stores operator accounts (DESIGN §16.1).
type AdminUserRepository interface {
	FindAdmin(ctx context.Context, username string) (*model.AdminUser, error)
	PutAdmin(ctx context.Context, a *model.AdminUser) error
}

// UserAdminRepository manages普通用户 (license) lifecycle + bound secret for the
// admin console (DESIGN §16.2). v0.7 起携带手机号；IP 准入交由阿里云 ECS 安全组。
type UserAdminRepository interface {
	// route 决定统计 (成功查得数/调用次数) 的作用域：共享 license 的 v8/v9 列表相同，
	// 但各用户的统计随 route 不同。license 本身 (CRUD) 与 route 无关。
	ListUsers(ctx context.Context, route string) ([]*model.UserDetail, error)
	// SearchUsers 按关键字匹配 appKey / 名称 / 手机号 (任一包含即命中)。
	SearchUsers(ctx context.Context, keyword, route string) ([]*model.UserDetail, error)
	GetUser(ctx context.Context, licenseID, route string) (*model.UserDetail, error)
	// CreateUser persists a new license + quota + bound secret (plaintext secret
	// is passed in; the adapter is responsible for at-rest encryption, §11.4).
	CreateUser(ctx context.Context, d *model.UserDetail, secret string) error
	UpdateUser(ctx context.Context, licenseID string, status string, mobile string) error
	// SetRates 更新该客户的三档合同价（单位分；某档 0 = 走全局缺省费率）。
	SetRates(ctx context.Context, licenseID string, rates model.FeeRates) error
	// SetDimSwitch 更新该客户的发票 / 税务接口开关（两项都开 = 开通票税）。
	SetDimSwitch(ctx context.Context, licenseID string, invoice, tax bool) error
	// SetAllowlistExempt 更新该客户的「解除白名单限制」开关（仅白名单模式生效）。
	SetAllowlistExempt(ctx context.Context, licenseID string, exempt bool) error
	// SetSyPrivileged 更新该客户的「税友特权」开关。
	SetSyPrivileged(ctx context.Context, licenseID string, privileged bool) error
	DeleteUser(ctx context.Context, licenseID string) error
	RotateSecret(ctx context.Context, licenseID, secret string) error
}

// AuditRepository is the append-only audit log store (DESIGN §16.3/§16.5).
type AuditRepository interface {
	AppendAudit(ctx context.Context, rec *model.AuditRecord) error
	ListAudits(ctx context.Context, f model.AuditFilter) ([]*model.AuditRecord, error)
	// CountAudits returns how many rows match f, ignoring Limit/Offset (分页总数)。
	CountAudits(ctx context.Context, f model.AuditFilter) (int64, error)
	// UsageStats aggregates request/success counts per (user, 时间桶) for the
	// admin 「按年/月/日」统计面板 (§16.4)。时间桶按北京时间 (+08:00) 归档。
	UsageStats(ctx context.Context, f model.StatsFilter) ([]*model.UsageStat, error)
}

// UpstreamAllowlistRepository 持久化全局上游白名单与运行时开关。
// 名单按 (credit_code, provider) 唯一；开关键为 upstream_allowlist_enabled。
type UpstreamAllowlistRepository interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
	ListAllowlist(ctx context.Context) ([]*model.UpstreamAllowEntry, error)
	// ReplaceAllowlist 用 entries 全量替换名单（事务内先清空再写入）。
	ReplaceAllowlist(ctx context.Context, entries []*model.UpstreamAllowEntry) error
}
