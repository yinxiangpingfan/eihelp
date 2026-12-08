package kbadmin

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestRagEvalOverview_MissingAndPresent(t *testing.T) {
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "rag_eval.json")
	h := NewWithOptions(testService{}, adminHost, Options{ReportPath: reportPath})

	// Missing report returns present=false without error
	res := request(h, "GET", "/api/rag-eval/overview", "", "")
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"present":false`) {
		t.Fatalf("missing overview: status=%d body=%s", res.Code, res.Body)
	}

	// Present report returns exact JSON payload
	payload := `{"meta":{"total_samples":300},"retrieval":{"hybrid_rerank":{"overall":{"recall":0.9,"mrr":0.85}}}}`
	if err := os.WriteFile(reportPath, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	res = request(h, "GET", "/api/rag-eval/overview", "", "")
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"present":true`) || !strings.Contains(res.Body.String(), `"mrr":0.85`) {
		t.Fatalf("present overview: status=%d body=%s", res.Code, res.Body)
	}

	// Static assets served with strict CSP
	for _, p := range []string{"/rag-eval", "/rageval.css", "/rageval.js"} {
		if r := request(h, "GET", p, "", ""); r.Code != 200 {
			t.Errorf("GET %s = %d", p, r.Code)
		}
	}
}

func TestRagEvalFaithCases_ListAndUpdate(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	if err := repo.UpsertFaithCase(t.Context(), store.FaithCaseInput{
		EvalID:    "A1",
		Bucket:    "A_policy",
		Query:     "退货政策",
		Answer:    "支持30天退货[1]",
		Reason:    "证据只写7天",
		Citations: []map[string]any{{"n": 1, "section_path": "退货政策", "question": "退货", "answer": "7天无理由"}},
	}); err != nil {
		t.Fatal(err)
	}
	h := NewWithOptions(testService{}, adminHost, Options{FaithCases: repo})

	res := request(h, "GET", "/api/rag-eval/faith-cases?status=未解决&page=1&size=10", "", "")
	var listResp struct {
		Items  []faithCaseDTO   `json:"items"`
		Total  int64            `json:"total"`
		Counts map[string]int64 `json:"counts"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &listResp); res.Code != 200 || err != nil {
		t.Fatalf("list: status=%d body=%s err=%v", res.Code, res.Body, err)
	}
	if listResp.Total != 1 || len(listResp.Items) != 1 || listResp.Items[0].EvalID != "A1" {
		t.Fatalf("unexpected list: %+v", listResp)
	}

	// Missing resolution must return 400
	bad := request(h, "POST", "/api/rag-eval/faith-cases/1/status", "application/json", `{"status":"已解决","resolution":""}`)
	if bad.Code != 400 {
		t.Fatalf("expected 400 for empty resolution, got %d: %s", bad.Code, bad.Body)
	}

	// Valid update succeeds
	ok := request(h, "POST", "/api/rag-eval/faith-cases/1/status", "application/json", `{"status":"已解决","resolution":"已修正提示词"}`)
	if ok.Code != 200 || !strings.Contains(ok.Body.String(), `"status":"已解决"`) {
		t.Fatalf("update failed: status=%d body=%s", ok.Code, ok.Body)
	}

	// Eval relapse sets relapsed=true
	if err := repo.UpsertFaithCase(t.Context(), store.FaithCaseInput{
		EvalID: "A1", Bucket: "A_policy", Query: "退货政策", Answer: "再次编造[1]", Reason: "又编了",
	}); err != nil {
		t.Fatal(err)
	}
	relRes := request(h, "GET", "/api/rag-eval/faith-cases?status=未解决", "", "")
	if !strings.Contains(relRes.Body.String(), `"relapsed":true`) {
		t.Fatalf("expected relapsed=true after recurrence, got %s", relRes.Body)
	}

	// Manual revert clears resolved_at so relapsed=false
	rev := request(h, "POST", "/api/rag-eval/faith-cases/1/status", "application/json", `{"status":"未解决","resolution":""}`)
	if rev.Code != 200 || !strings.Contains(rev.Body.String(), `"relapsed":false`) {
		t.Fatalf("manual revert should set relapsed=false: status=%d body=%s", rev.Code, rev.Body)
	}

	// Unknown ID returns 404
	if nf := request(h, "POST", "/api/rag-eval/faith-cases/9999/status", "application/json", `{"status":"已解决","resolution":"ok"}`); nf.Code != 404 {
		t.Fatalf("want 404 for unknown id, got %d", nf.Code)
	}

	// Cross-origin POST must be blocked with 403
	csrfReq := httptest.NewRequest("POST", "http://"+adminHost+"/api/rag-eval/faith-cases/1/status", strings.NewReader(`{"status":"已解决","resolution":"x"}`))
	csrfReq.Header.Set("Origin", "http://evil.example")
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfRes := httptest.NewRecorder()
	h.ServeHTTP(csrfRes, csrfReq)
	if csrfRes.Code != 403 {
		t.Fatalf("expected 403 on cross-origin faith-case write, got %d", csrfRes.Code)
	}
}
