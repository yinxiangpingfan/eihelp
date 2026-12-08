//go:build mysql

package store

import (
	"os"
	"testing"
)

func TestKnowledgeDDLMySQL(t *testing.T) {
	dsn := os.Getenv("MYSQL_KB_TEST_DSN")
	if dsn == "" {
		t.Skip("set MYSQL_KB_TEST_DSN to an isolated database initialized with sql/ch03-ddl.sql")
	}
	db, err := OpenMySQL(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	sqldb, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqldb.Close()
	tx := db.WithContext(t.Context()).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()

	chunk := KnowledgeChunk{SourceKey: "ddl-test:document:1", Category: "policy", Questions: "Shipping", Answer: "Terms"}
	if err := tx.Create(&chunk).Error; err != nil {
		t.Fatal(err)
	}
	var loaded KnowledgeChunk
	if err := tx.First(&loaded, chunk.ID).Error; err != nil || loaded.VectorizeStatus != VectorPending || loaded.VectorID != nil {
		t.Fatalf("new knowledge chunk must be pending with no vector: %+v, %v", loaded, err)
	}
	other := KnowledgeChunk{SourceKey: chunk.SourceKey, Category: chunk.Category, Questions: chunk.Questions, Answer: chunk.Answer}
	if err := tx.Create(&other).Error; err == nil {
		t.Fatal("duplicate source key was accepted")
	}
	staged := QAExtraction{BatchNo: "ddl-test", Question: "Shipping?", Answer: "Terms"}
	if err := tx.Create(&staged).Error; err != nil {
		t.Fatal(err)
	}
	var stagedLoaded QAExtraction
	if err := tx.First(&stagedLoaded, staged.ID).Error; err != nil || stagedLoaded.Status != QAExtracted {
		t.Fatalf("new staged row must be extracted: %+v, %v", stagedLoaded, err)
	}
	if err := tx.Model(&staged).Updates(map[string]any{"knowledge_chunk_id": chunk.ID, "status": QAApproved}).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Model(&staged).Update("knowledge_chunk_id", chunk.ID+1000).Error; err == nil {
		t.Fatal("staging accepted a non-existent knowledge chunk")
	}
}
