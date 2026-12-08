package kb

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
)

const (
	StrategyVector       = "vector"
	StrategyBM25         = "bm25"
	StrategyHybrid       = "hybrid"
	StrategyHybridRerank = "hybrid_rerank"

	minClauseRunes  = 4
	maxSplitClauses = 4
)

// HybridIndex is the Milvus retrieval contract needed by all four strategies.
type HybridIndex interface {
	DenseSearch(ctx context.Context, vector []float32, topK int, category string) ([]VectorHit, error)
	BM25Search(ctx context.Context, text string, topK int, category string) ([]VectorHit, error)
	HybridSearch(ctx context.Context, vector []float32, bm25Text string, topK, recallTopK int, category string) ([]VectorHit, error)
}

// SearchRequest specifies a knowledge retrieval call.
type SearchRequest struct {
	Query      string // 干净的标准问法，用于 dense 嵌入与 rerank
	BM25Text   string // 可选：标准问法 + 同义词扩展，仅作用于 BM25 侧；空则回落 Query
	Strategy   string // vector | bm25 | hybrid | hybrid_rerank（默认）
	TopK       int    // 最终返回条数，<=0 用 Retriever.RerankTopK
	Category   string // 可选元数据精确过滤
	DisableSub bool   // 内部递归或单句调试时禁用子句拆分
}

// Retriever orchestrates dense / BM25 / hybrid RRF / hybrid+rerank retrieval.
type Retriever struct {
	Embedder      TextEmbedder
	Index         HybridIndex
	Reranker      TextReranker
	RecallTopK    int
	RerankTopK    int
	SubquerySplit bool
}

// SplitClauses splits multi-intent queries by punctuation; keeps clauses with >= 4 runes.
// Returns [query] unchanged when fewer than 2 clauses are produced.
func SplitClauses(query string) []string {
	parts := strings.FieldsFunc(query, func(r rune) bool {
		return strings.ContainsRune(",，;；?？。", r)
	})
	clauses := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if utf8.RuneCountInString(trimmed) >= minClauseRunes {
			clauses = append(clauses, trimmed)
			if len(clauses) == maxSplitClauses {
				break
			}
		}
	}
	if len(clauses) >= 2 {
		return clauses
	}
	return []string{strings.TrimSpace(query)}
}

// MergeRoundRobin interleaves hits from sub-queries, deduplicating by chunk ID
// and deferring duplicate section_paths to the tail so diverse sections fill top slots.
func MergeRoundRobin(lists [][]VectorHit) []VectorHit {
	maxLen := 0
	for _, l := range lists {
		if len(l) > maxLen {
			maxLen = len(l)
		}
	}
	out := make([]VectorHit, 0)
	tail := make([]VectorHit, 0)
	seenID := make(map[int64]bool)
	seenSec := make(map[string]bool)
	for i := 0; i < maxLen; i++ {
		for _, lst := range lists {
			if i >= len(lst) {
				continue
			}
			h := lst[i]
			if h.ID != 0 {
				if seenID[h.ID] {
					continue
				}
				seenID[h.ID] = true
			}
			if h.SectionPath != "" && seenSec[h.SectionPath] {
				tail = append(tail, h)
			} else {
				if h.SectionPath != "" {
					seenSec[h.SectionPath] = true
				}
				out = append(out, h)
			}
		}
	}
	return append(out, tail...)
}

// ArrangeHeadTail places the highest-ranked item first and second-highest last
// to mitigate lost-in-the-middle attention decay.
func ArrangeHeadTail[T any](items []T) []T {
	if len(items) <= 2 {
		out := make([]T, len(items))
		copy(out, items)
		return out
	}
	out := make([]T, 0, len(items))
	out = append(out, items[0])
	out = append(out, items[2:]...)
	out = append(out, items[1])
	return out
}

type subSearchCtxKey struct{}

