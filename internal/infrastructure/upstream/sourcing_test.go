package upstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/datahub/relay/internal/domain/model"
	"github.com/datahub/relay/internal/domain/port"
)

// fakePort 是一个可编排返回值的上游子源桩。
type fakePort struct {
	res  *model.UpstreamResult
	err  error
	hits *int // 非 nil 时记录被调用次数（验证「命中即停」与「不重复付费」）
}

func (f fakePort) Query(context.Context, *model.UpstreamRequest) (*model.UpstreamResult, error) {
	if f.hits != nil {
		*f.hits++
	}
	return f.res, f.err
}
func (f fakePort) Requery(context.Context, string) (*model.RequeryResult, error) {
	return &model.RequeryResult{Reachable: false}, nil
}

func okPort(hits *int) fakePort {
	return fakePort{res: &model.UpstreamResult{Code: "001", Msg: "成功", UID: "ORD-OK", LogID: "ORD-OK", Range: `{"nsrjbxx":{}}`}, hits: hits}
}

func emptyPort(hits *int) fakePort {
	return fakePort{res: &model.UpstreamResult{Code: "999", Msg: "查无", UID: "ORD-EMPTY", LogID: "ORD-EMPTY"}, hits: hits}
}

func errPort(code, uid string, hits *int) fakePort {
	return fakePort{err: &model.UpstreamError{Code: code, Msg: "上游拒绝", UID: uid, LogID: uid}, hits: hits}
}

// src 组一个单调用逻辑源。
func src(name string, dims model.DimSet, priority int, costFen int64, p fakePort) Source {
	return Source{
		Name: name, Provider: "test", Provides: dims, Priority: priority,
		Calls: []Call{{Label: name, Dims: dims, CostFen: costFen, Port: p}},
	}
}

func rowOf(t *testing.T, rows []model.SourceCall, label string) model.SourceCall {
	t.Helper()
	for _, r := range rows {
		if r.Label == label {
			return r
		}
	}
	t.Fatalf("轨迹里没有 %s: %+v", label, rows)
	return model.SourceCall{}
}

var invoiceDim = model.DimSet{Invoice: true}
var taxDim = model.DimSet{Tax: true}

// TestSourcerShortCircuit 单项请求：按优先级串行，命中即停——后面的源一次都不能调，
// 成本只算命中的那个，未调用的源仍要出 skipped 轨迹（对账要能看出"没花这笔钱"）。
func TestSourcerShortCircuit(t *testing.T) {
	var firstHits, secondHits int
	s, err := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 300, okPort(&firstHits)),
		src("inv_b", invoiceDim, 2, 500, okPort(&secondHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}

	res, callErr := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r1", Want: invoiceDim})
	if callErr != nil {
		t.Fatalf("Query: %v", callErr)
	}
	if firstHits != 1 || secondHits != 0 {
		t.Fatalf("命中即停失效: 高优先级源调用 %d 次, 低优先级源调用 %d 次(应为 0)", firstHits, secondHits)
	}
	if res.Code != "001" || res.Got != invoiceDim {
		t.Fatalf("want 001/invoice, got %s/%s", res.Code, res.Got)
	}
	if res.CostFen != 300 {
		t.Fatalf("成本应只含命中源 300, got %d", res.CostFen)
	}
	if r := rowOf(t, res.Sources, "inv_b"); r.Status != model.CallSkipped || r.Reason == "" || r.CostFen != 0 {
		t.Fatalf("未调用的源必须留 skipped 轨迹且不计成本: %+v", r)
	}
}

