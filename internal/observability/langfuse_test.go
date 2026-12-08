package observability

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestTracker_DisabledIsNoOp(t *testing.T) {
	tr := New(Config{})
	if tr.Enabled() {
		t.Fatal("empty config must be disabled")
	}
	if tr.Handler() != nil {
		t.Fatal("disabled tracker must return nil handler")
	}
	ctx, tid := tr.StartTurnTrace(context.Background(), "chat", 1, "u1", "hi")
	if tid != "" || TraceIDFromContext(ctx) != "" {
		t.Fatalf("disabled tracker must not allocate trace id, got %q", tid)
	}
	tr.TagIntent(ctx, "商品咨询", 0.9, "knowledge")
	tr.FinishTrace(ctx, "t1", "商品咨询", 0.9, "knowledge", "ok")
	tr.Flush()
	if _, err := tr.QueryCostByIntent(context.Background(), 7); err == nil {
		t.Fatal("disabled QueryCostByIntent must fail clearly")
	}
}

func TestTracker_TagIntentAndFinishTrace(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	var authHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		authHeader = r.Header.Get("Authorization")
		if r.URL.Path == "/api/public/ingestion" {
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
				bodies = append(bodies, payload)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"successes":[],"errors":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	tr := New(Config{
		PublicKey:  "pk-test",
		SecretKey:  "sk-test",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	defer tr.Flush()

	ctx, traceID := tr.StartTurnTrace(context.Background(), "chat_turn", 42, "u100", "猫粮怎么选")
	if traceID == "" || TraceIDFromContext(ctx) != traceID {
		t.Fatalf("traceID mismatch: %q vs %q", traceID, TraceIDFromContext(ctx))
	}
	tr.TagIntent(ctx, "商品咨询", 0.95, "knowledge")
	tr.FinishTrace(ctx, traceID, "商品咨询", 0.95, "knowledge", "推荐全价猫粮")
	tr.Flush()

	mu.Lock()
	defer mu.Unlock()
	if !strings.HasPrefix(authHeader, "Basic ") {
		t.Fatalf("expected Basic auth header, got %q", authHeader)
	}
	if len(bodies) < 2 {
		t.Fatalf("expected at least 2 ingestion requests (TagIntent + FinishTrace), got %d", len(bodies))
	}
	raw, _ := json.Marshal(bodies[0])
	if !strings.Contains(string(raw), `"intent:商品咨询"`) || !strings.Contains(string(raw), traceID) {
		t.Fatalf("TagIntent payload missing intent tag or traceID: %s", string(raw))
	}
	rawEnd, _ := json.Marshal(bodies[1])
	if !strings.Contains(string(rawEnd), `"推荐全价猫粮"`) || !strings.Contains(string(rawEnd), `"intent:商品咨询"`) {
		t.Fatalf("FinishTrace payload missing output or intent tag: %s", string(rawEnd))
	}
}

func TestTracker_QueryCostByIntent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/public/metrics" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": [
				{"tags": ["intent:商品咨询"], "traceId": "t1", "sum_totalTokens": "1500"},
				{"tags": ["intent:商品咨询"], "traceId": "t2", "sum_totalTokens": 2500},
				{"tags": "intent:售后", "traceId": "t3", "sum_totalTokens": 6000},
				{"tags": ["other"], "traceId": "t4", "sum_totalTokens": 9999}
			]
		}`))
	}))
	defer srv.Close()

	tr := New(Config{
		PublicKey:  "pk-test",
		SecretKey:  "sk-test",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	defer tr.Flush()

	report, err := tr.QueryCostByIntent(context.Background(), 7)
	if err != nil {
		t.Fatalf("QueryCostByIntent: %v", err)
	}
	if report.TotalTokens != 10000 || report.TotalRequests != 3 || len(report.Rows) != 2 {
		t.Fatalf("unexpected report totals: %+v", report)
	}
	if report.Rows[0].Intent != "售后" || report.Rows[0].Tokens != 6000 || report.Rows[0].Share != 0.6 {
		t.Fatalf("expected 售后 top spender, got %+v", report.Rows[0])
	}
	if report.Rows[1].Intent != "商品咨询" || report.Rows[1].Count != 2 || report.Rows[1].AvgTokens != 2000 {
		t.Fatalf("unexpected 商品咨询 row: %+v", report.Rows[1])
	}
	txt := FormatCostReport(report)
	if !strings.Contains(txt, "最烧钱") || !strings.Contains(txt, "售后") {
		t.Fatalf("formatted report missing highlight: %s", txt)
	}
}
