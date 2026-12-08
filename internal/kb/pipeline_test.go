package kb

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func TestQueryUnderstander_NormalizesAndFailsOpen(t *testing.T) {
	fm := fakemodel.New()
	fm.AddGenerateContent(`{"standard":"订单包邮门槛和基础运费是多少","expanded":["邮费","运费","免邮"]}`)
	u := LLMQueryUnderstander{Model: fm}
	got := u.Understand(t.Context(), "买多少钱才免邮啊，不够的话快递费几块")
	if got.Standard != "订单包邮门槛和基础运费是多少" || len(got.Expanded) != 3 {
		t.Fatalf("unexpected understanding: %+v", got)
	}
	if bm25 := BuildBM25Text(got.Standard, got.Expanded); bm25 != "订单包邮门槛和基础运费是多少 邮费 运费 免邮" {
		t.Fatalf("bm25 text = %q", bm25)
	}

	// Fail-open on model error
	fmErr := fakemodel.New()
	fmErr.AddGenerateError(errors.New("upstream 502"))
	gotErr := (LLMQueryUnderstander{Model: fmErr}).Understand(t.Context(), "原话不丢")
	if gotErr.Standard != "原话不丢" || len(gotErr.Expanded) != 0 {
		t.Fatalf("must fail-open to raw query, got %+v", gotErr)
	}
}

func TestSelfChecker_SufficientAndFailClosed(t *testing.T) {
	fm := fakemodel.New()
	fm.AddGenerateContent(`{"useful":false,"reason":"证据讲的是退货运费，未提换货运费"}`)
	sc := LLMSelfChecker{Model: fm}
	res := sc.Check(t.Context(), "换货运费谁承担", []string{"退货运费由买家承担"})
	if res.Useful || !strings.Contains(res.Reason, "换货") {
		t.Fatalf("unexpected self-check: %+v", res)
	}

	// Fail-closed on model error
	fmErr := fakemodel.New()
	fmErr.AddGenerateError(errors.New("timeout"))
	resErr := (LLMSelfChecker{Model: fmErr}).Check(t.Context(), "任何问题", []string{"证据"})
	if resErr.Useful {
		t.Fatalf("self-check must fail-closed on error, got %+v", resErr)
	}
}

type stubUnderstander struct{ out QueryUnderstanding }

func (s stubUnderstander) Understand(context.Context, string) QueryUnderstanding { return s.out }

type stubSelfCheck struct{ res SelfCheckResult }

func (s stubSelfCheck) Check(context.Context, string, []string) SelfCheckResult { return s.res }

type categoryAwareIndex struct {
	filteredHits   []VectorHit
	unfilteredHits []VectorHit
	seenCategories []string
}

func (c *categoryAwareIndex) DenseSearch(context.Context, []float32, int, string) ([]VectorHit, error) {
	return nil, nil
}
func (c *categoryAwareIndex) BM25Search(context.Context, string, int, string) ([]VectorHit, error) {
	return nil, nil
}
func (c *categoryAwareIndex) HybridSearch(_ context.Context, _ []float32, _ string, _, _ int, category string) ([]VectorHit, error) {
	c.seenCategories = append(c.seenCategories, category)
	if category != "" {
		return c.filteredHits, nil
	}
	return c.unfilteredHits, nil
}

