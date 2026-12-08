package kb

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/milvus-io/milvus/client/v2/milvusclient"
)

func TestMilvusLive(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_MILVUS") != "1" {
		t.Skip("live smoke; run make kb-milvus-smoke")
	}
	addr := os.Getenv("MILVUS_ADDRESS")
	if addr == "" {
		addr = "127.0.0.1:19530"
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	collection := fmt.Sprintf("eihelp_smoke_%d", time.Now().UnixNano())
	m, err := NewMilvus(ctx, addr, collection)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := m.client.DropCollection(ctx, milvusclient.NewDropCollectionOption(collection)); err != nil {
			t.Errorf("drop isolated smoke collection: %v", err)
		}
		if err := m.Close(ctx); err != nil {
			t.Errorf("close Milvus: %v", err)
		}
	})
	for range 2 {
		if err := m.EnsureCollection(ctx); err != nil {
			t.Fatal(err)
		}
	}
	first := make([]float32, EmbeddingDimension)
	second := make([]float32, EmbeddingDimension)
	first[0], second[1] = 1, 1
	rows := []VectorRow{
		{ID: 41, Vector: first, Question: "运费与包邮", Answer: "未满 99 元收 6 元", Category: "配送"},
		{ID: 85, Vector: second, Question: "维修寄修流程", Answer: "联系指定维修点", Category: "售后"},
	}
	if err := m.Upsert(ctx, rows); err != nil {
		t.Fatal(err)
	}
	rows[0].Answer = "单笔实付未满 99 元收 6 元基础运费"
	if err := m.Upsert(ctx, rows[:1]); err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	hits, err := m.Search(ctx, first, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != 41 || hits[0].Question != rows[0].Question || hits[0].Answer != rows[0].Answer || hits[0].Category != rows[0].Category || hits[0].Score < 0.99 || hits[1].ID != 85 {
		t.Fatalf("expected updated record once, ranked first: %+v", hits)
	}
	t.Log("live Milvus: collection init twice, repeated primary-key upsert, flush and COSINE search passed")
}