func (r Retriever) Search(ctx context.Context, req SearchRequest) ([]VectorHit, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, fmt.Errorf("knowledge query must not be empty")
	}
	strategy := req.Strategy
	if strategy == "" {
		strategy = StrategyHybridRerank
	}
	topK := req.TopK
	if topK <= 0 {
		topK = r.RerankTopK
	}
	if topK <= 0 {
		topK = 10
	}
	recallTopK := r.RecallTopK
	if recallTopK <= 0 {
		recallTopK = 50
	}
	if recallTopK < topK {
		recallTopK = topK
	}
	bm25Text := strings.TrimSpace(req.BM25Text)
	if bm25Text == "" {
		bm25Text = query
	}

	// 顶层检索调用发 Eino Retriever 回调 span(让 Langfuse 展示独立召回+精排节点与 Top-K 片段);
	// 内部子句拆分递归不再重复发外层 span。
	isSubCall, _ := ctx.Value(subSearchCtxKey{}).(bool)
	cbCtx := ctx
	if !isSubCall {
		cbCtx = callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
			Name:      "milvus_" + strategy,
			Type:      "MilvusRetriever",
			Component: components.ComponentOfRetriever,
		})
		cbCtx = callbacks.OnStart(cbCtx, map[string]any{
			"query":     query,
			"bm25_text": bm25Text,
			"strategy":  strategy,
			"top_k":     topK,
			"category":  strings.TrimSpace(req.Category),
		})
	}
	hits, err := r.searchCore(context.WithValue(cbCtx, subSearchCtxKey{}, true), req, query, bm25Text, strategy, topK, recallTopK)
	if !isSubCall {
		if err != nil {
			callbacks.OnError(cbCtx, err)
		} else {
			callbacks.OnEnd(cbCtx, map[string]any{
				"hit_count": len(hits),
				"hits":      SnapshotFromHits(hits, topK),
			})
		}
	}
	return hits, err
}

func (r Retriever) searchCore(ctx context.Context, req SearchRequest, query, bm25Text, strategy string, topK, recallTopK int) ([]VectorHit, error) {
	if r.Index == nil {
		return nil, fmt.Errorf("knowledge index is not configured")
	}
	if r.SubquerySplit && !req.DisableSub {
		clauses := SplitClauses(query)
		if len(clauses) >= 2 {
			extraTerms := strings.TrimSpace(strings.TrimPrefix(bm25Text, query))
			per := make([][]VectorHit, 0, len(clauses))
			for _, c := range clauses {
				subBM25 := c
				if extraTerms != "" {
					subBM25 = c + " " + extraTerms
				}
				subHits, err := r.Search(ctx, SearchRequest{
					Query:      c,
					BM25Text:   subBM25,
					Strategy:   strategy,
					TopK:       topK,
					Category:   req.Category,
					DisableSub: true,
				})
				if err != nil {
					return nil, err
				}
				per = append(per, subHits)
			}
			merged := MergeRoundRobin(per)
			if len(merged) > topK {
				merged = merged[:topK]
			}
			return merged, nil
		}
	}

	switch strategy {
	case StrategyBM25:
		return r.Index.BM25Search(ctx, bm25Text, topK, req.Category)
	case StrategyVector:
		vec, err := r.embedOne(ctx, query)
		if err != nil {
			return nil, err
		}
		return r.Index.DenseSearch(ctx, vec, topK, req.Category)
	case StrategyHybrid, StrategyHybridRerank:
		vec, err := r.embedOne(ctx, query)
		if err != nil {
			return nil, err
		}
		hits, err := r.Index.HybridSearch(ctx, vec, bm25Text, recallTopK, recallTopK, req.Category)
		if err != nil {
			return nil, err
		}
		if strategy == StrategyHybrid {
			if len(hits) > topK {
				hits = hits[:topK]
			}
			return hits, nil
		}
		if len(hits) == 0 {
			return nil, nil
		}
		if r.Reranker == nil {
			return nil, fmt.Errorf("reranker is required for %s strategy", StrategyHybridRerank)
		}
		docs := make([]string, len(hits))
		for i, h := range hits {
			docs[i] = strings.TrimSpace(h.Question + " " + h.Answer)
		}
		ranked, err := r.Reranker.Rerank(ctx, query, docs, topK)
		if err != nil {
			return nil, fmt.Errorf("rerank knowledge hits: %w", err)
		}
		out := make([]VectorHit, 0, len(ranked))
		for _, item := range ranked {
			h := hits[item.Index]
			h.RerankScore = item.Score
			out = append(out, h)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown retrieval strategy: %q", strategy)
	}
}

func (r Retriever) embedOne(ctx context.Context, text string) ([]float32, error) {
	if r.Embedder == nil {
		return nil, fmt.Errorf("embedder is not configured")
	}
	vecs, err := r.Embedder.Embed(ctx, []string{text})
	if err != nil {
		return nil, fmt.Errorf("embed knowledge query: %w", err)
	}
	if len(vecs) != 1 || len(vecs[0]) != EmbeddingDimension {
		return nil, fmt.Errorf("invalid knowledge query embedding")
	}
	return vecs[0], nil
}