// TestSourcerGapFillingDeduplicates 两项请求的核心路径：综合源只拿到一半时，缺项
// 补齐必须跳过"本次已请求过的源"（绝不重复付费），并用别的源把缺的维度补上。
func TestSourcerGapFillingDeduplicates(t *testing.T) {
	var comboInv, comboTax, taxHits int
	combined := Source{
		Name: "combo", Provider: "test", Provides: model.AllDims(), Priority: 1,
		Calls: []Call{
			{Label: "invoice1", Dims: invoiceDim, CostFen: 200, Port: okPort(&comboInv)},
			{Label: "tax1", Dims: taxDim, CostFen: 200, Port: emptyPort(&comboTax)},
		},
	}
	s, err := NewSourcer([]Source{
		combined,
		src("tax_b", taxDim, 2, 100, okPort(&taxHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}

	res, callErr := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r2", Want: model.AllDims()})
	if callErr != nil {
		t.Fatalf("Query: %v", callErr)
	}
	if comboInv != 1 || comboTax != 1 {
		t.Fatalf("综合源的互补调用应各调一次, got inv=%d tax=%d", comboInv, comboTax)
	}
	if taxHits != 1 {
		t.Fatalf("缺税务时应补齐调用 tax_b 一次, got %d", taxHits)
	}
	if !res.Got.Both() {
		t.Fatalf("补齐后应两项皆得, got %s", res.Got)
	}
	// 综合源查无的那次调用不计成本（缺省 costOn=hit）。
	if res.CostFen != 300 {
		t.Fatalf("成本应为 综合源命中 200 + 补齐源 100 = 300, got %d", res.CostFen)
	}
	if r := rowOf(t, res.Sources, "tax1"); r.Status != model.CallEmpty {
		t.Fatalf("综合源税务调用应为 empty: %+v", r)
	}
}

// TestSourcerSingleDimSkipsOtherDim 单项请求绝不触碰另一维度的源：省钱的第一现场。
func TestSourcerSingleDimSkipsOtherDim(t *testing.T) {
	var invHits, taxHits int
	s, _ := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 100, okPort(&invHits)),
		src("tax_a", taxDim, 1, 100, okPort(&taxHits)),
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r3", Want: taxDim})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if taxHits != 1 || invHits != 0 {
		t.Fatalf("单税务请求不应调发票源: inv=%d tax=%d", invHits, taxHits)
	}
	if res.Got != taxDim {
		t.Fatalf("want got=tax, got %s", res.Got)
	}
	if r := rowOf(t, res.Sources, "inv_a"); r.Status != model.CallSkipped {
		t.Fatalf("发票源应为 skipped: %+v", r)
	}
}

// TestSourcerEmptyWantDefaultsToBoth 老下游不带 dataType 时按两项都要处理（兼容）。
func TestSourcerEmptyWantDefaultsToBoth(t *testing.T) {
	var invHits, taxHits int
	s, _ := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 100, okPort(&invHits)),
		src("tax_a", taxDim, 1, 100, okPort(&taxHits)),
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r4"})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if invHits != 1 || taxHits != 1 {
		t.Fatalf("未指定维度应两项都查: inv=%d tax=%d", invHits, taxHits)
	}
	if !res.Got.Both() {
		t.Fatalf("want got=invoice+tax, got %s", res.Got)
	}
}

// TestSourcerAllFailedCarriesUpstreamIDs 锁定「上游 requestId 无论成功失败都必须落
// 审计」铁律：所有源都以业务失败返回时，必须回传 *model.UpstreamError 带出
// uid/logId/code 与已产生的成本/轨迹——绝不能退化成裸 error 让审计三列变空。
func TestSourcerAllFailedCarriesUpstreamIDs(t *testing.T) {
	s, _ := NewSourcer([]Source{
		{Name: "inv_a", Provider: "test", Provides: invoiceDim, Priority: 1,
			Calls: []Call{{Label: "invoice1", Dims: invoiceDim, CostFen: 100, CostOn: CostOnCall,
				Port: errPort("E1099", "ORD-A", nil)}}},
		src("tax_a", taxDim, 1, 100, errPort("E1010", "ORD-B", nil)),
	}, 0)

	res, callErr := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r5", Want: model.AllDims()})
	if res != nil {
		t.Fatalf("全失败应返回 nil 结果, got %+v", res)
	}
	var ue *model.UpstreamError
	if !errors.As(callErr, &ue) {
		t.Fatalf("全失败必须返回 *model.UpstreamError（否则审计三列为空）, got %T: %v", callErr, callErr)
	}
	if ue.UID == "" || ue.LogID == "" || ue.Code == "" {
		t.Fatalf("全失败必须带上游 code/uid/logId, got %+v", ue)
	}
	if len(ue.Sources) == 0 {
		t.Fatalf("全失败也必须带逐源轨迹（对账要看到这些失败调用）")
	}
	// costOn=call 的源即便失败也已产生成本，必须带出，否则亏损单在库里看不见。
	if ue.CostFen != 100 {
		t.Fatalf("失败单成本应为 100 (costOn=call), got %d", ue.CostFen)
	}
}

