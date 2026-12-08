package kb

import (
	"context"
	"errors"
	"math"
	"testing"
)

type queryEmbed func(context.Context, []string) ([][]float32, error)

func (f queryEmbed) Embed(c context.Context, s []string) ([][]float32, error) { return f(c, s) }

type queryIndex func(context.Context, []float32, int) ([]VectorHit, error)

func (f queryIndex) Search(c context.Context, v []float32, k int) ([]VectorHit, error) {
	return f(c, v, k)
}

func TestSearcherUsesOriginalQuestionAndFiltersByScore(t *testing.T) {
	vector := make([]float32, EmbeddingDimension)
	vector[0] = 1
	s := Searcher{MinScore: 0.5, Embedder: queryEmbed(func(_ context.Context, q []string) ([][]float32, error) {
		if len(q) != 1 || q[0] != "邮费是多少" {
			t.Fatalf("unexpected input: %q", q)
		}
		return [][]float32{vector}, nil
	}), Index: queryIndex(func(_ context.Context, v []float32, k int) ([]VectorHit, error) {
		if k != 3 || len(v) != EmbeddingDimension || v[0] != 1 {
			t.Fatal("unexpected search request")
		}
		return []VectorHit{{ID: 1, Score: .8, Answer: "6 元"}, {ID: 2, Score: .5}, {ID: 3, Score: .2}, {ID: 4, Score: float32(math.NaN())}}, nil
	})}
	hits, err := s.Search(t.Context(), "邮费是多少", 3)
	if err != nil || len(hits) != 2 || hits[0].Answer != "6 元" || hits[1].ID != 2 {
		t.Fatalf("hits: %+v; error: %v", hits, err)
	}
}

func TestSearcherPropagatesUpstreamFailure(t *testing.T) {
	down := errors.New("offline")
	s := Searcher{Embedder: queryEmbed(func(context.Context, []string) ([][]float32, error) { return nil, down })}
	if _, err := s.Search(t.Context(), "邮费是多少", 3); !errors.Is(err, down) {
		t.Fatalf("expected upstream failure, got %v", err)
	}
}
