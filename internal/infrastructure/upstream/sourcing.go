package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/datahub/relay/internal/domain/model"
	"github.com/datahub/relay/internal/domain/port"
)

// Sourcer 是按优先级串行寻源的编排器，实现流程图第 2~4 步：
//
//	任何请求 → 先试【白名单源】（源7 sy），只要 want ∩ 白名单允许的维度
//	两项请求 → 两维都还缺时遍历【综合源】列表，两者皆得即停
//	         → 综合源用尽仍缺 → 按维度分别补齐（过滤本次已请求过的源）
//	单项请求 → 直接遍历该维度的优先级列表，命中即停
//
// 它对 orchestrator 仍是一个 port.UpstreamPort。与被它取代的并发聚合器相比有三个
// 本质差别：
//
//  1. 串行 + 短路。命中即停，能省下后面所有源的钱；代价是时延从 max(各源) 变成
//     sum(命中前各源)，故有总时延预算 budget 兜底（预算耗尽不再尝试下一个源，
//     并在轨迹里记原因，绝不把下游拖到超时）。
//  2. 判定下沉到维度。一次调用可能「发票查得、税务查无」，因此完整度是 DimSet
//     的累积，而不是单一业务码。
//  3. 逐源留痕。每个源（含未调用的）都产出一条 model.SourceCall，带自己的上游
//     订单号/请求号与成本——不再像聚合器那样把 N 组标识归并成一对丢掉其余。
type Sourcer struct {
	sources  []Source
	gated    []Source // 白名单管控的源（源7 sy）：只在白名单阶段调用，绝不进下面三个回落列表
	combined []Source // 能一次同时提供发票与税务的源（如源6 税票数据查询C）
	invoice  []Source
	tax      []Source
	budget   time.Duration
	calls    int // 全部逻辑源的上游调用总数（决定 Requery 能否直通）
	// globalAllow 是管理后台可热切换的全局上游白名单。开启时按 (税号, Provider)
	// 收窄每次调用的维度；关闭或未装配时不限制（各源自身 Allow 仍生效）。
	globalAllow GlobalAllow
}

// GlobalAllow 是全局上游白名单闸在寻源侧的最小接口（由 domain/allowlist.Gate 实现）。
type GlobalAllow interface {
	Enabled() bool
	Allowed(creditCode, provider string, now time.Time) model.DimSet
}

// WithGlobalAllow 挂接全局白名单闸（可热切换）。返回自身便于链式装配。
func (s *Sourcer) WithGlobalAllow(g GlobalAllow) *Sourcer {
	if s != nil {
		s.globalAllow = g
	}
	return s
}

// Source 是寻源优先级列表里的一个候选：一个**逻辑源**，内含 1..N 次上游调用。
// 同一逻辑源内的调用一起发出、一起计价；若拆成多个逻辑源，「命中即停」会跳过后面的
// 调用。证通 part1 与 part2 数据重复，装配时已丢弃 part1，故证通发票/税务源各只含一次
// 调用（part2）。
type Source struct {
	Name     string       // 逻辑源名：优先级列表的单位，也是「已请求过」去重的键
	Provider string       // 上游 kind: entcredit/salesdata
	Provides model.DimSet // 该源能提供的维度；两维皆有 = 综合源
	Priority int          // 越小越先调用
	Optional bool         // scope=basic 时跳过（如源5 销项数据）
	Calls    []Call       // 内含的上游调用（互补，需全部调用）
	// Allow 非 nil 即白名单管控源：返回该主体此刻允许向本源请求的维度（空集=不许调）。
	// 这类源先于一切其他源调用，且只按 want ∩ Allow 请求，不参与任何回落。
	Allow func(creditCode string, now time.Time) model.DimSet
}

// Call 是逻辑源内的一次上游调用，1:1 对应配置里的一个 upstreams 条目。
type Call struct {
	Label   string       // 契约段名 invoice1/invoice2/tax1/tax2/sales
	Dims    model.DimSet // 该次调用覆盖的维度
	CostFen int64        // 该次调用的上游单价（分）
	CostOn  string       // hit=仅查得计成本 / call=调用即计成本（缺省 hit）
	Port    port.UpstreamPort
}

// 成本口径：不同上游的商务条款不同（有的按调用收，有的只按命中收），故按源可配。
const (
	CostOnHit  = "hit"
	CostOnCall = "call"
)

