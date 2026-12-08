package graph

import (
	"context"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
)

func TestExtractOrderID_EdgeCases(t *testing.T) {
	cases := []struct {
		text   string
		userID string
		want   string
	}{
		{"我2026年买的订单1001想退款", "u1", "1001"},
		{"顺丰 SF12345678 的订单 1001 想退", "u1", "1001"},
		{"138-0013-8000 下的订单 2002 想退", "u1", "2002"},
		{"我花 1001.5 元买的东西想退", "u1", ""},
		{"我花 1001元买的东西想退", "u1", ""},
		{"2026年买的商品想退货", "u1", ""},
		{"手机号 13800138000 想退款", "u1", ""},
		{"MH-1001 型号能退吗", "u1", ""},
		{"单号：1001 能退吗", "u1", "1001"},
	}
	for _, tc := range cases {
		if got := extractOrderID(tc.text, tc.userID); got != tc.want {
			t.Errorf("extractOrderID(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestCleanCorefOutput_PreservesInnerUnpairedQuotes(t *testing.T) {
	if got := cleanCorefOutput("什么是「七天无理由」"); got != "什么是「七天无理由」" {
		t.Fatalf("unexpected trim of inner quote: %q", got)
	}
	if got := cleanCorefOutput("「订单 1001 能退吗」"); got != "订单 1001 能退吗" {
		t.Fatalf("expected outer pair stripped, got %q", got)
	}
}

func TestInterceptSubmitRefund_RejectsMismatchedLockedOrder(t *testing.T) {
	tc := schema.ToolCall{
		ID:       "call_mismatch",
		Function: schema.FunctionCall{Name: "submit_refund", Arguments: `{"order_id":"2002"}`},
	}
	_, action, notOwned, status := interceptSubmitRefund(tc, "u1", "1001")
	if action != nil || notOwned || status.Status != "error" {
		t.Fatalf("expected mismatch error without refund_form, got action=%+v notOwned=%v status=%+v", action, notOwned, status)
	}
}

type zeroIDPolicyStub struct{}

func (zeroIDPolicyStub) SearchHybridRerank(_ context.Context, _ string) ([]kb.VectorHit, error) {
	return []kb.VectorHit{
		{ID: 0, Question: "Q1", Answer: "A1", RerankScore: 0.8},
		{ID: 0, Question: "Q2", Answer: "A2", RerankScore: 0.7},
	}, nil
}

func TestSearchPolicyQueries_ZeroIDHitsDoNotCollide(t *testing.T) {
	rt := &nodeRuntime{policy: zeroIDPolicyStub{}}
	ranked, errs, err := rt.searchPolicyQueries(context.Background(), []string{"q1", "q2"})
	if err != nil || errs != 0 || len(ranked) != 2 {
		t.Fatalf("expected 2 distinct zero-ID hits, got len=%d errs=%d err=%v", len(ranked), errs, err)
	}
}
