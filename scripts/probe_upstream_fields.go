//go:build ignore

// probe_upstream_fields: 一次性梳理「各上游返回的字段与值类型」的取证脚本。
//
// 做五件事，最终汇总成一个 Markdown 文件：
//  1. 访问数据库（config.aliyun.prod.yaml 的 versions.swfp.database），抓每个上游
//     最新一次「查得」(upstream_payload.status='ok') 的原始业务数据 raw_data，
//     并 join 出当时查的税号。
//  2. 用配置里的上游凭证，**直连**每个上游接口再查一次（用步骤 1 的命中税号），
//     记录查得返回（证通/凯盈云/惠众/税友各自的原始归一 range）。
//  3. 调一次**本地 aliyun 接口**（本机在跑、指向阿里云库的 relay HTTP API），
//     用阿里云 license（uuid+appSecret 加签）走正式契约链路，记录查得返回。
//  4. 伪造一个税号，直连上游 + 本地 aliyun 接口各打一次，记录查无返回。
//  5. 全部整理成 MD 落盘。
//
// 用法：
//
//	CONFIG_FILE=config.aliyun.prod.yaml go run ./scripts/probe_upstream_fields.go
//
// 可选环境变量：
//
//	RELAY_BASE_URL=http://127.0.0.1:8081   本地 relay 地址（缺省取 config.addr 的端口）
//	ALIYUN_UUID=j92eme33uipj               阿里云 license appKey（缺省用下方常量）
//	ALIYUN_APPSECRET=3d31...               阿里云 license appSecret（缺省用下方常量）
//	HIT_CREDIT_CODE=911101055695184024     指定「查得」用的税号（缺省取库里最新命中）
//	FAKE_CREDIT_CODE=91110000000000000A    伪造的「查无」税号
//	OUT=test_res/上游字段类型调研-<时间>.md 输出路径
//
// ⚠ 注意：步骤 2/3/4 会真的打生产上游并经正式链路计费/落库，请知悉成本与副作用。
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"

	"github.com/datahub/relay/internal/domain/auth"
	"github.com/datahub/relay/internal/domain/model"
	"github.com/datahub/relay/internal/infrastructure/upstream"
)

// 阿里云 license 凭证（可用环境变量覆盖）。用户提供，仅用于本地取证脚本调正式链路。
const (
	defaultAliyunUUID      = "j92eme33uipj"
	defaultAliyunAppSecret = "3d3107bafa25a8a451de06e5f70a1d27"
	defaultFakeCreditCode  = "91110000000000000A" // 18 位、构型合法但不存在的社会信用代码
	defaultConfigFile      = "config.aliyun.prod.yaml"
)

