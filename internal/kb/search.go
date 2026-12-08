package kb

import (
	"context"
	"fmt"
	"math"
)

type SearchIndex interface {
	Search(context.Context, []float32, int) ([]VectorHit, error)
}

type Searcher struct {
	Embedder TextEmbedder
	Index    SearchIndex
	MinScore float32
}

func (s Searcher) Search(ctx context.Context, question string, limit int) ([]VectorHit, error) {
	if limit < 1 {
		return nil, fmt.Errorf("knowledge search limit must be positive")
	}
	vectors, err := s.Embedder.Embed(ctx, []string{question})
	if err != nil {
		return nil, fmt.Errorf("embed knowledge query: %w", err)
	}
	if len(vectors) != 1 || len(vectors[0]) != EmbeddingDimension {
		return nil, fmt.Errorf("invalid knowledge query embedding")
	}
	hits, err := s.Index.Search(ctx, vectors[0], limit)
	if err != nil {
		return nil, fmt.Errorf("search knowledge: %w", err)
	}
	out := make([]VectorHit, 0, min(limit, len(hits)))
	for _, h := range hits {
		if h.Score >= s.MinScore && !math.IsInf(float64(h.Score), 0) {
			out = append(out, h)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}
