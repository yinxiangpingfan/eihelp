package kb

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/milvus-io/milvus/pkg/v2/util/merr"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"gorm.io/gorm"
)

type publishTestIndex struct {
	rows      map[int64]VectorRow
	upserts   int
	flushes   int
	upsertErr error
	flushErr  error
}

func (f *publishTestIndex) Upsert(_ context.Context, rows []VectorRow) error {
	f.upserts++
	for _, row := range rows {
		f.rows[row.ID] = row
	}
	return f.upsertErr
}

func (f *publishTestIndex) Flush(context.Context) error {
	f.flushes++
	return f.flushErr
}

type publishTestEmbedder func(context.Context, []string) ([][]float32, error)

func (f publishTestEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	return f(ctx, inputs)
}

func publishTestVectors(_ context.Context, inputs []string) ([][]float32, error) {
	vecs := make([][]float32, len(inputs))
	for i := range vecs {
		vecs[i] = make([]float32, EmbeddingDimension)
		vecs[i][0] = 1
	}
	return vecs, nil
}

func newPublishTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := storetest.NewDB(t)
	if err := db.AutoMigrate(&store.KnowledgeChunk{}, &store.QAExtraction{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestPublisherRetriesBeforeFinalize(t *testing.T) {
	stop := errors.New("simulated interruption")
	for _, failure := range []string{"upsert", "after-upsert", "flush", "finalize"} {
		t.Run(failure, func(t *testing.T) {
			db, ctx := newPublishTestDB(t), t.Context()
			path, typ := "must not embed section metadata", "faq"
			chunk := store.KnowledgeChunk{SourceKey: "qa:1", Category: "Shipping", Questions: "Delivery?\nWhen?", Answer: "Tomorrow", SectionPath: &path, ContentType: &typ, IsKeyClause: true}
			if err := db.Create(&chunk).Error; err != nil {
				t.Fatal(err)
			}
			qa := store.QAExtraction{BatchNo: "b", Question: chunk.Questions, Answer: chunk.Answer, Status: store.QAKept, KnowledgeChunkID: &chunk.ID}
			if err := db.Create(&qa).Error; err != nil {
				t.Fatal(err)
			}
			idx := &publishTestIndex{rows: make(map[int64]VectorRow)}
			p := Publisher{Repo: store.NewRepo(db), Embedder: publishTestEmbedder(func(ctx context.Context, inputs []string) ([][]float32, error) {
				if !slices.Equal(inputs, []string{chunk.Category + "\n" + chunk.Questions + "\n" + chunk.Answer}) {
					t.Fatalf("unexpected embedding input: %q", inputs)
				}
				return publishTestVectors(ctx, inputs)
			}), Index: idx}
			wantErr, wantFlushes := stop, 0
			switch failure {
			case "upsert":
				idx.upsertErr = stop
			case "after-upsert":
				p.AfterUpsert = func() error { return stop }
			case "flush":
				idx.flushErr, wantFlushes = stop, 1
			case "finalize":
				if err := db.Exec(`CREATE TRIGGER fail_approval BEFORE UPDATE ON qa_extraction_staging BEGIN SELECT RAISE(ABORT, 'approval blocked'); END`).Error; err != nil {
					t.Fatal(err)
				}
				wantErr, wantFlushes = store.ErrDB, 1
			}
			if n, err := p.Resume(ctx, nil); n != 0 || !errors.Is(err, wantErr) {
				t.Fatalf("interrupted publish = %d, %v", n, err)
			}
			if idx.upserts != 1 || idx.flushes != wantFlushes {
				t.Fatalf("interrupted calls upsert=%d flush=%d", idx.upserts, idx.flushes)
			}
			assertPublishState(t, db, chunk.ID, qa.ID, store.VectorPending, store.QAKept)
			if failure == "finalize" {
				if err := db.Exec(`DROP TRIGGER fail_approval`).Error; err != nil {
					t.Fatal(err)
				}
			}
			p.AfterUpsert, idx.upsertErr, idx.flushErr = nil, nil, nil
			if n, err := p.Resume(ctx, []int64{chunk.ID, chunk.ID}); err != nil || n != 1 {
				t.Fatalf("retry publish = %d, %v", n, err)
			}
			row := idx.rows[chunk.ID]
			if len(idx.rows) != 1 || idx.upserts != 2 || idx.flushes != wantFlushes+1 || row.Question != chunk.Questions || row.Answer != chunk.Answer || row.Category != chunk.Category {
				t.Fatal("retry did not write the same ID and replica content")
			}
			assertPublishState(t, db, chunk.ID, qa.ID, store.VectorDone, store.QAApproved)
			if n, err := p.Resume(ctx, nil); err != nil || n != 0 || idx.upserts != 2 {
				t.Fatalf("already published = %d, %v, upserts = %d", n, err, idx.upserts)
			}
		})
	}
}

func TestPublisherFiltersPending(t *testing.T) {
	db := newPublishTestDB(t)
	chunk := func(key string) int64 {
		t.Helper()
		row := store.KnowledgeChunk{SourceKey: key, Category: "Category", Questions: "Question", Answer: "Answer"}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	first, second, rejected := chunk("doc:1"), chunk("doc:2"), chunk("qa:1")
	staged := []store.QAExtraction{
		{BatchNo: "b", Question: "Rejected", Answer: "Answer", Status: store.QARejected, KnowledgeChunkID: &rejected},
		{BatchNo: "b", Question: "Unlinked", Answer: "Answer", Status: store.QAKept},
	}
	if err := db.Create(&staged).Error; err != nil {
		t.Fatal(err)
	}
	idx := &publishTestIndex{rows: make(map[int64]VectorRow)}
	p := Publisher{Repo: store.NewRepo(db), Embedder: publishTestEmbedder(publishTestVectors), Index: idx}
	if n, err := p.Resume(t.Context(), []int64{}); err != nil || n != 0 || idx.upserts != 0 {
		t.Fatalf("explicitly empty scope = %d, %v", n, err)
	}
	if n, err := p.Resume(t.Context(), []int64{second, rejected}); err != nil || n != 1 || idx.rows[second].ID != second || len(idx.rows) != 1 {
		t.Fatalf("selected scope = %d, %v", n, err)
	}
	if n, err := p.Resume(t.Context(), nil); err != nil || n != 1 || idx.rows[first].ID != first || len(idx.rows) != 2 {
		t.Fatalf("all eligible pending = %d, %v", n, err)
	}
	assertPublishState(t, db, rejected, staged[0].ID, store.VectorPending, store.QARejected)
}

type rateLimitedFlushIndex struct {
	publishTestIndex
	attempts int
}

func (f *rateLimitedFlushIndex) Flush(context.Context) error {
	f.attempts++
	if f.attempts < 3 {
		return merr.WrapErrServiceRateLimit(0.1)
	}
	return nil
}

func TestFlushRetriesRateLimitWithoutRepeatingUpsert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idx := &rateLimitedFlushIndex{}
		if err := flushKnowledge(t.Context(), idx); err != nil || idx.attempts != 3 || idx.upserts != 0 {
			t.Fatalf("flush attempts = %d, upserts = %d, err = %v", idx.attempts, idx.upserts, err)
		}
	})
}

func assertPublishState(t *testing.T, db *gorm.DB, id, stageID int64, vectorStatus, stageStatus string) {
	t.Helper()
	var row store.KnowledgeChunk
	if err := db.First(&row, id).Error; err != nil {
		t.Fatal(err)
	}
	if row.VectorizeStatus != vectorStatus || (vectorStatus == store.VectorPending && row.VectorID != nil) ||
		(vectorStatus == store.VectorDone && (row.VectorID == nil || *row.VectorID != strconv.FormatInt(id, 10))) {
		t.Fatalf("chunk %d has state %s and vector ID %v", id, row.VectorizeStatus, row.VectorID)
	}
	var qa store.QAExtraction
	if err := db.First(&qa, stageID).Error; err != nil || qa.Status != stageStatus {
		t.Fatalf("staging row %d has state %s, %v", stageID, qa.Status, err)
	}
}