// 兜底命中税号（库里一个都查不到时才用；来自 direct_swfp_upstream.go 的样本）。
var fallbackHitCodes = []string{
	"911101055695184024",
	"914413035645245121",
	"91441303MA52HE1729",
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func fail(format string, a ...any) {
	fmt.Printf("FAIL: "+format+"\n", a...)
	os.Exit(1)
}

func def(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// ---- 配置解析（只取本脚本需要的字段，yaml 标签与 cmd/relay/config.go 一致）----

type fileUpstream struct {
	Kind            string `yaml:"kind"`
	BaseURL         string `yaml:"baseURL"`
	AppID           string `yaml:"appId"`
	AppSecret       string `yaml:"appSecret"`
	OrgCode         string `yaml:"orgCode"`
	AccessKeyID     string `yaml:"accessKeyId"`
	SecretAccessKey string `yaml:"secretAccessKey"`
	Product         string `yaml:"product"`
	Label           string `yaml:"label"`
	Token           string `yaml:"token"`
	AuthCode        string `yaml:"authCode"`
	AuthTimeBeg     string `yaml:"authTimeBeg"`
	AuthTimeEnd     string `yaml:"authTimeEnd"`
}

type fileDatabase struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Name     string `yaml:"name"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	SSLMode  string `yaml:"sslmode"`
}

type fileConfig struct {
	Addr     string `yaml:"addr"`
	Versions map[string]struct {
		Upstreams []fileUpstream `yaml:"upstreams"`
		Database  fileDatabase   `yaml:"database"`
	} `yaml:"versions"`
}

// upstreamClient 是四个上游 client 的公共方法（都实现 port.UpstreamPort 的 Query）。
type upstreamClient interface {
	Query(ctx context.Context, req *model.UpstreamRequest) (*model.UpstreamResult, error)
}

// builtUpstream 是一个可直连的上游条目。
type builtUpstream struct {
	provider string // entcredit | salesdata | ctax | sy
	label    string // invoice1/invoice2/tax1/tax2/sales/ctax/sy
	product  string // 证通产品码（其余为空）
	want     model.DimSet
	client   upstreamClient
}

// dbHit 是库里某个 (provider, source_label) 最新一次查得。
type dbHit struct {
	provider   string
	label      string
	creditCode string
	requestID  string
	at         time.Time
	raw        string // raw_data::text
}

func main() {
	configFile := env("CONFIG_FILE", defaultConfigFile)
	aliyunUUID := env("ALIYUN_UUID", defaultAliyunUUID)
	aliyunSecret := env("ALIYUN_APPSECRET", defaultAliyunAppSecret)
	fakeCode := env("FAKE_CREDIT_CODE", defaultFakeCreditCode)

	raw, err := os.ReadFile(configFile)
	if err != nil {
		fail("读取配置 %s: %v", configFile, err)
	}
	var fc fileConfig
	if err := yaml.Unmarshal(raw, &fc); err != nil {
		fail("解析配置 %s: %v", configFile, err)
	}
	swfp, ok := fc.Versions["swfp"]
	if !ok {
		fail("配置里没有 versions.swfp")
	}

	relayBase := env("RELAY_BASE_URL", defaultRelayBase(fc.Addr))
	out := env("OUT", filepath.Join("test_res",
		fmt.Sprintf("上游字段类型调研-%s.md", time.Now().Format("20060102-1504"))))

	fmt.Printf("== probe_upstream_fields ==\n")
	fmt.Printf("  config    : %s\n", configFile)
	fmt.Printf("  relay     : %s\n", relayBase)
	fmt.Printf("  aliyun uid: %s\n", aliyunUUID)
	fmt.Printf("  fake code : %s\n", fakeCode)
	fmt.Printf("  out       : %s\n\n", out)

	httpClient := &http.Client{
		Timeout:   90 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec
	}

	// --- 步骤 1：库里各上游最新查得 ---
	fmt.Println("[1/5] 抓数据库最新查得 ...")
	hits := loadLatestHits(swfp.Database)
	byLabel := map[string]dbHit{}
	byProvider := map[string]dbHit{}
	var newest dbHit
	for _, h := range hits {
		byLabel[h.label] = h
		if _, ok := byProvider[h.provider]; !ok {
			byProvider[h.provider] = h
		}
		if h.at.After(newest.at) {
			newest = h
		}
	}
	fmt.Printf("       命中 %d 个 (provider,label)\n", len(hits))

	// 查得用的税号：环境变量优先，否则库里最新命中，再否则兜底样本。
	hitCode := env("HIT_CREDIT_CODE", "")
	if hitCode == "" {
		hitCode = newest.creditCode
	}
	if hitCode == "" {
		hitCode = fallbackHitCodes[0]
	}

	// --- 构建各上游 client ---
	ups := buildUpstreams(swfp.Upstreams, httpClient)
	if len(ups) == 0 {
		fail("配置里没有可用的上游条目")
	}

	// 每个上游条目的命中税号：优先同 label，其次同 provider，再兜底。
	codeFor := func(u builtUpstream) string {
		if h, ok := byLabel[u.label]; ok && h.creditCode != "" {
			return h.creditCode
		}
		if h, ok := byProvider[u.provider]; ok && h.creditCode != "" {
			return h.creditCode
		}
		return hitCode
	}

	// --- 步骤 2：直连上游（查得）---
	fmt.Println("[2/5] 直连上游（查得）...")
	var directHit []callRecord
	for _, u := range ups {
		code := codeFor(u)
		directHit = append(directHit, callUpstream(u, code, "hit-"+u.label))
		fmt.Printf("       %-9s %-9s code=%s -> %s\n", u.provider, u.label, code, directHit[len(directHit)-1].summary())
	}

	// --- 步骤 3：本地 aliyun 接口（查得）---
	fmt.Println("[3/5] 本地 aliyun 接口（查得）...")
	relayHit := callRelay(httpClient, relayBase, aliyunUUID, aliyunSecret, hitCode)
	fmt.Printf("       creditCode=%s -> http=%d err=%v\n", hitCode, relayHit.httpStatus, relayHit.err)

	// --- 步骤 4：伪造税号（查无）---
	fmt.Println("[4/5] 伪造税号 直连上游 + 本地接口（查无）...")
	var directMiss []callRecord
	for _, u := range ups {
		directMiss = append(directMiss, callUpstream(u, fakeCode, "miss-"+u.label))
		fmt.Printf("       %-9s %-9s -> %s\n", u.provider, u.label, directMiss[len(directMiss)-1].summary())
	}
	relayMiss := callRelay(httpClient, relayBase, aliyunUUID, aliyunSecret, fakeCode)
	fmt.Printf("       relay fake=%s -> http=%d err=%v\n", fakeCode, relayMiss.httpStatus, relayMiss.err)

	// --- 步骤 5：写 MD ---
	fmt.Println("[5/5] 生成 Markdown ...")
	md := buildMarkdown(mdInput{
		configFile: configFile, relayBase: relayBase, aliyunUUID: aliyunUUID,
		hitCode: hitCode, fakeCode: fakeCode,
		hits: hits, ups: ups,
		directHit: directHit, relayHit: relayHit,
		directMiss: directMiss, relayMiss: relayMiss,
	})
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		fail("创建输出目录: %v", err)
	}
	if err := os.WriteFile(out, []byte(md), 0o644); err != nil {
		fail("写文件: %v", err)
	}
	fmt.Printf("\n已输出: %s\n", out)
}

func defaultRelayBase(addr string) string {
	port := strings.TrimPrefix(strings.TrimSpace(addr), ":")
	if port == "" || strings.Contains(port, "://") {
		return "http://127.0.0.1:8081"
	}
	// addr 形如 ":8081" 或 "0.0.0.0:8081"
	if i := strings.LastIndex(port, ":"); i >= 0 {
		port = port[i+1:]
	}
	return "http://127.0.0.1:" + port
}

// ---------------- 步骤 1：数据库 ----------------

func loadLatestHits(db fileDatabase) []dbHit {
	if db.Host == "" {
		fail("配置里没有 versions.swfp.database")
	}
	if db.Port == 0 {
		db.Port = 5432
	}
	if db.SSLMode == "" {
		db.SSLMode = "disable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dsn := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s connect_timeout=15",
		db.Host, db.Port, db.User, db.Password, db.Name, db.SSLMode)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		fail("连接数据库: %v", err)
	}
	defer conn.Close(ctx)
	for _, s := range []string{"SET default_transaction_read_only = on", "SET statement_timeout = '150s'"} {
		if _, err := conn.Exec(ctx, s); err != nil {
			fail("%s: %v", s, err)
		}
	}

	// 每个 (provider, source_label) 取最新一次查得；credit_code 优先取 request_payload，
	// 回落 audit_log（老记录可能只有 audit_log 有税号）。
	rows, err := conn.Query(ctx, `
SELECT DISTINCT ON (up.provider, up.source_label)
       up.provider,
       up.source_label,
       COALESCE(rp.credit_code, a.credit_code, '') AS credit_code,
       up.request_id,
       up.created_at,
       COALESCE(up.raw_data::text, '') AS raw
FROM upstream_payload up
LEFT JOIN request_payload rp ON rp.request_id = up.request_id
LEFT JOIN audit_log a        ON a.request_id = up.request_id
WHERE up.status = 'ok'
ORDER BY up.provider, up.source_label, up.created_at DESC`)
	if err != nil {
		fail("查询 upstream_payload: %v", err)
	}
	defer rows.Close()

	var out []dbHit
	for rows.Next() {
		var h dbHit
		if err := rows.Scan(&h.provider, &h.label, &h.creditCode, &h.requestID, &h.at, &h.raw); err != nil {
			fail("读取行: %v", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		fail("遍历结果: %v", err)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].provider != out[j].provider {
			return out[i].provider < out[j].provider
		}
		return out[i].label < out[j].label
	})
	return out
}

// ---------------- 构建上游 client ----------------

func buildUpstreams(entries []fileUpstream, httpClient *http.Client) []builtUpstream {
	var out []builtUpstream
	for i, e := range entries {
		label := e.Label
		if label == "" {
			label = fmt.Sprintf("%s%d", e.Kind, i+1)
		}
		var (
			client upstreamClient
			want   = model.AllDims() // sy/ctax 需要非空 Want；其余忽略
		)
		switch e.Kind {
		case upstream.ProviderEntCredit:
			client = upstream.NewEntCredit(upstream.EntCreditConfig{
				Endpoint:        e.BaseURL,
				OrgCode:         e.OrgCode,
				AccessKeyID:     e.AccessKeyID,
				SecretAccessKey: e.SecretAccessKey,
				Product:         e.Product,
			}, httpClient)
		case upstream.ProviderSalesData:
			client = upstream.NewSalesData(upstream.SalesDataConfig{
				BaseURL: e.BaseURL,
				AppID:   e.AppID,
				AppKey:  e.AppSecret,
			}, httpClient)
		case upstream.ProviderCTax:
			client = upstream.NewCTax(upstream.CTaxConfig{
				BaseURL: e.BaseURL,
				AppID:   e.AppID,
				Token:   e.Token,
			}, httpClient)
		case upstream.ProviderSy:
			client = upstream.NewSy(upstream.SyConfig{
				BaseURL:     e.BaseURL,
				AppID:       e.AppID,
				Token:       e.Token,
				AuthCode:    e.AuthCode,
				AuthTimeBeg: e.AuthTimeBeg,
				AuthTimeEnd: e.AuthTimeEnd,
			}, httpClient)
		default:
			fmt.Printf("  跳过未知上游 kind=%q label=%s\n", e.Kind, label)
			continue
		}
		out = append(out, builtUpstream{
			provider: e.Kind, label: label, product: e.Product, want: want, client: client,
		})
	}
	return out
}

// ---------------- 步骤 2/4：直连上游 ----------------

type callRecord struct {
	provider   string
	label      string
	creditCode string
	code       string // 归一后 001/999
	msg        string
	uid        string
	rangeJSON  string
	err        error
	// relay 专用
	httpStatus int
	respBody   string
}

func (r callRecord) summary() string {
	if r.err != nil {
		return "ERR " + r.err.Error()
	}
	switch r.code {
	case "001":
		return fmt.Sprintf("查得 (range %d 字节)", len(r.rangeJSON))
	case "999":
		return "查无"
	}
	return "code=" + r.code
}

func callUpstream(u builtUpstream, code, reqid string) callRecord {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rec := callRecord{provider: u.provider, label: u.label, creditCode: code}
	res, err := u.client.Query(ctx, &model.UpstreamRequest{
		CreditCode: code, Reqid: reqid, Want: u.want,
	})
	if err != nil {
		rec.err = err
		return rec
	}
	rec.code, rec.msg, rec.uid, rec.rangeJSON = res.Code, res.Msg, res.UID, res.Range
	return rec
}

// ---------------- 步骤 3/4：本地 aliyun 接口 ----------------

func callRelay(httpClient *http.Client, base, appKey, secret, code string) callRecord {
	rec := callRecord{provider: "relay", label: "querySrmxSWFP", creditCode: code}
	// 签名口径：对 body 非空字符串参数按参数名 ASCII 升序拼接 name+value，末尾加 secret，取小写 MD5。
	params := map[string]string{"creditCode": code, "dataType": "both"}
	bodyJSON, _ := json.Marshal(params)
	envelope := map[string]any{
		"appKey":         appKey,
		"sign":           auth.Sign(params, secret),
		"encryptionType": 0,
		"body":           json.RawMessage(bodyJSON),
	}
	payload, _ := json.Marshal(envelope)

	url := strings.TrimRight(base, "/") + "/v1/openapi/zlx/querySrmxSWFP"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		rec.err = err
		return rec
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		rec.err = fmt.Errorf("调用本地 relay 失败（是否已在 %s 启动？）: %w", base, err)
		return rec
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	rec.httpStatus = resp.StatusCode
	rec.respBody = string(respRaw)

	// 顺手解出 body.code 便于控制台摘要（不影响 MD 原样留存）。
	var parsed struct {
		Body *struct {
			Code string `json:"code"`
			Msg  string `json:"msg"`
			UID  string `json:"uid"`
		} `json:"body"`
	}
	if json.Unmarshal(respRaw, &parsed) == nil && parsed.Body != nil {
		rec.code, rec.msg, rec.uid = parsed.Body.Code, parsed.Body.Msg, parsed.Body.UID
	}
	return rec
}

// ---------------- 步骤 5：Markdown ----------------

type mdInput struct {
	configFile, relayBase, aliyunUUID string
	hitCode, fakeCode                 string
	hits                              []dbHit
	ups                               []builtUpstream
	directHit                         []callRecord
	relayHit                          callRecord
	directMiss                        []callRecord
	relayMiss                         callRecord
}

func providerCN(provider, label string) string {
	switch provider {
	case "entcredit":
		if strings.HasPrefix(label, "tax") {
			return "证通·税务聚合"
		}
		return "证通·发票聚合"
	case "salesdata":
		return "凯盈云·销项数据"
	case "ctax":
		return "惠众·税票数据查询C"
	case "sy":
		return "税友·包年"
	case "relay":
		return "本地 relay 契约接口"
	}
	return provider
}

func buildMarkdown(in mdInput) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }

	w("# 上游返回字段与值类型调研")
	w("")
	w("- 生成时间：%s", time.Now().Format("2006-01-02 15:04:05 -0700"))
	w("- 配置来源：`%s`（versions.swfp）", in.configFile)
	w("- 本地 relay：`%s`（阿里云 license uuid=`%s`）", in.relayBase, in.aliyunUUID)
	w("- 查得税号：`%s`　伪造查无税号：`%s`", in.hitCode, in.fakeCode)
	w("")
	w("> 说明：直连上游返回的是**各上游的原始归一 range**（契约映射前）；本地 relay 接口返回的是**契约映射后**的下游结构。两者对照即可核对字段改名/类型处理。")
	w("")

	// 一、数据库最新查得
	w("## 一、数据库：各上游最新一次查得（`upstream_payload.status='ok'`）")
	w("")
	if len(in.hits) == 0 {
		w("_库里没有查到任何 status='ok' 的 upstream_payload 记录。_")
	} else {
		w("| 上游 | provider | source_label | 税号 | request_id | 时间 | raw 字节 |")
		w("|---|---|---|---|---|---|---|")
		for _, h := range in.hits {
			w("| %s | %s | %s | `%s` | `%s` | %s | %d |",
				providerCN(h.provider, h.label), h.provider, h.label,
				orDash(h.creditCode), short(h.requestID, 24),
				h.at.Format("2006-01-02 15:04:05"), len(h.raw))
		}
		w("")
		for _, h := range in.hits {
			w("### %s（%s / %s）— 库内原始 raw_data", providerCN(h.provider, h.label), h.provider, h.label)
			w("")
			w("- 税号：`%s`　request_id：`%s`　时间：%s", orDash(h.creditCode), h.requestID, h.at.Format("2006-01-02 15:04:05"))
			w("")
			w("```json")
			w("%s", pretty(h.raw))
			w("```")
			w("")
		}
	}

	// 二、直连上游 查得
	w("## 二、直连上游接口：查得返回")
	w("")
	w("用上面命中的税号，拿配置里的上游凭证直接各打一次。range 为该上游归一后的原始业务 JSON。")
	w("")
	for _, r := range in.directHit {
		writeCallRecord(&b, r)
	}

	// 三、本地 aliyun 接口 查得
	w("## 三、本地 aliyun 接口：查得返回（正式契约链路）")
	w("")
	writeRelayRecord(&b, in.relayHit, in.hitCode)

	// 四、查无
	w("## 四、伪造税号：查无返回")
	w("")
	w("### 4.1 直连上游（查无）")
	w("")
	for _, r := range in.directMiss {
		writeCallRecord(&b, r)
	}
	w("### 4.2 本地 aliyun 接口（查无）")
	w("")
	writeRelayRecord(&b, in.relayMiss, in.fakeCode)

	return b.String()
}

