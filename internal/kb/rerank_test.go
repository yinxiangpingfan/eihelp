package kb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/config"
)

func TestReranker_SortsByScoreAndValidatesIndices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/rerank" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("auth header = %q", got)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req["model"] != DefaultRerankModel {
			t.Errorf("model = %v", req["model"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"index": 1, "relevance_score": 0.42},
				{"index": 2, "relevance_score": 0.91},
				{"index": 0, "relevance_score": 0.77},
			},
		})
	}))
	defer srv.Close()

	rr, err := NewReranker(srv.URL+"/v1", "sk-test", "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := rr.Rerank(t.Context(), "运费多少", []string{"a", "b", "c"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Index != 2 || got[1].Index != 0 {
		t.Fatalf("unexpected rerank order: %+v", got)
	}
}

func TestReranker_RejectsInvalidURLAndDuplicateIndex(t *testing.T) {
	if _, err := NewReranker("http://example.com/v1", "sk", "", nil); err == nil {
		t.Fatal("expected HTTPS error for non-loopback host")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"index": 0, "relevance_score": 0.5},
				{"index": 0, "relevance_score": 0.4},
			},
		})
	}))
	defer srv.Close()
	rr, err := NewReranker(srv.URL+"/v1", "sk", "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rr.Rerank(t.Context(), "q", []string{"a", "b"}, 2); err == nil {
		t.Fatal("expected duplicate index error")
	}
}

func TestRerankerLive(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_RERANK") != "1" {
		t.Skip("set EIHELP_LIVE_RERANK=1 to run live SiliconFlow rerank smoke test")
	}
	cfg, err := config.Load("../../.env")
	if err != nil {
		t.Fatal(err)
	}
	rr, err := NewReranker(cfg.RerankBaseURL, cfg.RerankAPIKey, cfg.RerankModel, nil)
	if err != nil {
		t.Fatal(err)
	}
	docs := []string{
		"智能猫砂盆 Pro 型号 MH-LP100，适用体重 1.5kg 至 8kg，9L 容量",
		"单笔订单实付满 99 元包邮，未满 99 元收取基础运费 6 元",
		"普通订单支持 7 天无理由退货",
	}
	res, err := rr.Rerank(t.Context(), "买不够99块邮费收几块钱", docs, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 || res[0].Index != 1 {
		t.Fatalf("expected shipping doc (index 1) first, got %+v", res)
	}
	t.Logf("live rerank top1: idx=%d score=%.4f (%s)", res[0].Index, res[0].Score, strings.TrimSpace(docs[res[0].Index]))
}
