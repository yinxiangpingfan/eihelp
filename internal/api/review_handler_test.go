package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/flywheel"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

type apiStubPublisher struct{ err error }

func (p apiStubPublisher) Resume(_ context.Context, ids []int64) (int, error) {
	if p.err != nil {
		return 0, p.err
	}
	return len(ids), nil
}

func TestReviewAndObservabilityHandlers(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()

	sugg := "示例答案"
	rid, err := repo.InsertReviewItem(ctx, "支持顺丰特快吗？", &sugg)
	if err != nil {
		t.Fatal(err)
	}
	snap := `[{"question":"运费","answer":"默认圆通中通","rerank_score":0.22,"section_path":"配送/快递"}]`
	lcqID, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{
		RawQuestion:     "能不能发顺丰特快",
		Source:          store.LowConfSourceRetrieval,
		RetrievedChunks: &snap,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetLowConfMatchedReview(ctx, lcqID, rid); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.InsertEvalRun(ctx, store.EvalTriggerManual, 300, map[string]float64{"recall_at_5": 0.90, "mrr": 0.80, "faithfulness": 0.95, "refusal_rate": 0.98}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.InsertEvalRun(ctx, store.EvalTriggerScheduled, 300, map[string]float64{"recall_at_5": 0.85, "mrr": 0.80, "faithfulness": 0.95, "refusal_rate": 0.98}); err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmpDir, "cost_by_intent.json"), []byte(`{"rows":[{"intent":"商品咨询","count":2,"tokens":4000,"avg_tokens":2000,"share":1}],"total_tokens":4000,"total_requests":2}`), 0o644)
	_ = os.WriteFile(filepath.Join(tmpDir, "confidence_calibration.json"), []byte(`{"recommended":{"threshold":0.26,"youden_j":0.88}}`), 0o644)

	reviewSvc := &flywheel.ReviewService{Store: repo, Publisher: apiStubPublisher{}}
	router := NewRouter(nil, nil,
		NewReviewHandler(reviewSvc),
		NewObservabilityHandler(repo, ObservabilityOptions{
			ReportsDir:      tmpDir,
			ActiveThreshold: 0.26,
			LangfuseEnabled: true,
			LangfuseURL:     "http://localhost:3000",
		}),
	)

	// 1. 列表 + 详情
	wQ := httptest.NewRecorder()
	router.ServeHTTP(wQ, httptest.NewRequest(http.MethodGet, "/api/review/queue?status=待审", nil))
	if wQ.Code != http.StatusOK || !strings.Contains(wQ.Body.String(), "支持顺丰特快吗") {
		t.Fatalf("queue = %d %s", wQ.Code, wQ.Body.String())
	}

	wD := httptest.NewRecorder()
	router.ServeHTTP(wD, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/review/%d", rid), nil))
	if wD.Code != http.StatusOK || !strings.Contains(wD.Body.String(), "默认圆通中通") {
		t.Fatalf("detail = %d %s", wD.Code, wD.Body.String())
	}

	// 2. 审核通过写回
	reqApp := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/review/%d/approve", rid), bytes.NewBufferString(`{"approved_answer":"支持补差价发顺丰特快。"}`))
	reqApp.Header.Set("Content-Type", "application/json")
	wA := httptest.NewRecorder()
	router.ServeHTTP(wA, reqApp)
	if wA.Code != http.StatusOK || !strings.Contains(wA.Body.String(), `"ok":true`) {
		t.Fatalf("approve = %d %s", wA.Code, wA.Body.String())
	}

	// 3. 观测总览(带下滑告警 recall_at_5 0.90 -> 0.85)
	wO := httptest.NewRecorder()
	router.ServeHTTP(wO, httptest.NewRequest(http.MethodGet, "/api/observability/overview", nil))
	if wO.Code != http.StatusOK || !strings.Contains(wO.Body.String(), `"in_sync":true`) || !strings.Contains(wO.Body.String(), `"recall_at_5"`) {
		t.Fatalf("overview = %d %s", wO.Code, wO.Body.String())
	}
}