// TestSourcerPartialFailureIs002 无实得 + 有源失败 + 有源查无 → 002（确定结论、不计费）。
func TestSourcerPartialFailureIs002(t *testing.T) {
	s, _ := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 100, errPort("E1010", "ORD-FAIL", nil)),
		src("tax_a", taxDim, 1, 100, emptyPort(nil)),
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r6", Want: model.AllDims()})
	if err != nil {
		t.Fatalf("部分失败不应返回 error: %v", err)
	}
	if res.Code != "002" {
		t.Fatalf("want 002, got %s", res.Code)
	}
	if !res.Got.Empty() {
		t.Fatalf("002 时实得维度应为空, got %s", res.Got)
	}
	if res.UID == "" || res.LogID == "" {
		t.Fatalf("002 也必须带上游 uid/logId: %+v", res)
	}
	if res.CostFen != 0 {
		t.Fatalf("缺省 costOn=hit 时查无/失败不计成本, got %d", res.CostFen)
	}
}

// TestSourcerAllEmptyIs999 全部查无 → 999 且 range 恒空（DESIGN §7.4）。
func TestSourcerAllEmptyIs999(t *testing.T) {
	s, _ := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 100, emptyPort(nil)),
		src("tax_a", taxDim, 1, 100, emptyPort(nil)),
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r7", Want: model.AllDims()})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if res.Code != "999" || res.Range != "" {
		t.Fatalf("want 999/空 range, got %s/%q", res.Code, res.Range)
	}
}

// TestSourcerScopeBasicSkipsOptional scope=basic 时可选源（源5 销项数据）不调用。
func TestSourcerScopeBasicSkipsOptional(t *testing.T) {
	var optHits int
	s, _ := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 100, emptyPort(nil)),
		{Name: "sales", Provider: "test", Provides: invoiceDim, Priority: 2, Optional: true,
			Calls: []Call{{Label: "sales", Dims: invoiceDim, CostFen: 50, Port: okPort(&optHits)}}},
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r8", Scope: model.ScopeBasic, Want: invoiceDim})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if optHits != 0 {
		t.Fatalf("scope=basic 不应调用可选源, got %d 次", optHits)
	}
	if r := rowOf(t, res.Sources, "sales"); r.Status != model.CallSkipped {
		t.Fatalf("可选源应为 skipped: %+v", r)
	}
}

// TestSourcerFallbackWhenPrimaryEmpty 首选源查无时继续走下一个源（这才是"遍历直至
// 查得或遍历完"）。
func TestSourcerFallbackWhenPrimaryEmpty(t *testing.T) {
	var firstHits, secondHits int
	s, _ := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 300, emptyPort(&firstHits)),
		src("inv_b", invoiceDim, 2, 500, okPort(&secondHits)),
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r9", Want: invoiceDim})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if firstHits != 1 || secondHits != 1 {
		t.Fatalf("首选查无应继续下一个源: a=%d b=%d", firstHits, secondHits)
	}
	if res.Code != "001" || res.CostFen != 500 {
		t.Fatalf("want 001/成本 500(仅命中源), got %s/%d", res.Code, res.CostFen)
	}
}

// bothDim 是综合源（源6 税票数据查询C）的能力集：一次调用同时给发票 + 税务。
var bothDim = model.AllDims()

