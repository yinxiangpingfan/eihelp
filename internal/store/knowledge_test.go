package store_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestAddDocumentsImmutable(t *testing.T) {
	db := storetest.NewDB(t)
	if err := db.AutoMigrate(&store.KnowledgeChunk{}, &store.QAExtraction{}); err != nil {
		t.Fatal(err)
	}
	ctx, repo := t.Context(), store.NewRepo(db)
	a := store.KnowledgeChunk{SourceKey: "doc:a:0", Category: "Policy", Questions: "A", Answer: "Answer A"}
	b := store.KnowledgeChunk{SourceKey: "doc:a:1", Category: "Policy", Questions: "B", Answer: "Answer B"}
	x := store.KnowledgeChunk{SourceKey: "doc:b:0", Category: "Policy", Questions: "X", Answer: "Answer X"}
	docs := [][]store.KnowledgeChunk{{a, b}, {x}}
	if n, err := repo.AddDocuments(ctx, docs); err != nil || n != 3 {
		t.Fatalf("initial add = %d, %v", n, err)
	}
	rows, err := repo.PendingKnowledge(ctx, nil, 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("pending count = %d, %v", len(rows), err)
	}
	byKey := make(map[string]store.KnowledgeChunk)
	for _, row := range rows {
		byKey[row.SourceKey] = row
		if row.VectorID != nil || row.VectorizeStatus != store.VectorPending {
			t.Fatal("new chunk was not pending")
		}
	}
	r0, r1, r2 := byKey[a.SourceKey], byKey[b.SourceKey], byKey[x.SourceKey]
	if r0.PrevChunkID != nil || r0.NextChunkID == nil || *r0.NextChunkID != r1.ID ||
		r1.NextChunkID != nil || r1.PrevChunkID == nil || *r1.PrevChunkID != r0.ID ||
		r2.PrevChunkID != nil || r2.NextChunkID != nil {
		t.Fatal("document links did not follow reading order and document boundaries")
	}
	if done, err := repo.FinalizeKnowledge(ctx, r0.ID); err != nil || !done {
		t.Fatalf("finalize = %v, %v", done, err)
	}
	if n, err := repo.AddDocuments(ctx, docs); err != nil || n != 0 {
		t.Fatalf("retry add = %d, %v", n, err)
	}
	changed := b
	changed.Answer = "Replacement text"
	y := store.KnowledgeChunk{SourceKey: "doc:0:0", Category: "Policy", Questions: "Y", Answer: "Answer Y"}
	z := store.KnowledgeChunk{SourceKey: "doc:a:2", Category: "Policy", Questions: "Z", Answer: "Answer Z"}
	for _, test := range []struct {
		name string
		doc  []store.KnowledgeChunk
	}{
		{"content", []store.KnowledgeChunk{a, changed}},
		{"truncated", []store.KnowledgeChunk{a}},
		{"reordered", []store.KnowledgeChunk{b, a}},
		{"extended", []store.KnowledgeChunk{a, b, z}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if n, err := repo.AddDocuments(ctx, [][]store.KnowledgeChunk{{y}, test.doc}); n != 0 || !errors.Is(err, store.ErrDocumentChanged) {
				t.Fatalf("changed add = %d, %v", n, err)
			}
		})
	}
	var all []store.KnowledgeChunk
	if err := db.Order("id").Find(&all).Error; err != nil || len(all) != 3 {
		t.Fatalf("persisted count = %d, %v", len(all), err)
	}
	var first, second store.KnowledgeChunk
	if err := db.First(&first, r0.ID).Error; err != nil || first.VectorizeStatus != store.VectorDone {
		t.Fatalf("same import modified the published row: %v", err)
	}
	if err := db.First(&second, r1.ID).Error; err != nil || second.Answer != b.Answer {
		t.Fatalf("changed import replaced the original row: %v", err)
	}
	if err := db.Exec(`CREATE TRIGGER refuse_text BEFORE INSERT ON knowledge_chunks BEGIN SELECT RAISE(ABORT, 'private-knowledge'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if n, err := repo.AddDocuments(ctx, [][]store.KnowledgeChunk{{y}}); n != 0 || !errors.Is(err, store.ErrDB) || strings.Contains(err.Error(), "private-knowledge") {
		t.Fatalf("database error not sanitized: %d, %v", n, err)
	}
}