func TestFAQPipeline_CategoryFallbackAndHeadTailCitations(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	idx := &categoryAwareIndex{
		filteredHits: nil, // simulates model guessing wrong category
		unfilteredHits: []VectorHit{
			{ID: 1, Question: "Q1", Answer: "A1", SectionPath: "S/1", ContentType: "spec"},
			{ID: 2, Question: "Q2", Answer: "A2", SectionPath: "S/2", ContentType: "spec"},
			{ID: 3, Question: "Q3", Answer: "A3", SectionPath: "S/3", ContentType: "spec"},
		},
	}
	pipe := FAQPipeline{
		Understander: stubUnderstander{out: QueryUnderstanding{Standard: "MH-LP100 参数", Expanded: []string{"规格"}}},
		Retriever: Retriever{
			Embedder: publishTestEmbedder(publishTestVectors),
			Index:    idx,
			Reranker: stubReranker{fn: func(_ string, docs []string, _ int) ([]RerankResult, error) {
				// Score order: idx 0 (0.95), idx 1 (0.85), idx 2 (0.70)
				return []RerankResult{{Index: 0, Score: 0.95}, {Index: 1, Score: 0.85}, {Index: 2, Score: 0.70}}, nil
			}},
			RecallTopK: 50,
			RerankTopK: 10,
		},
		SelfChecker: stubSelfCheck{res: SelfCheckResult{Useful: true, Reason: "证据完整"}},
		Recorder:    repo,
		MinScore:    0.3,
		TopK:        10,
	}

	res, err := pipe.Query(t.Context(), "MH-LP100 多大", "商品手册", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Sufficient {
		t.Fatalf("want sufficient=true after category fallback, got %+v", res)
	}
	if len(idx.seenCategories) != 2 || idx.seenCategories[0] != "商品手册" || idx.seenCategories[1] != "" {
		t.Fatalf("expected filtered then unfiltered fallback, got %v", idx.seenCategories)
	}
	// Head-tail order: [ID1 (best), ID3 (middle), ID2 (2nd best)]
	if len(res.Citations) != 3 || res.Citations[0].ID != 1 || res.Citations[1].ID != 3 || res.Citations[2].ID != 2 {
		t.Fatalf("citations not head-tail arranged: %+v", res.Citations)
	}
	if !strings.Contains(res.Evidence, "[1] Q1: A1") || !strings.Contains(res.Evidence, "[3] Q2: A2") {
		t.Fatalf("evidence formatting mismatch: %s", res.Evidence)
	}
}

func TestFAQPipeline_RefusesAndRecordsLowConfidence(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	conv, err := repo.CreateConversation(t.Context(), "u-test")
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Mechanical score gate blocks
	idxLow := &categoryAwareIndex{
		unfilteredHits: []VectorHit{{ID: 1, Question: "Q", Answer: "A", SectionPath: "S"}},
	}
	pipeLow := FAQPipeline{
		Retriever: Retriever{
			Embedder: publishTestEmbedder(publishTestVectors),
			Index:    idxLow,
			Reranker: stubReranker{fn: func(_ string, _ []string, _ int) ([]RerankResult, error) {
				return []RerankResult{{Index: 0, Score: 0.12}}, nil
			}},
		},
		SelfChecker: stubSelfCheck{res: SelfCheckResult{Useful: true}},
		Recorder:    repo,
		MinScore:    0.3,
	}
	res1, err := pipeLow.Query(t.Context(), "能帮我修汽车吗", "", &conv.ID)
	if err != nil || res1.Sufficient || res1.Source != store.LowConfSourceRetrieval {
		t.Fatalf("gate1 = %+v, err=%v", res1, err)
	}

	// Case 2: Semantic self-check gate blocks
	pipeSem := pipeLow
	pipeSem.Retriever.Reranker = stubReranker{fn: func(_ string, _ []string, _ int) ([]RerankResult, error) {
		return []RerankResult{{Index: 0, Score: 0.88}}, nil
	}}
	pipeSem.SelfChecker = stubSelfCheck{res: SelfCheckResult{Useful: false, Reason: "证据未覆盖国际快递"}}
	res2, err := pipeSem.Query(t.Context(), "寄去火星多少钱", "", &conv.ID)
	if err != nil || res2.Sufficient || res2.Source != store.LowConfSourceSelfCheck {
		t.Fatalf("gate2 = %+v, err=%v", res2, err)
	}

	rows, err := repo.ListLowConfidence(t.Context(), 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("low_confidence_questions = %d, %v", len(rows), err)
	}
	if rows[0].Source != store.LowConfSourceSelfCheck || rows[1].Source != store.LowConfSourceRetrieval {
		t.Fatalf("unexpected sources: %+v", rows)
	}
}

func TestFAQPipeline_SubquerySplitUsesMaxScoreAndGlobalSort(t *testing.T) {
	// Clause 0 ("你好想咨询一下") returns low score 0.08; Clause 1 ("MH-LP100 支持多重的猫") returns high score 0.94.
	idx := &categoryAwareIndex{
		unfilteredHits: []VectorHit{
			{ID: 1, Question: "闲聊", Answer: "无关", SectionPath: "S0"},
			{ID: 2, Question: "MH-LP100", Answer: "1.5kg 至 8kg", SectionPath: "S1"},
		},
	}
	pipe := FAQPipeline{
		Retriever: Retriever{
			Embedder: publishTestEmbedder(publishTestVectors),
			Index:    idx,
			Reranker: stubReranker{fn: func(query string, _ []string, _ int) ([]RerankResult, error) {
				if strings.Contains(query, "MH-LP100") {
					return []RerankResult{{Index: 1, Score: 0.94}, {Index: 0, Score: 0.05}}, nil
				}
				return []RerankResult{{Index: 0, Score: 0.08}}, nil
			}},
			RecallTopK:    10,
			RerankTopK:    5,
			SubquerySplit: true,
		},
		SelfChecker: stubSelfCheck{res: SelfCheckResult{Useful: true}},
		MinScore:    0.3,
		TopK:        5,
	}
	res, err := pipe.Query(t.Context(), "你好想咨询一下，MH-LP100 支持多重的猫？", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Sufficient {
		t.Fatalf("expected sufficient=true when clause 1 scores 0.94 despite clause 0 scoring 0.08, got %+v", res)
	}
	if len(res.Citations) == 0 || res.Citations[0].ID != 2 {
		t.Fatalf("expected global top hit (ID 2) at citation [1], got %+v", res.Citations)
	}
}

func TestFAQPipeline_PropagatesContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	idx := &categoryAwareIndex{
		unfilteredHits: []VectorHit{{ID: 1, Question: "Q", Answer: "A", SectionPath: "S"}},
	}
	pipe := FAQPipeline{
		Retriever: Retriever{
			Embedder: publishTestEmbedder(publishTestVectors),
			Index:    idx,
			Reranker: stubReranker{fn: func(_ string, _ []string, _ int) ([]RerankResult, error) {
				return []RerankResult{{Index: 0, Score: 0.9}}, nil
			}},
		},
		SelfChecker: LLMSelfChecker{Model: cancelOnGenerateModel{cancel: cancel}},
		MinScore:    0.3,
	}
	if _, err := pipe.Query(ctx, "退货", "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

type cancelOnGenerateModel struct{ cancel context.CancelFunc }

func (c cancelOnGenerateModel) Generate(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	c.cancel()
	return nil, context.Canceled
}

func (c cancelOnGenerateModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, context.Canceled
}