// defaultBudget 是一次请求内全部上游调用的总时延预算。串行寻源最坏情况是
// 逐个源串起来，必须有个总闸门，否则下游先超时。
const defaultBudget = 9 * time.Second

// NewSourcer 校验并构建寻源器：按 (Priority, 成本, 配置顺序) 稳定排序，再按能力
// 切成三个优先级列表。未显式给 priority 时全为 0，排序自然退化为「价格由低到高」。
func NewSourcer(sources []Source, budget time.Duration) (*Sourcer, error) {
	if len(sources) == 0 {
		return nil, fmt.Errorf("upstream sourcer: 至少需要一个源")
	}
	for i := range sources {
		if sources[i].Name == "" {
			sources[i].Name = fmt.Sprintf("source%d", i+1)
		}
		if len(sources[i].Calls) == 0 {
			return nil, fmt.Errorf("upstream sourcer: 源 %q 没有任何上游调用", sources[i].Name)
		}
		if sources[i].Provides.Empty() {
			return nil, fmt.Errorf("upstream sourcer: 源 %q 未声明 provides（发票/税务）", sources[i].Name)
		}
		if sources[i].Provider == ProviderSy && sources[i].Allow == nil {
			return nil, fmt.Errorf("upstream sourcer: 源 %q 是 sy 但未挂白名单，拒绝装配", sources[i].Name)
		}
		for j := range sources[i].Calls {
			if sources[i].Calls[j].Port == nil {
				return nil, fmt.Errorf("upstream sourcer: 源 %q 的调用 %d 未初始化", sources[i].Name, j)
			}
			if sources[i].Calls[j].Label == "" {
				sources[i].Calls[j].Label = fmt.Sprintf("%s_%d", sources[i].Name, j+1)
			}
		}
	}
	if budget <= 0 {
		budget = defaultBudget
	}

	ordered := make([]Source, len(sources))
	copy(ordered, sources)
	idx := make(map[string]int, len(sources))
	for i, s := range sources {
		idx[s.Name] = i
	}
	sort.SliceStable(ordered, func(a, b int) bool {
		if ordered[a].Priority != ordered[b].Priority {
			return ordered[a].Priority < ordered[b].Priority
		}
		ca, cb := ordered[a].cost(), ordered[b].cost()
		if ca != cb {
			return ca < cb
		}
		return idx[ordered[a].Name] < idx[ordered[b].Name]
	})

	s := &Sourcer{sources: ordered, budget: budget}
	for _, src := range ordered {
		s.calls += len(src.Calls)
		if src.Allow != nil {
			s.gated = append(s.gated, src)
			continue
		}
		if src.Provides.Both() {
			s.combined = append(s.combined, src)
		}
		if src.Provides.Invoice {
			s.invoice = append(s.invoice, src)
		}
		if src.Provides.Tax {
			s.tax = append(s.tax, src)
		}
	}
	return s, nil
}

// cost 是逻辑源本次寻源的总成本（内含各上游调用单价之和）。
func (s Source) cost() int64 {
	var total int64
	for _, c := range s.Calls {
		total += c.CostFen
	}
	return total
}

// Active 返回源数量描述，供健康检查/日志使用。
func (s *Sourcer) Active() string {
	return fmt.Sprintf("sourcer(%d源/%d调用, 综合源%d, 白名单源%d)", len(s.sources), s.calls, len(s.combined), len(s.gated))
}

func (s *Sourcer) Query(ctx context.Context, req *model.UpstreamRequest) (*model.UpstreamResult, error) {
	want := req.Want
	if want.Empty() {
		want = model.AllDims() // 老下游不带 dataType：按两项都要处理
	}
	tr := newTrace(s.budget)

	// 1. 白名单源：先于一切其他源，只请求 want ∩ 白名单允许的维度。
	s.traverseGated(ctx, req, tr, want)
	// 2b. 综合寻源：两项都还缺时先试能一次拿全的源。白名单源已拿到其中一维时不能
	// 再走综合源——它会按两项计费，把已拿到的那一维再买一遍。
	if want.Both() && tr.got.Empty() {
		s.traverse(ctx, req, tr, s.combined, want)
	}
	// 2a/3. 单项寻源 = 缺项补齐：同一段代码，候选集是「该维度的源 − 本次已请求过的源」。
	if want.Invoice && !tr.got.Invoice {
		s.traverse(ctx, req, tr, s.invoice, model.DimSet{Invoice: true})
	}
	if want.Tax && !tr.got.Tax {
		s.traverse(ctx, req, tr, s.tax, model.DimSet{Tax: true})
	}

	tr.fillSkipped(s.sources, want)
	slog.Debug("upstream sourcing done", "reqid", req.Reqid,
		"want", want.String(), "got", tr.got.String(), "costFen", tr.costFen, "calls", len(tr.rows))
	return tr.result(req, want)
}

