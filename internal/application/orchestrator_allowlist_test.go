package application

import (
	"context"
	"sync"
	"testing"

	"github.com/datahub/relay/internal/common/errs"
	"github.com/datahub/relay/internal/domain/allowlist"
	"github.com/datahub/relay/internal/domain/auth"
	"github.com/datahub/relay/internal/domain/billing"
	"github.com/datahub/relay/internal/domain/model"
	"github.com/datahub/relay/internal/domain/quota"
	"github.com/datahub/relay/internal/infrastructure/persistence/memory"
	"github.com/datahub/relay/internal/infrastructure/secret"
)

func TestHandleRejectsUpstreamAllowlist(t *testing.T) {
	store := memory.New()
	store.SeedLicense(&model.LicenseView{
		LicenseID: "LIC-AL", AppKey: "ak-al", ClientUUID: "u-al", Status: "ACTIVE",
		AllowInvoice: true, AllowTax: true,
	}, "sec-al", "白名单测试", "13800000001")
	up := &countingUpstream{}
	gate := allowlist.New(nil)
	if err := gate.LoadEntries([]*model.UpstreamAllowEntry{
		{CreditCode: "91110108551385082Q", Provider: "entcredit", Invoice: true},
	}); err != nil {
		t.Fatal(err)
	}
	_ = gate.SetEnabled(context.Background(), true)

	orch := NewQueryOrchestrator("swfp",
		auth.New(store, secret.NewStore(store), auth.Md5Verifier{}),
		quota.New(store, store), billing.New(billing.DefaultTable()), up, store, nil).
		WithUpstreamAllowGate(gate)

	call := func(code, dataType string) *model.QueryResponse {
		params := map[string]string{"creditCode": code, "dataType": dataType}
		signed := &model.SignedRequest{AppKey: "ak-al", Sign: auth.Sign(params, "sec-al"), BodyParams: params}
		return orch.Handle(context.Background(), signed, &model.QueryCommand{CreditCode: code, DataType: dataType})
	}
	notOpen := errs.ErrorCode(errs.BusiServiceNotOpen)

	resp := call("913101165647980623", "invoice")
	if resp.Head.ErrorCode != notOpen {
		t.Fatalf("不在名单应拒绝, head=%+v", resp.Head)
	}
	resp = call("91110108551385082Q", "tax")
	if resp.Head.ErrorCode != notOpen {
		t.Fatalf("维度不符应拒绝, head=%+v", resp.Head)
	}
	if n := up.calls.Load(); n != 0 {
		t.Fatalf("拒绝路径不应调上游, hits=%d", n)
	}

	resp = call("91110108551385082Q", "invoice")
	if resp.Head.ErrorCode != "0" {
		t.Fatalf("匹配应放行, head=%+v", resp.Head)
	}
	if n := up.calls.Load(); n != 1 {
		t.Fatalf("放行应调上游 1 次, hits=%d", n)
	}

	_ = gate.SetEnabled(context.Background(), false)
	resp = call("913101165647980623", "tax")
	if resp.Head.ErrorCode != "0" {
		t.Fatalf("关闭后应放行任意税号, head=%+v", resp.Head)
	}
}

// TestHandleAllowlistExemptCustomer 验证白名单开启时，「解除白名单限制」的客户
// 可绕过税号校验，查询任意不在名单内的税号。
func TestHandleAllowlistExemptCustomer(t *testing.T) {
	store := memory.New()
	store.SeedLicense(&model.LicenseView{
		LicenseID: "LIC-EX", AppKey: "ak-ex", ClientUUID: "u-ex", Status: "ACTIVE",
		AllowInvoice: true, AllowTax: true, AllowlistExempt: true,
	}, "sec-ex", "白名单豁免测试", "13800000002")
	up := &countingUpstream{}
	gate := allowlist.New(nil)
	// 名单里只有另一个税号；豁免客户查任意税号都应放行。
	if err := gate.LoadEntries([]*model.UpstreamAllowEntry{
		{CreditCode: "91110108551385082Q", Provider: "entcredit", Invoice: true},
	}); err != nil {
		t.Fatal(err)
	}
	_ = gate.SetEnabled(context.Background(), true)

	orch := NewQueryOrchestrator("swfp",
		auth.New(store, secret.NewStore(store), auth.Md5Verifier{}),
		quota.New(store, store), billing.New(billing.DefaultTable()), up, store, nil).
		WithUpstreamAllowGate(gate)

	code, dataType := "913101165647980623", "tax"
	params := map[string]string{"creditCode": code, "dataType": dataType}
	signed := &model.SignedRequest{AppKey: "ak-ex", Sign: auth.Sign(params, "sec-ex"), BodyParams: params}
	resp := orch.Handle(context.Background(), signed, &model.QueryCommand{CreditCode: code, DataType: dataType})
	if resp.Head.ErrorCode != "0" {
		t.Fatalf("豁免客户应放行不在名单的税号, head=%+v", resp.Head)
	}
	if n := up.calls.Load(); n != 1 {
		t.Fatalf("豁免放行应调上游 1 次, hits=%d", n)
	}
}