// combinedPort 是一个综合源桩：按 res.Got 回填「本次实际查得了哪些维度」，
// 与 CTaxClient 的行为一致。
func combinedPort(got model.DimSet, hits *int) fakePort {
	return fakePort{res: &model.UpstreamResult{
		Code: "001", Msg: "成功", Range: `{"nsrjbxx":{}}`, Got: got,
	}, hits: hits}
}

// TestSourcerCombinedSatisfiesBoth 综合源的主路径（skill 要求首次接入必须覆盖）：
// 两项请求先走综合源列表，它一次拿全两维即停——其余源全部 skipped，成本只算它一家。
func TestSourcerCombinedSatisfiesBoth(t *testing.T) {
	var comboHits, invHits, taxHits int
	s, err := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 300, okPort(&invHits)),
		src("tax_a", taxDim, 1, 300, okPort(&taxHits)),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}

	res, callErr := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r11", Want: model.AllDims()})
	if callErr != nil {
		t.Fatalf("Query: %v", callErr)
	}
	if comboHits != 1 || invHits != 0 || taxHits != 0 {
		t.Fatalf("综合源命中后单维源不应被调用: combo=%d inv=%d tax=%d", comboHits, invHits, taxHits)
	}
	if !res.Got.Both() || res.CostFen != 400 {
		t.Fatalf("want 两项皆得/成本 400(仅综合源), got %s/%d", res.Got, res.CostFen)
	}
	if r := rowOf(t, res.Sources, "inv_a"); r.Status != model.CallSkipped || r.Reason == "" {
		t.Fatalf("被综合源短路的源要留 skipped 轨迹与原因: %+v", r)
	}
}

// TestSourcerCombinedPartialFillsGap 综合源只拿回一半时：缺的那一维由单维源补齐，
// 综合源不得被重复调用（重复付费），且它那条轨迹只记真正拿到的维度。
func TestSourcerCombinedPartialFillsGap(t *testing.T) {
	var comboHits, invHits, taxHits int
	s, _ := NewSourcer([]Source{
		src("inv_a", invoiceDim, 1, 300, okPort(&invHits)),
		src("tax_a", taxDim, 1, 300, okPort(&taxHits)),
		src("combo", bothDim, 1, 400, combinedPort(taxDim, &comboHits)),
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r12", Want: model.AllDims()})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if comboHits != 1 {
		t.Fatalf("综合源在一次请求内只能调一次(去重键=逻辑源名), got %d", comboHits)
	}
	if invHits != 1 || taxHits != 0 {
		t.Fatalf("只应补齐缺失的发票维度: inv=%d tax=%d", invHits, taxHits)
	}
	if !res.Got.Both() {
		t.Fatalf("补齐后应两项皆得, got %s", res.Got)
	}
	if r := rowOf(t, res.Sources, "combo"); r.Dims != taxDim {
		t.Fatalf("综合源轨迹的维度应为实得维度 tax, got %s", r.Dims)
	}
}

// TestSourcerCombinedSingleDimBillsOneDim 单维请求打到综合源时只能按那一维计费：
// 静态 provides=both 若被当成实得维度，客户会为没给到的税务数据付钱（铁律：计费只看 Got）。
func TestSourcerCombinedSingleDimBillsOneDim(t *testing.T) {
	var comboHits int
	s, _ := NewSourcer([]Source{
		src("combo", bothDim, 1, 400, combinedPort(invoiceDim, &comboHits)),
	}, 0)

	res, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r13", Want: invoiceDim})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if comboHits != 1 {
		t.Fatalf("综合源应被调用一次, got %d", comboHits)
	}
	if res.Got != invoiceDim || model.StandardOf(res.Got) != model.FeeInvoice {
		t.Fatalf("单发票请求应按 invoice 档计费, got %s/%s", res.Got, model.StandardOf(res.Got))
	}
}