// traverse 按序遍历一个优先级列表，直到 need 被满足或列表走完。跳过的源只记原因，
// 轨迹行留到最后由 fillSkipped 统一补，避免同一个源出现在多个列表里被记两次。
func (s *Sourcer) traverse(ctx context.Context, req *model.UpstreamRequest, tr *trace, list []Source, need model.DimSet) {
	for _, src := range list {
		if tr.got.Covers(need) {
			return
		}
		if tr.done[src.Name] {
			continue // 本次已请求过该源（综合源阶段调过）——绝不重复付费
		}
		if _, skipped := tr.reason[src.Name]; skipped {
			continue
		}
		if req.Scope == model.ScopeBasic && src.Optional {
			tr.reason[src.Name] = "scope=basic 跳过可选源"
			continue
		}
		if left := tr.left(); left <= 0 {
			tr.reason[src.Name] = "已超出本次总时延预算，未再尝试"
			continue
		}
		want := tr.got.Missing(need).Intersect(src.Provides)
		if narrowed, skip := s.narrowByGlobal(req, src, want); skip != "" {
			tr.reason[src.Name] = skip
			continue
		} else {
			want = narrowed
		}
		s.invoke(ctx, req, tr, src, want)
	}
}

// traverseGated 是白名单阶段：每个白名单源只按 want ∩ Allow ∩ Provides（再扣掉已拿到
// 的维度）请求；交集为空就不调，只记原因。全局白名单开启时再与全局允许维度取交。
// req.SyPrivileged（「税友特权」客户）时 sy 不看自身白名单（名单、截止时间），按 want 请求。
func (s *Sourcer) traverseGated(ctx context.Context, req *model.UpstreamRequest, tr *trace, want model.DimSet) {
	now := time.Now()
	for _, src := range s.gated {
		var allowed model.DimSet
		if req.SyPrivileged && src.Provider == ProviderSy {
			allowed = model.AllDims()
			slog.Debug("upstream sourcing sy privileged", "reqid", req.Reqid, "source", src.Name)
		} else {
			allowed = src.Allow(req.CreditCode, now)
		}
		need := tr.got.Missing(want.Intersect(allowed).Intersect(src.Provides))
		switch {
		case allowed.Empty():
			tr.reason[src.Name] = "未命中白名单或已过白名单截止时间，不允许调用"
			continue
		case need.Empty():
			tr.reason[src.Name] = fmt.Sprintf("请求维度不在白名单允许范围内（允许=%s），不允许调用", allowed.String())
			continue
		}
		if narrowed, skip := s.narrowByGlobal(req, src, need); skip != "" {
			tr.reason[src.Name] = skip
			continue
		} else {
			need = narrowed
		}
		if left := tr.left(); left <= 0 {
			tr.reason[src.Name] = "已超出本次总时延预算，未再尝试"
			continue
		}
		s.invoke(ctx, req, tr, src, need)
	}
}

// narrowByGlobal 在全局白名单开启时按 (税号, Provider) 收窄 want。
// 返回 (收窄后的 want, 跳过原因)；跳过原因为空表示可以调用。
// req.BypassAllowlist（「解除白名单限制」客户）时整体放行，不收窄。
func (s *Sourcer) narrowByGlobal(req *model.UpstreamRequest, src Source, want model.DimSet) (model.DimSet, string) {
	if s.globalAllow == nil || !s.globalAllow.Enabled() || req.BypassAllowlist {
		return want, ""
	}
	allowed := s.globalAllow.Allowed(req.CreditCode, src.Provider, time.Now())
	got := want.Intersect(allowed)
	if allowed.Empty() {
		return model.DimSet{}, "全局上游白名单未授权该源，不允许调用"
	}
	if got.Empty() {
		return model.DimSet{}, fmt.Sprintf("全局上游白名单未授权该源维度（允许=%s），不允许调用", allowed.String())
	}
	return got, ""
}

