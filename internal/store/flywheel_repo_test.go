package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestFlywheelRepo_QueueAndLowConfLifecycle(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()

	// 1. 插入三条低置信度问题：有召回快照 / 空数组快照 / NULL 快照
	snapHit := `[{"question":"运费","answer":"满99包邮","rerank_score":0.42,"section_path":"配送/运费"}]`
	snapEmpty := `[]`
	id1, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{
		RawQuestion:     "猫咪可以吃巧克力吗",
		Source:          store.LowConfSourceRetrieval,
		RetrievedChunks: &snapEmpty,
	})
	if err != nil {
		t.Fatalf("insert lcq1: %v", err)
	}
	id2, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{
		RawQuestion:     "家里的猫误食了巧克力怎么办",
		Source:          store.LowConfSourceSelfCheck,
		RetrievedChunks: &snapHit,
	})
	if err != nil {
		t.Fatalf("insert lcq2: %v", err)
	}
	id3, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{
		RawQuestion: "这个回答没帮到我",
		Source:      store.LowConfSourceFeedback,
	})
	if err != nil {
		t.Fatalf("insert lcq3: %v", err)
	}

	unmatched, err := repo.FetchUnmatchedLowConf(ctx, 10)
	if err != nil || len(unmatched) != 3 {
		t.Fatalf("FetchUnmatchedLowConf = %d, err=%v", len(unmatched), err)
	}
	if unmatched[0].ID != id1 || unmatched[0].RetrievedChunks == nil || *unmatched[0].RetrievedChunks != "[]" {
		t.Fatalf("lcq1 empty snapshot not preserved: %+v", unmatched[0])
	}
	if unmatched[2].RetrievedChunks != nil {
		t.Fatalf("lcq3 nil snapshot should stay nil, got %q", *unmatched[2].RetrievedChunks)
	}

	// 2. 新建缺口 + 归并累加
	sugg := "巧克力对猫有毒，请立即联系宠物医院。"
	rid, err := repo.InsertReviewItem(ctx, "猫咪误食巧克力怎么办？", &sugg)
	if err != nil {
		t.Fatalf("InsertReviewItem: %v", err)
	}
	if err := repo.SetLowConfMatchedReview(ctx, id1, rid); err != nil {
		t.Fatalf("SetLowConfMatchedReview 1: %v", err)
	}
	if err := repo.IncrementReviewOccurrence(ctx, rid); err != nil {
		t.Fatalf("IncrementReviewOccurrence: %v", err)
	}
	if err := repo.SetLowConfMatchedReview(ctx, id2, rid); err != nil {
		t.Fatalf("SetLowConfMatchedReview 2: %v", err)
	}

	unmatched, err = repo.FetchUnmatchedLowConf(ctx, 10)
	if err != nil || len(unmatched) != 1 || unmatched[0].ID != id3 {
		t.Fatalf("after matching 2 rows, want only id3 unmatched, got %+v err=%v", unmatched, err)
	}

	// 3. 详情与列表排序
	item, raws, err := repo.GetReviewDetail(ctx, rid)
	if err != nil {
		t.Fatalf("GetReviewDetail: %v", err)
	}
	if item.OccurrenceCount != 2 || len(raws) != 2 {
		t.Fatalf("want count=2 and 2 raws, got count=%d raws=%d", item.OccurrenceCount, len(raws))
	}

	// 4. 审核驳回后不再允许再次变更，但累加计数不复活状态
	ok, err := repo.UpdateReviewStatus(ctx, rid, store.ReviewStatusRejected, nil)
	if err != nil || !ok {
		t.Fatalf("reject failed: ok=%v err=%v", ok, err)
	}
	ok2, err := repo.UpdateReviewStatus(ctx, rid, store.ReviewStatusRejected, nil)
	if err != nil || ok2 {
		t.Fatalf("second reject must return ok=false, got ok=%v err=%v", ok2, err)
	}
	if err := repo.IncrementReviewOccurrence(ctx, rid); err != nil {
		t.Fatalf("increment on rejected: %v", err)
	}
	item, _, err = repo.GetReviewDetail(ctx, rid)
	if err != nil || item.ReviewStatus != store.ReviewStatusRejected || item.OccurrenceCount != 3 {
		t.Fatalf("rejected item must not resurrect: %+v err=%v", item, err)
	}
}

func TestFlywheelRepo_ApproveAndRollbackChunk(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()

	rid, err := repo.InsertReviewItem(ctx, "支持货到付款吗？", nil)
	if err != nil {
		t.Fatal(err)
	}
	chunkID, err := repo.InsertPendingFlywheelChunk(ctx, rid, "支持货到付款吗？", "目前暂不支持货到付款。", true)
	if err != nil || chunkID <= 0 {
		t.Fatalf("InsertPendingFlywheelChunk: id=%d err=%v", chunkID, err)
	}
	pending, err := repo.PendingKnowledge(ctx, []int64{chunkID}, 10)
	if err != nil || len(pending) != 1 || pending[0].Category != "飞轮沉淀" || !pending[0].IsKeyClause {
		t.Fatalf("PendingKnowledge mismatch: %+v err=%v", pending, err)
	}
	if err := repo.DeleteKnowledgeChunks(ctx, []int64{chunkID}); err != nil {
		t.Fatalf("DeleteKnowledgeChunks: %v", err)
	}
	pending, err = repo.PendingKnowledge(ctx, []int64{chunkID}, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("chunk should be rolled back, got %+v err=%v", pending, err)
	}

	// 空答案审核通过必须报错
	empty := "   "
	if _, err := repo.UpdateReviewStatus(ctx, rid, store.ReviewStatusApproved, &empty); !errors.Is(err, store.ErrEmptyApprovedAnswer) {
		t.Fatalf("want ErrEmptyApprovedAnswer, got %v", err)
	}
	ans := "目前仅支持在线支付，暂不支持货到付款。"
	ok, err := repo.UpdateReviewStatus(ctx, rid, store.ReviewStatusApproved, &ans)
	if err != nil || !ok {
		t.Fatalf("approve failed: ok=%v err=%v", ok, err)
	}
}

func TestFlywheelRepo_EvalRuns(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()

	if _, err := repo.InsertEvalRun(ctx, "非法触发", 10, map[string]float64{"mrr": 0.5}); !errors.Is(err, store.ErrInvalidEvalTrigger) {
		t.Fatalf("want ErrInvalidEvalTrigger, got %v", err)
	}
	id1, err := repo.InsertEvalRun(ctx, store.EvalTriggerManual, 300, map[string]float64{"recall_at_5": 0.85, "mrr": 0.72, "faithfulness": 0.91})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := repo.InsertEvalRun(ctx, store.EvalTriggerScheduled, 300, map[string]float64{"recall_at_5": 0.88, "mrr": 0.75, "faithfulness": 0.93})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := repo.ListEvalRuns(ctx, 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListEvalRuns: len=%d err=%v", len(runs), err)
	}
	if runs[0].ID != id2 || runs[1].ID != id1 {
		t.Fatalf("want newest first (%d, %d), got (%d, %d)", id2, id1, runs[0].ID, runs[1].ID)
	}
	var m map[string]float64
	if err := json.Unmarshal([]byte(runs[0].Metrics), &m); err != nil || m["recall_at_5"] != 0.88 {
		t.Fatalf("unexpected metrics JSON: %q err=%v", runs[0].Metrics, err)
	}
}