// reqRecordingUpstream 记下最近一次收到的上游请求。
type reqRecordingUpstream struct {
	mu    sync.Mutex
	calls int
	last  model.UpstreamRequest
}

func (u *reqRecordingUpstream) Query(_ context.Context, req *model.UpstreamRequest) (*model.UpstreamResult, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	u.last = *req
	return &model.UpstreamResult{Code: "001", Msg: "成功", Reqid: req.Reqid, Got: req.Want}, nil
}

func (u *reqRecordingUpstream) Requery(context.Context, string) (*model.RequeryResult, error) {
	return nil, nil
}

// TestHandleSyPrivilegedDecisionTable 锁定「税友特权」生效条件：
// 特权 且（白名单关闭 或 客户已解除白名单限制）。白名单开启而未解除时完全按白名单规则走。
func TestHandleSyPrivilegedDecisionTable(t *testing.T) {
	const listed, unlisted = "91110108551385082Q", "913101165647980623"
	cases := []struct {
		name           string
		gateOn         bool
		exempt, syPriv bool
		code           string
		wantRejected   bool
		wantPrivileged bool
	}{
		{"白名单关闭_特权", false, false, true, unlisted, false, true},
		{"白名单关闭_无特权", false, false, false, unlisted, false, false},
		{"白名单开启_未解除_特权_名单内", true, false, true, listed, false, false},
		{"白名单开启_未解除_特权_名单外", true, false, true, unlisted, true, false},
		{"白名单开启_已解除_特权", true, true, true, unlisted, false, true},
		{"白名单开启_已解除_无特权", true, true, false, unlisted, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := memory.New()
			store.SeedLicense(&model.LicenseView{
				LicenseID: "LIC-SY", AppKey: "ak-sy", ClientUUID: "u-sy", Status: "ACTIVE",
				AllowInvoice: true, AllowTax: true, AllowlistExempt: tc.exempt, SyPrivileged: tc.syPriv,
			}, "sec-sy", "税友特权测试", "13800000003")
			up := &reqRecordingUpstream{}
			gate := allowlist.New(nil)
			if err := gate.LoadEntries([]*model.UpstreamAllowEntry{
				{CreditCode: listed, Provider: "sy", Invoice: true, Tax: true},
			}); err != nil {
				t.Fatal(err)
			}
			_ = gate.SetEnabled(context.Background(), tc.gateOn)

			orch := NewQueryOrchestrator("swfp",
				auth.New(store, secret.NewStore(store), auth.Md5Verifier{}),
				quota.New(store, store), billing.New(billing.DefaultTable()), up, store, nil).
				WithUpstreamAllowGate(gate)

			params := map[string]string{"creditCode": tc.code, "dataType": "tax"}
			signed := &model.SignedRequest{AppKey: "ak-sy", Sign: auth.Sign(params, "sec-sy"), BodyParams: params}
			resp := orch.Handle(context.Background(), signed, &model.QueryCommand{CreditCode: tc.code, DataType: "tax"})

			if tc.wantRejected {
				if resp.Head.ErrorCode != errs.ErrorCode(errs.BusiServiceNotOpen) || up.calls != 0 {
					t.Fatalf("应按白名单拒绝且不调上游, head=%+v calls=%d", resp.Head, up.calls)
				}
				return
			}
			if resp.Head.ErrorCode != "0" || up.calls != 1 {
				t.Fatalf("应放行并调上游 1 次, head=%+v calls=%d", resp.Head, up.calls)
			}
			if up.last.SyPrivileged != tc.wantPrivileged {
				t.Fatalf("SyPrivileged=%v, want %v", up.last.SyPrivileged, tc.wantPrivileged)
			}
		})
	}
}