// invoke 调用一个逻辑源：内含的互补调用并发发出（它们同属一个源、一起计价，没有
// 短路可省），再按维度归一该源的结果。want 是本次向该源要的维度（只要还缺的、且该源
// 能给的），以请求副本的 Want 下发——按维度计价的上游 (ctax/sy) 据此选 type。
func (s *Sourcer) invoke(ctx context.Context, req *model.UpstreamRequest, tr *trace, src Source, want model.DimSet) {
	callCtx, cancel := context.WithTimeout(ctx, tr.left())
	defer cancel()

	sub := *req
	sub.Want = want
	req = &sub

	rows := make([]model.SourceCall, len(src.Calls))
	var wg sync.WaitGroup
	for i := range src.Calls {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := src.Calls[i]
			start := time.Now()
			res, err := c.Port.Query(callCtx, req)
			sec := classify(res, err)
			row := model.SourceCall{
				Source:    src.Name,
				Label:     c.Label,
				Alias:     SourceAlias(c.Label),
				Provider:  src.Provider,
				Dims:      effectiveDims(c, res),
				Status:    sec.Status,
				Msg:       sec.Error,
				LatencyMs: time.Since(start).Milliseconds(),
			}
			// 失败也要可追查（铁律）：子源"已应答但业务失败"时的上游订单号/请求号在
			// *model.UpstreamError 里，res 为 nil 时只能从错误里捞，不能丢。
			var ue *model.UpstreamError
			switch {
			case err != nil && errors.As(err, &ue):
				row.Code, row.UID, row.LogID = ue.Code, ue.UID, ue.LogID
				if ue.Msg != "" {
					row.Msg = ue.Msg
				}
			case res != nil:
				row.Code, row.UID, row.LogID = res.Code, res.UID, res.LogID
			}
			if sec.Status == model.CallOK || c.CostOn == CostOnCall {
				row.CostFen = c.CostFen // 查无/失败是否计成本由该源的商务条款决定
			}
			rows[i] = row
			tr.sections.put(c.Label, sec)
		}(i)
	}
	wg.Wait()

	tr.done[src.Name] = true
	tr.commit(rows)
}

// effectiveDims 是这次调用**真正**覆盖的维度。配置里的 Dims 是该源"能提供什么"
// (provides)，只决定它排在哪些优先级列表里；而计费只看"实际查得了什么"，两者对
// 综合源并不等价：
//
//   - 单维请求（dataType=invoice）打到一个 provides=both 的源时，客户端只会向上游
//     要那一维（税票数据查询C 的 type 入参），静态 both 会让本次按【发票+税务】
//     档收费——向客户收没给到的数据的钱。
//   - 两项请求打到综合源时，上游也可能只回其中一维（只有申报数据、没有开票数据）。
//
// 故子源可在 UpstreamResult.Got 里回填实得维度，此处优先采信；与配置 Dims 取交集
// 是防呆：任何源都不能宣称超出自己 provides 的维度。未回填（既有单维源）时沿用
// 配置 Dims，行为不变。
func effectiveDims(c Call, res *model.UpstreamResult) model.DimSet {
	if res == nil || res.Got.Empty() {
		return c.Dims
	}
	return res.Got.Intersect(c.Dims)
}

// trace 是一次请求的寻源上下文：已调用源、逐源轨迹、累计实得维度与成本。
type trace struct {
	started time.Time
	budget  time.Duration
	got     model.DimSet
	costFen int64
	seq     int
	done    map[string]bool
	reason  map[string]string
	rows    []model.SourceCall
	sections
}

// sections 收集各源的 range 段（并发写入，需加锁）。
type sections struct {
	mu   sync.Mutex
	data map[string]aggSection
}

func (s *sections) put(label string, sec aggSection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[label] = sec
}

func newTrace(budget time.Duration) *trace {
	return &trace{
		started:  time.Now(),
		budget:   budget,
		done:     map[string]bool{},
		reason:   map[string]string{},
		sections: sections{data: map[string]aggSection{}},
	}
}

// left 是剩余时延预算。
func (t *trace) left() time.Duration { return t.budget - time.Since(t.started) }

// commit 把一个逻辑源的调用结果并入轨迹：编号、累计成本、累计实得维度。
func (t *trace) commit(rows []model.SourceCall) {
	for _, r := range rows {
		t.seq++
		r.Seq = t.seq
		t.costFen += r.CostFen
		if r.Status == model.CallOK {
			t.got = t.got.Union(r.Dims)
		}
		t.rows = append(t.rows, r)
	}
}