func writeCallRecord(b *strings.Builder, r callRecord) {
	w := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	w("### %s（%s / %s）", providerCN(r.provider, r.label), r.provider, r.label)
	w("")
	w("- 税号：`%s`", orDash(r.creditCode))
	if r.err != nil {
		w("- 结果：**调用失败** — `%s`", r.err.Error())
		w("")
		return
	}
	w("- 归一 code：`%s`　msg：`%s`　uid：`%s`", orDash(r.code), orDash(r.msg), orDash(r.uid))
	w("")
	if r.code == "001" && strings.TrimSpace(r.rangeJSON) != "" {
		w("```json")
		w("%s", pretty(r.rangeJSON))
		w("```")
	} else {
		w("_查无 / 无 range。_")
	}
	w("")
}

func writeRelayRecord(b *strings.Builder, r callRecord, code string) {
	w := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	w("- 税号：`%s`　HTTP：`%d`", orDash(code), r.httpStatus)
	if r.err != nil {
		w("- 结果：**调用失败** — `%s`", r.err.Error())
		w("")
		return
	}
	w("- body.code：`%s`　msg：`%s`　uid：`%s`", orDash(r.code), orDash(r.msg), orDash(r.uid))
	w("")
	w("```json")
	w("%s", pretty(r.respBody))
	w("```")
	w("")
}

// ---------------- 小工具 ----------------

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// pretty 把 JSON 文本缩进美化；非 JSON 原样返回。过大时截断并标注。
func pretty(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(空)"
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(s), "", "  "); err != nil {
		return cap80k(s)
	}
	return cap80k(buf.String())
}

func cap80k(s string) string {
	const max = 80000
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n... （已截断，完整数据见数据库 / 原始返回）"
}