// TestSourcerPriorityBeatsConfigOrder 优先级覆盖配置顺序；同优先级按成本从低到高。
func TestSourcerPriorityBeatsConfigOrder(t *testing.T) {
	var cheapHits, expensiveHits int
	s, _ := NewSourcer([]Source{
		src("inv_expensive", invoiceDim, 0, 900, okPort(&expensiveHits)),
		src("inv_cheap", invoiceDim, 0, 100, okPort(&cheapHits)),
	}, 0)

	if _, err := s.Query(context.Background(), &model.UpstreamRequest{Reqid: "r10", Want: invoiceDim}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	if cheapHits != 1 || expensiveHits != 0 {
		t.Fatalf("同优先级应先调便宜的源: cheap=%d expensive=%d", cheapHits, expensiveHits)
	}
}

// wantPort 记下本次收到的 Want，并可按 sy 口径把 Got 回填为请求维度。
type wantPort struct {
	res      *model.UpstreamResult
	err      error
	hits     *int
	lastWant *model.DimSet
	echoGot  bool
}

func (p *wantPort) Query(_ context.Context, req *model.UpstreamRequest) (*model.UpstreamResult, error) {
	if p.hits != nil {
		*p.hits++
	}
	if p.lastWant != nil {
		*p.lastWant = req.Want
	}
	if p.err != nil {
		return nil, p.err
	}
	if p.res == nil {
		return nil, nil
	}
	out := *p.res
	if p.echoGot {
		out.Got = req.Want
	}
	return &out, nil
}
func (p *wantPort) Requery(context.Context, string) (*model.RequeryResult, error) {
	return &model.RequeryResult{Reachable: false}, nil
}

func allowOf(code string, dims model.DimSet, until time.Time) func(string, time.Time) model.DimSet {
	return func(c string, now time.Time) model.DimSet {
		if !now.Before(until) {
			return model.DimSet{}
		}
		if c == code {
			return dims
		}
		return model.DimSet{}
	}
}

func gatedSrc(name string, allow func(string, time.Time) model.DimSet, p port.UpstreamPort) Source {
	return Source{
		Name: name, Provider: ProviderSy, Provides: bothDim, Priority: 0, Allow: allow,
		Calls: []Call{{Label: name, Dims: bothDim, Port: p}},
	}
}

func TestSourcerSyNotOnAllowlistNeverCalled(t *testing.T) {
	var syHits, comboHits int
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("ON-LIST", taxDim, syUntil), &wantPort{
			res: &model.UpstreamResult{Code: "001", Range: `{}`}, echoGot: true, hits: &syHits,
		}),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "OFF-LIST", Reqid: "g1", Want: model.AllDims(),
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 0 {
		t.Fatalf("不在白名单绝不能调 sy, hits=%d", syHits)
	}
	if comboHits != 1 || !res.Got.Both() {
		t.Fatalf("应走综合源, combo=%d got=%s", comboHits, res.Got)
	}
	if r := rowOf(t, res.Sources, "sy"); r.Status != model.CallSkipped || r.Reason == "" {
		t.Fatalf("sy 应 skipped 并记原因: %+v", r)
	}
}

func TestSourcerSyTaxOnlyBothRequestNarrowsWant(t *testing.T) {
	var syHits, comboHits int
	var syWant, comboWant model.DimSet
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("TAX-ONLY", taxDim, syUntil), &wantPort{
			res: &model.UpstreamResult{Code: "001", Range: `{"sbsj":[1]}`}, echoGot: true,
			hits: &syHits, lastWant: &syWant,
		}),
		{Name: "combo", Provider: "ctax", Provides: bothDim, Priority: 1,
			Calls: []Call{{Label: "ctax", Dims: bothDim, CostFen: 400, Port: &wantPort{
				res: &model.UpstreamResult{Code: "001", Range: `{"kphzxx":[1]}`, Got: invoiceDim},
				hits: &comboHits, lastWant: &comboWant,
			}}}},
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "TAX-ONLY", Reqid: "g2", Want: model.AllDims(),
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 1 || syWant != taxDim {
		t.Fatalf("sy 只应收到 tax, hits=%d want=%s", syHits, syWant)
	}
	if comboHits != 1 || comboWant != invoiceDim {
		t.Fatalf("综合源只应补发票, hits=%d want=%s", comboHits, comboWant)
	}
	if !res.Got.Both() {
		t.Fatalf("补齐后应两项皆得, got %s", res.Got)
	}
}

