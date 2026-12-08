package flywheel

import (
	"context"
	"errors"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

type stubNormalizer struct {
	fn func(ctx context.Context, raw string, candidates []store.ReviewCandidate) (NormalizeResult, error)
}

func (s stubNormalizer) NormalizeAndMatch(ctx context.Context, raw string, candidates []store.ReviewCandidate) (NormalizeResult, error) {
	return s.fn(ctx, raw, candidates)
}

type stubPublisher struct {
	calls [][]int64
	err   error
}

func (s *stubPublisher) Resume(_ context.Context, onlyIDs []int64) (int, error) {
	cp := make([]int64, len(onlyIDs))
	copy(cp, onlyIDs)
	s.calls = append(s.calls, cp)
	if s.err != nil {
		return 0, s.err
	}
	return len(onlyIDs), nil
}

func TestPipeline_SerialDedupHallucinatedIDAndRejectNotResurrected(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()

	// 先插入 3 条未归并原话: 第 1 条新建, 第 2 条应看到第 1 条新建的候选并归并, 第 3 条模拟幻觉 ID 跳过
	id1, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{RawQuestion: "猫能吃巧克力吗", Source: store.LowConfSourceRetrieval})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{RawQuestion: "猫咪误食巧克力咋办", Source: store.LowConfSourceFeedback})
	if err != nil {
		t.Fatal(err)
	}
	id3, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{RawQuestion: "能开发票吗", Source: store.LowConfSourceSelfCheck})
	if err != nil {
		t.Fatal(err)
	}
	_ = id1
	_ = id2

	p := &Pipeline{
		Store: repo,
		Normalizer: stubNormalizer{fn: func(_ context.Context, raw string, cands []store.ReviewCandidate) (NormalizeResult, error) {
			switch raw {
			case "猫能吃巧克力吗":
				return NormalizeResult{NormalizedQuestion: "猫咪可以吃巧克力吗？", AISuggestedAnswer: "不可以，巧克力对猫有毒。"}, nil
			case "猫咪误食巧克力咋办":
				if len(cands) == 0 {
					return NormalizeResult{}, errors.New("serial invariant broken: candidate from first row missing")
				}
				mid := cands[0].ID
				return NormalizeResult{NormalizedQuestion: "猫咪误食巧克力怎么办？", MatchedQuestionID: &mid}, nil
			default:
				bogus := int64(999999)
				return NormalizeResult{NormalizedQuestion: "支持开发票吗？", MatchedQuestionID: &bogus}, nil
			}
		}},
	}

	stats, err := p.ProcessPending(ctx, 50)
	if err != nil {
		t.Fatalf("ProcessPending: %v", err)
	}
	if stats.Processed != 2 || stats.Created != 1 || stats.Merged != 1 || stats.Skipped != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// id3 因为幻觉 ID 被跳过, 游标仍在 unmatched 里
	rem, err := repo.FetchUnmatchedLowConf(ctx, 10)
	if err != nil || len(rem) != 1 || rem[0].ID != id3 {
		t.Fatalf("hallucinated row must stay unmatched, got %+v err=%v", rem, err)
	}

	// 驳回后再次命中同义问题, 只累加次数不复活为待审
	items, err := repo.ListReviewQueue(ctx, store.ReviewStatusPending)
	if err != nil || len(items) != 1 || items[0].OccurrenceCount != 2 {
		t.Fatalf("unexpected pending queue: %+v err=%v", items, err)
	}
	rid := items[0].ID
	if ok, err := repo.UpdateReviewStatus(ctx, rid, store.ReviewStatusRejected, nil); err != nil || !ok {
		t.Fatalf("reject failed: ok=%v err=%v", ok, err)
	}
	if _, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{RawQuestion: "巧克力猫能舔一口吗", Source: store.LowConfSourceFeedback}); err != nil {
		t.Fatal(err)
	}
	p.Normalizer = stubNormalizer{fn: func(_ context.Context, raw string, cands []store.ReviewCandidate) (NormalizeResult, error) {
		if raw == "巧克力猫能舔一口吗" {
			return NormalizeResult{NormalizedQuestion: "猫咪可以吃巧克力吗？", MatchedQuestionID: &rid}, nil
		}
		return NormalizeResult{NormalizedQuestion: "支持开具发票吗？"}, nil
	}}
	stats2, err := p.ProcessPending(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Processed != 2 || stats2.Merged != 1 || stats2.Created != 1 {
		t.Fatalf("unexpected round2 stats: %+v", stats2)
	}
	item, _, err := repo.GetReviewDetail(ctx, rid)
	if err != nil || item.ReviewStatus != store.ReviewStatusRejected || item.OccurrenceCount != 3 {
		t.Fatalf("rejected item resurrected or wrong count: %+v err=%v", item, err)
	}
}

func TestReviewService_ApproveRollbackOnPublishFailureThenRetrySucceeds(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()

	rid, err := repo.InsertReviewItem(ctx, "海外地区支持配送吗？", nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 向量化失败 -> 必须回滚 pending chunk 且状态保持待审
	pub := &stubPublisher{err: errors.New("milvus unavailable")}
	svc := &ReviewService{Store: repo, Publisher: pub}
	if _, err := svc.Approve(ctx, rid, "目前暂不支持海外直邮。", ""); !errors.Is(err, ErrPublishFailed) {
		t.Fatalf("want ErrPublishFailed, got %v", err)
	}
	pending, err := repo.PendingKnowledge(ctx, nil, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending chunk must be rolled back on publish failure, got %+v err=%v", pending, err)
	}
	item, _, err := repo.GetReviewDetail(ctx, rid)
	if err != nil || item.ReviewStatus != store.ReviewStatusPending {
		t.Fatalf("review status must remain 待审 after rollback, got %+v err=%v", item, err)
	}

	// 2. 重试成功 -> 写库 + 发布 + 状态置「通过」
	pub.err = nil
	res, err := svc.Approve(ctx, rid, "目前仅支持中国大陆地区配送，暂不支持海外直邮。", "")
	if err != nil {
		t.Fatalf("retry approve failed: %v", err)
	}
	if len(res.ChunkIDs) != 1 || len(pub.calls) != 2 {
		t.Fatalf("unexpected approve result: %+v calls=%v", res, pub.calls)
	}
	item, _, err = repo.GetReviewDetail(ctx, rid)
	if err != nil || item.ReviewStatus != store.ReviewStatusApproved || item.ApprovedAnswer == nil {
		t.Fatalf("want 通过 with approved_answer, got %+v err=%v", item, err)
	}

	// 3. 再次审核必须返回冲突
	if _, err := svc.Approve(ctx, rid, "重复提交", ""); !errors.Is(err, store.ErrReviewConflict) {
		t.Fatalf("second approve want ErrReviewConflict, got %v", err)
	}
}
