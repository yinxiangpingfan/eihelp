package kb

import (
	"context"
	"slices"
	"testing"
)

type stubHybridIndex struct {
	denseHits  []VectorHit
	bm25Hits   []VectorHit
	hybridHits []VectorHit
	lastBM25   string
	lastCat    string
	lastRecall int
	calls      []string
}

func (s *stubHybridIndex) DenseSearch(_ context.Context, _ []float32, topK int, category string) ([]VectorHit, error) {
	s.calls = append(s.calls, "dense")
	s.lastCat = category
	if len(s.denseHits) > topK {
		return s.denseHits[:topK], nil
	}
	return s.denseHits, nil
}

func (s *stubHybridIndex) BM25Search(_ context.Context, text string, topK int, category string) ([]VectorHit, error) {
	s.calls = append(s.calls, "bm25")
	s.lastBM25 = text
	s.lastCat = category
	if len(s.bm25Hits) > topK {
		return s.bm25Hits[:topK], nil
	}
	return s.bm25Hits, nil
}

func (s *stubHybridIndex) HybridSearch(_ context.Context, _ []float32, bm25Text string, topK, recallTopK int, category string) ([]VectorHit, error) {
	s.calls = append(s.calls, "hybrid")
	s.lastBM25 = bm25Text
	s.lastCat = category
	s.lastRecall = recallTopK
	if len(s.hybridHits) > topK {
		return s.hybridHits[:topK], nil
	}
	return s.hybridHits, nil
}

type stubReranker struct {
	fn func(query string, docs []string, topN int) ([]RerankResult, error)
}

func (s stubReranker) Rerank(_ context.Context, query string, docs []string, topN int) ([]RerankResult, error) {
	return s.fn(query, docs, topN)
}

func TestSplitClauses(t *testing.T) {
	got := SplitClauses("我在新疆下单80块钱，运费怎么算，会员免运费能不能抵？")
	want := []string{"我在新疆下单80块钱", "运费怎么算", "会员免运费能不能抵"}
	if !slices.Equal(got, want) {
		t.Fatalf("SplitClauses = %#v, want %#v", got, want)
	}
	// Short fragment (<4 runes) is ignored, leaving 1 clause → returns original query unchanged
	single := SplitClauses("退货，怎么办")
	if !slices.Equal(single, []string{"退货，怎么办"}) {
		t.Fatalf("short clause split = %#v", single)
	}
}

func TestMergeRoundRobin_DedupsIDAndSpreadsSections(t *testing.T) {
	l1 := []VectorHit{
		{ID: 1, SectionPath: "S1"},
		{ID: 2, SectionPath: "S1"},
		{ID: 3, SectionPath: "S2"},
	}
	l2 := []VectorHit{
		{ID: 4, SectionPath: "S3"},
		{ID: 1, SectionPath: "S1"}, // dup ID
	}
	got := MergeRoundRobin([][]VectorHit{l1, l2})
	ids := make([]int64, len(got))
	for i, h := range got {
		ids[i] = h.ID
	}
	// Round 0: ID 1 (S1), ID 4 (S3); Round 1: ID 2 (S1 -> tail), ID 1 (dup); Round 2: ID 3 (S2); tail: ID 2
	want := []int64{1, 4, 3, 2}
	if !slices.Equal(ids, want) {
		t.Fatalf("MergeRoundRobin IDs = %v, want %v", ids, want)
	}
}

func TestArrangeHeadTail(t *testing.T) {
	got := ArrangeHeadTail([]int{1, 2, 3, 4, 5})
	want := []int{1, 3, 4, 5, 2}
	if !slices.Equal(got, want) {
		t.Fatalf("ArrangeHeadTail = %v, want %v", got, want)
	}
	if got2 := ArrangeHeadTail([]int{1, 2}); !slices.Equal(got2, []int{1, 2}) {
		t.Fatalf("len 2 = %v", got2)
	}
}

func TestRetriever_FourStrategiesAndBM25TextSeparation(t *testing.T) {
	idx := &stubHybridIndex{
		denseHits:  []VectorHit{{ID: 10, Question: "Q10", Answer: "A10"}},
		bm25Hits:   []VectorHit{{ID: 20, Question: "MH-LP100", Answer: "猫砂盆"}},
		hybridHits: []VectorHit{{ID: 10, Question: "Q10", Answer: "A10"}, {ID: 20, Question: "MH-LP100", Answer: "猫砂盆"}},
	}
	var embeddedQuery, rerankQuery string
	r := Retriever{
		Embedder: publishTestEmbedder(func(ctx context.Context, inputs []string) ([][]float32, error) {
			embeddedQuery = inputs[0]
			return publishTestVectors(ctx, inputs)
		}),
		Index: idx,
		Reranker: stubReranker{fn: func(query string, docs []string, topN int) ([]RerankResult, error) {
			rerankQuery = query
			return []RerankResult{{Index: 1, Score: 0.95}, {Index: 0, Score: 0.40}}, nil
		}},
		RecallTopK:    50,
		RerankTopK:    10,
		SubquerySplit: false,
	}

	hits, err := r.Search(t.Context(), SearchRequest{
		Query:    "运费怎么算",
		BM25Text: "运费怎么算 邮费 包邮",
		Strategy: StrategyHybridRerank,
		Category: "开票与配送",
	})
	if err != nil {
		t.Fatal(err)
	}
	if embeddedQuery != "运费怎么算" || rerankQuery != "运费怎么算" {
		t.Fatalf("dense/rerank should use clean Query, got embed=%q rerank=%q", embeddedQuery, rerankQuery)
	}
	if idx.lastBM25 != "运费怎么算 邮费 包邮" || idx.lastCat != "开票与配送" || idx.lastRecall != 50 {
		t.Fatalf("BM25/filter/recall mismatch: bm25=%q cat=%q recall=%d", idx.lastBM25, idx.lastCat, idx.lastRecall)
	}
	if len(hits) != 2 || hits[0].ID != 20 || hits[0].RerankScore != 0.95 {
		t.Fatalf("reranked hits mismatch: %+v", hits)
	}
}