func TestSourcerSyInvoiceOnlyTaxRequestSkipped(t *testing.T) {
	var syHits, taxHits int
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("INV-ONLY", invoiceDim, syUntil), &wantPort{
			res: &model.UpstreamResult{Code: "001", Range: `{}`}, echoGot: true, hits: &syHits,
		}),
		src("tax_a", taxDim, 1, 100, okPort(&taxHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "INV-ONLY", Reqid: "g3", Want: taxDim,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 0 {
		t.Fatalf("仅票企业请求税不得调 sy, hits=%d", syHits)
	}
	if taxHits != 1 || res.Got != taxDim {
		t.Fatalf("税应由其他源补, taxHits=%d got=%s", taxHits, res.Got)
	}
}

func TestSourcerSyBothAllowsSingleDim(t *testing.T) {
	var syHits int
	var syWant model.DimSet
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("BOTH", bothDim, syUntil), &wantPort{
			res: &model.UpstreamResult{Code: "001", Range: `{}`}, echoGot: true,
			hits: &syHits, lastWant: &syWant,
		}),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "BOTH", Reqid: "g4", Want: invoiceDim,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 1 || syWant != invoiceDim {
		t.Fatalf("两者企业请求票时应只按票调, hits=%d want=%s", syHits, syWant)
	}
	if res.Got != invoiceDim {
		t.Fatalf("实得应是发票, got %s", res.Got)
	}
}

func TestSourcerSyEmptyFallsBack(t *testing.T) {
	var syHits, comboHits int
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("BOTH", bothDim, syUntil), &wantPort{
			res: &model.UpstreamResult{Code: "999"}, hits: &syHits, echoGot: true,
		}),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "BOTH", Reqid: "g5", Want: model.AllDims(),
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 1 || comboHits != 1 {
		t.Fatalf("sy 查无应回落综合源: sy=%d combo=%d", syHits, comboHits)
	}
	if !res.Got.Both() {
		t.Fatalf("回落后应两项皆得, got %s", res.Got)
	}
}

func TestSourcerSyErrorFallsBack(t *testing.T) {
	var syHits, comboHits int
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("BOTH", bothDim, syUntil), &wantPort{
			err: &model.UpstreamError{Code: "203", Msg: "授权信息校验失败", UID: "ORD-9"}, hits: &syHits,
		}),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "BOTH", Reqid: "g6", Want: model.AllDims(),
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 1 || comboHits != 1 || !res.Got.Both() {
		t.Fatalf("sy 失败应回落: sy=%d combo=%d got=%s", syHits, comboHits, res.Got)
	}
}

func TestSourcerSyPastCutoffNeverCalled(t *testing.T) {
	var syHits, comboHits int
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("BOTH", bothDim, time.Now().Add(-time.Hour)), &wantPort{
			res: &model.UpstreamResult{Code: "001", Range: `{}`}, echoGot: true, hits: &syHits,
		}),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	if _, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "BOTH", Reqid: "g7", Want: model.AllDims(),
	}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 0 || comboHits != 1 {
		t.Fatalf("过截止不得调 sy: sy=%d combo=%d", syHits, comboHits)
	}
}

func TestSourcerGatedNotInRegularLists(t *testing.T) {
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("BOTH", bothDim, syUntil), okPort(nil)),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), nil)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	if len(s.gated) != 1 || s.gated[0].Name != "sy" {
		t.Fatalf("sy 应只在 gated: %+v", s.gated)
	}
	for _, list := range [][]Source{s.combined, s.invoice, s.tax} {
		for _, src := range list {
			if src.Name == "sy" {
				t.Fatalf("sy 不得出现在回落列表: %+v", src)
			}
		}
	}
}

