package kb

import (
	"context"
	"errors"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

type reviewEmbedder struct{}

func (reviewEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = make([]float32, EmbeddingDimension)
	}
	return vectors, nil
}

type reviewIndex struct {
	rows             map[int64]VectorRow
	upserts, flushes int
}

func (x *reviewIndex) Upsert(_ context.Context, rows []VectorRow) error {
	x.upserts++
	for _, row := range rows {
		x.rows[row.ID] = row
	}
	return nil
}
func (x *reviewIndex) Flush(context.Context) error { x.flushes++; return nil }

func TestReviewApprovalResumesSameChunk(t *testing.T) {
	ctx := t.Context()
	db := storetest.NewDB(t)
	if err := db.AutoMigrate(&store.KnowledgeChunk{}, &store.QAExtraction{}); err != nil {
		t.Fatal(err)
	}
	repo := store.NewRepo(db)
	rows := []store.QAExtraction{
		{BatchNo: "test", Question: "How do I get receipts?", Answer: "Download them from the order page.", Status: store.QAKept},
		{BatchNo: "test", Question: "Do we publish this other item?", Answer: "No.", Status: store.QAKept},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.KnowledgeChunk{SourceKey: "unrelated", Category: "doc", Questions: "Unrelated", Answer: "Document"}).Error; err != nil {
		t.Fatal(err)
	}
	failure := errors.New("injected crash after upsert")
	index := &reviewIndex{rows: make(map[int64]VectorRow)}
	publisher := &Publisher{Repo: repo, Embedder: reviewEmbedder{}, Index: index, AfterUpsert: func() error { return failure }}
	service := ReviewService{Repo: repo, Publisher: publisher}
	if n, err := service.Reject(ctx, []int64{rows[1].ID}); err != nil || n != 1 {
		t.Fatalf("reject: %d, %v", n, err)
	}
	if n, err := service.Approve(ctx, nil); err != nil || n != 0 || index.upserts != 0 {
		t.Fatalf("empty approval published: %d, %v, %d", n, err, index.upserts)
	}
	if n, err := service.Approve(ctx, []int64{rows[0].ID}); !errors.Is(err, failure) || n != 0 {
		t.Fatalf("injected failure: %d, %v", n, err)
	}
	pending, err := service.List(ctx, store.QAPending, 0, 101)
	if err != nil || len(pending) != 1 || pending[0].KnowledgeChunkID == nil {
		t.Fatalf("pending list: %+v, %v", pending, err)
	}
	id := *pending[0].KnowledgeChunkID
	if n, err := service.Reject(ctx, []int64{rows[0].ID}); !errors.Is(err, store.ErrQAReviewConflict) || n != 0 {
		t.Fatalf("reject pending: %d, %v", n, err)
	}
	publisher.AfterUpsert = nil
	if n, err := service.Approve(ctx, []int64{rows[0].ID}); err != nil || n != 1 {
		t.Fatalf("resume: %d, %v", n, err)
	}
	if n, err := service.Approve(ctx, []int64{rows[0].ID}); err != nil || n != 0 {
		t.Fatalf("approve again: %d, %v", n, err)
	}
	approved, err := service.List(ctx, store.QAApproved, 0, 10)
	if err != nil || len(approved) != 1 || approved[0].KnowledgeChunkID == nil || *approved[0].KnowledgeChunkID != id || len(index.rows) != 1 || index.rows[id].Question != rows[0].Question || index.upserts != 2 || index.flushes != 1 {
		t.Fatalf("approved=%+v index=%+v err=%v", approved, index, err)
	}
}