// fillSkipped 为未调用的源补 skipped 轨迹行——「没调哪些源、为什么没调」和
// 「调了哪些源」同样是对账证据（尤其是被更便宜的源短路掉的那些）。
func (t *trace) fillSkipped(all []Source, want model.DimSet) {
	for _, src := range all {
		if t.done[src.Name] {
			continue
		}
		reason := t.reason[src.Name]
		if reason == "" {
			if src.Provides.Intersect(want).Empty() {
				reason = "本次请求不需要该维度"
			} else {
				reason = "更高优先级源已满足，未调用"
			}
		}
		for _, c := range src.Calls {
			t.rows = append(t.rows, model.SourceCall{
				Source:   src.Name,
				Label:    c.Label,
				Alias:    SourceAlias(c.Label),
				Provider: src.Provider,
				Dims:     c.Dims,
				Status:   model.CallSkipped,
				Reason:   reason,
			})
			t.sections.put(c.Label, aggSection{Status: model.CallSkipped, Error: reason})
		}
	}
}

// result 按新判定表产出下游结论：
//
//	实得 ≥1 维度                → 001（计费；按实得维度定档，见 model.StandardOf）
//	无实得 + 有源失败 + 有源查无 → 002（确定结论、不计费）
//	无实得 + 全部查无           → 999
//	无实得 + 全部失败           → *model.UpstreamError（对外 505062，走复查/对账）
func (t *trace) result(req *model.UpstreamRequest, want model.DimSet) (*model.UpstreamResult, error) {
	sum := model.SummarizeSources(t.rows)
	base := &model.UpstreamResult{
		UID:     sum.UID,
		Reqid:   req.Reqid,
		LogID:   sum.LogID,
		Got:     t.got,
		Sources: t.rows,
		CostFen: t.costFen,
	}

	if sum.Called == 0 {
		// 没有任何源可用于本次维度（配置缺口），当作我方原因失败，不计费。
		return nil, fmt.Errorf("寻源无可用数据源 (reqid=%s, 请求维度=%s)", req.Reqid, want.String())
	}
	if sum.OK == 0 && sum.Err == sum.Called {
		var b strings.Builder
		b.WriteString(fmt.Sprintf("寻源全部数据源失败 (reqid=%s)", req.Reqid))
		code := ""
		for _, r := range t.rows {
			if r.Status != model.CallError {
				continue
			}
			if code == "" && r.Code != "" {
				code = r.Code
			}
			b.WriteString(fmt.Sprintf(" | %s: code=%s %s", r.Label, r.Code, r.Msg))
		}
		if code == "" {
			code = "sourcing_all_failed"
		}
		return nil, &model.UpstreamError{
			Code: code, Msg: b.String(), UID: sum.UID, LogID: sum.LogID,
			Sources: t.rows, CostFen: t.costFen,
		}
	}

	switch {
	case !t.got.Empty():
		merged, err := json.Marshal(t.sections.data)
		if err != nil {
			return nil, fmt.Errorf("寻源结果序列化失败: %w", err)
		}
		base.Code, base.Msg, base.Range = "001", "成功", string(merged)
	case sum.Err > 0:
		merged, err := json.Marshal(t.sections.data)
		if err != nil {
			return nil, fmt.Errorf("寻源结果序列化失败: %w", err)
		}
		base.Code, base.Msg, base.Range = "002", "未取得数据且部分数据源异常", string(merged)
	default:
		// 全部查无：与单上游 999 一致，range 恒空 (DESIGN §7.4)。
		base.Code, base.Msg = "999", "查无结果"
	}
	return base, nil
}

// Requery：只有单调用配置才能直通上游复查；多源时逐源复查另案处理，返回
// Reachable=false 让台账保持 PENDING 由对账兜底（与聚合器时期行为一致）。
// 有了逐源明细 (upstream_call) 之后已具备逐源复查的数据基础（每源各自的 uid）。
func (s *Sourcer) Requery(ctx context.Context, reqid string) (*model.RequeryResult, error) {
	if s.calls == 1 {
		return s.sources[0].Calls[0].Port.Requery(ctx, reqid)
	}
	return &model.RequeryResult{Reachable: false}, nil
}