func TestSourcerSyWithoutAllowRejected(t *testing.T) {
	_, err := NewSourcer([]Source{
		{Name: "sy", Provider: ProviderSy, Provides: bothDim,
			Calls: []Call{{Label: "sy", Dims: bothDim, Port: okPort(nil)}}},
	}, 0)
	if err == nil {
		t.Fatal("sy 未挂白名单应拒绝装配")
	}
}

// stubGlobalAllow 是测试用全局白名单闸。
type stubGlobalAllow struct {
	on   bool
	dims map[string]model.DimSet // provider -> dims
}

func (s *stubGlobalAllow) Enabled() bool { return s.on }
func (s *stubGlobalAllow) Allowed(_ string, provider string, _ time.Time) model.DimSet {
	if !s.on {
		return model.AllDims()
	}
	return s.dims[provider]
}

func TestSourcerGlobalAllowNarrowsProviders(t *testing.T) {
	var entHits, ctaxHits, salesHits int
	s, err := NewSourcer([]Source{
		{Name: "ent_invoice", Provider: ProviderEntCredit, Provides: invoiceDim, Priority: 1,
			Calls: []Call{{Label: "invoice2", Dims: invoiceDim, Port: okPort(&entHits)}}},
		{Name: "ctax", Provider: ProviderCTax, Provides: bothDim, Priority: 1,
			Calls: []Call{{Label: "ctax", Dims: bothDim, Port: okPort(&ctaxHits)}}},
		{Name: "sales", Provider: ProviderSalesData, Provides: invoiceDim, Priority: 9, Optional: true,
			Calls: []Call{{Label: "sales", Dims: invoiceDim, Port: okPort(&salesHits)}}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.WithGlobalAllow(&stubGlobalAllow{
		on:   true,
		dims: map[string]model.DimSet{ProviderEntCredit: invoiceDim},
	})
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "91110108551385082Q", Reqid: "ga1", Want: invoiceDim,
	})
	if err != nil {
		t.Fatal(err)
	}
	if entHits != 1 || ctaxHits != 0 || salesHits != 0 {
		t.Fatalf("只应调证通发票: ent=%d ctax=%d sales=%d", entHits, ctaxHits, salesHits)
	}
	if !res.Got.Invoice {
		t.Fatalf("应查得发票, got=%s", res.Got)
	}
}

// TestSourcerGlobalAllowBypassForExemptCustomer 锁定「解除白名单限制」客户：白名单
// 开启且该税号不在名单内（Allowed 全空），BypassAllowlist=true 时寻源层不收窄，源照常
// 被调用——否则会把所有源跳过，落「寻源无可用数据源」。
func TestSourcerGlobalAllowBypassForExemptCustomer(t *testing.T) {
	var entHits, ctaxHits int
	s, err := NewSourcer([]Source{
		{Name: "ent_invoice", Provider: ProviderEntCredit, Provides: invoiceDim, Priority: 1,
			Calls: []Call{{Label: "invoice2", Dims: invoiceDim, Port: okPort(&entHits)}}},
		{Name: "ctax", Provider: ProviderCTax, Provides: bothDim, Priority: 1,
			Calls: []Call{{Label: "ctax", Dims: bothDim, Port: okPort(&ctaxHits)}}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 名单对所有 provider 都返回空集：非豁免时任何源都调不了。
	s.WithGlobalAllow(&stubGlobalAllow{on: true, dims: map[string]model.DimSet{}})
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "91110108551385082Q", Reqid: "ga3", Want: invoiceDim,
		BypassAllowlist: true,
	})
	if err != nil {
		t.Fatalf("豁免客户不应因白名单落空而失败: %v", err)
	}
	if entHits == 0 && ctaxHits == 0 {
		t.Fatalf("豁免客户应照常调源: ent=%d ctax=%d", entHits, ctaxHits)
	}
	if !res.Got.Invoice {
		t.Fatalf("应查得发票, got=%s", res.Got)
	}
}

func TestSourcerGlobalAllowOffDoesNotRestrict(t *testing.T) {
	var ctaxHits int
	s, err := NewSourcer([]Source{
		{Name: "ctax", Provider: ProviderCTax, Provides: bothDim, Priority: 1,
			Calls: []Call{{Label: "ctax", Dims: bothDim, Port: okPort(&ctaxHits)}}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.WithGlobalAllow(&stubGlobalAllow{on: false, dims: map[string]model.DimSet{}})
	if _, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "91110108551385082Q", Reqid: "ga2", Want: model.AllDims(),
	}); err != nil {
		t.Fatal(err)
	}
	if ctaxHits != 1 {
		t.Fatalf("关闭时应正常调用, hits=%d", ctaxHits)
	}
}

// TestSourcerSyPrivilegedIgnoresSyAllowlist：「税友特权」请求不看 sy 白名单——税号不在名单、
// 已过截止时间都照样先调 sy，且按完整 want 请求；sy 两项皆得即停。
func TestSourcerSyPrivilegedIgnoresSyAllowlist(t *testing.T) {
	var syHits, comboHits int
	var syWant model.DimSet
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("ON-LIST", taxDim, time.Now().Add(-time.Hour)), &wantPort{
			res: &model.UpstreamResult{Code: "001", Range: `{}`}, echoGot: true,
			hits: &syHits, lastWant: &syWant,
		}),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "OFF-LIST", Reqid: "p1", Want: model.AllDims(), SyPrivileged: true,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 1 || !syWant.Both() {
		t.Fatalf("特权应按完整 want 先调 sy, hits=%d want=%s", syHits, syWant)
	}
	if comboHits != 0 || !res.Got.Both() {
		t.Fatalf("sy 两项皆得后不应再调综合源, combo=%d got=%s", comboHits, res.Got)
	}
}

// TestSourcerSyPrivilegedEmptyFallsBack：特权调 sy 查无，按现有规则回落综合源。
func TestSourcerSyPrivilegedEmptyFallsBack(t *testing.T) {
	var syHits, comboHits int
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("ON-LIST", bothDim, syUntil), &wantPort{
			res: &model.UpstreamResult{Code: "999"}, hits: &syHits, echoGot: true,
		}),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "OFF-LIST", Reqid: "p2", Want: model.AllDims(), SyPrivileged: true,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 1 || comboHits != 1 || !res.Got.Both() {
		t.Fatalf("sy 查无应回落: sy=%d combo=%d got=%s", syHits, comboHits, res.Got)
	}
}

// TestSourcerSyPrivilegedPartialFillsMissing：特权调 sy 只查得一维，只补另一维，不走综合源。
func TestSourcerSyPrivilegedPartialFillsMissing(t *testing.T) {
	var syHits, comboHits, invHits int
	s, err := NewSourcer([]Source{
		gatedSrc("sy", allowOf("ON-LIST", bothDim, syUntil), &wantPort{
			res: &model.UpstreamResult{Code: "001", Range: `{}`, Got: taxDim}, hits: &syHits,
		}),
		src("combo", bothDim, 1, 400, combinedPort(model.AllDims(), &comboHits)),
		src("inv_a", invoiceDim, 2, 300, okPort(&invHits)),
	}, 0)
	if err != nil {
		t.Fatalf("NewSourcer: %v", err)
	}
	res, err := s.Query(context.Background(), &model.UpstreamRequest{
		CreditCode: "OFF-LIST", Reqid: "p3", Want: model.AllDims(), SyPrivileged: true,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if syHits != 1 || comboHits != 0 || invHits != 1 {
		t.Fatalf("应 sy 拿税后只补发票: sy=%d combo=%d inv=%d", syHits, comboHits, invHits)
	}
	if !res.Got.Both() {
		t.Fatalf("补齐后应两项皆得, got %s", res.Got)
	}
}
