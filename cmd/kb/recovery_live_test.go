package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/milvus-io/milvus/client/v2/milvusclient"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/kbadmin"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"gorm.io/gorm"
)

// Requires a disposable eihelp_kb_import_* database initialized with sql/ch03-ddl.sql.
func TestKBImportRecoveryLive(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_KB_IMPORT") != "1" {
		t.Skip("set EIHELP_LIVE_KB_IMPORT=1 and MYSQL_KB_IMPORT_TEST_DSN to run isolated recovery acceptance")
	}
	dsn := os.Getenv("MYSQL_KB_IMPORT_TEST_DSN")
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil || !strings.HasPrefix(parsed.DBName, "eihelp_kb_import_") {
		t.Fatal("MYSQL_KB_IMPORT_TEST_DSN must select a disposable eihelp_kb_import_* database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	db, err := openKnowledgeDB(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	db = db.WithContext(ctx)
	for _, model := range []any{&store.KnowledgeChunk{}, &store.QAExtraction{}} {
		var count int64
		if err := db.Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("acceptance requires empty knowledge tables: count=%d, err=%v", count, err)
		}
	}

	vector := make([]float32, kb.EmbeddingDimension)
	vector[0] = 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" || json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Model != kb.EmbeddingModel || len(payload.Input) == 0 {
			http.Error(w, "unexpected embedding request", http.StatusBadRequest)
			return
		}
		type embedding struct {
			Index  int       `json:"index"`
			Vector []float32 `json:"embedding"`
		}
		data := make([]embedding, len(payload.Input))
		for i := range data {
			data[i] = embedding{i, vector}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	t.Setenv("MYSQL_DSN", dsn)
	t.Setenv("EMBED_BASE_URL", server.URL+"/v1")
	t.Setenv("EMBED_API_KEY", "local-test-key")
	cfg, err := loadKBConfig("")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join("..", "..", "data", "kb")
	docs, err := kb.LoadDocuments(dir)
	if err != nil {
		t.Fatal(err)
	}
	var wantCount int
	for _, doc := range docs {
		wantCount += len(doc)
	}
	acceptanceClient, err := milvusclient.New(ctx, &milvusclient.ClientConfig{Address: cfg.milvusAddress})
	if err != nil {
		t.Fatal("could not connect to acceptance Milvus")
	}
	defer acceptanceClient.Close(context.Background())
	stop := errors.New("acceptance interruption")
	for _, phase := range []string{"after-mysql", "after-upsert"} {
		t.Run(phase, func(t *testing.T) {
			collection := fmt.Sprintf("eihelp_import_test_%d", time.Now().UnixNano())
			hooks := importHooks{collection: collection}
			defer func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := acceptanceClient.DropCollection(cleanupCtx, milvusclient.NewDropCollectionOption(collection)); err != nil {
					t.Errorf("drop acceptance collection: %v", err)
				}
				if err := db.WithContext(cleanupCtx).Exec("DELETE FROM qa_extraction_staging").Error; err != nil {
					t.Errorf("clear disposable staging table: %v", err)
				}
				if err := db.WithContext(cleanupCtx).Exec("DELETE FROM knowledge_chunks").Error; err != nil {
					t.Errorf("clear disposable knowledge table: %v", err)
				}
			}()
			var out bytes.Buffer
			if err := runWithHooks(ctx, []string{"schema", "-env="}, &out, hooks); err != nil {
				t.Fatal(err)
			}
			milvus, err := openKnowledgeIndex(ctx, cfg, collection)
			if err != nil {
				t.Fatal(err)
			}
			defer milvus.Close(context.Background())

			failOnce := func() error { return stop }
			if phase == "after-mysql" {
				hooks.afterPersist = failOnce
			} else {
				hooks.afterUpsert = failOnce
			}
			args := []string{"import", "-env=", "-dir", dir}
			if err := runWithHooks(ctx, args, &out, hooks); !errors.Is(err, stop) {
				t.Fatalf("import did not reach injected interruption: %v", err)
			}
			before := liveKnowledgeRows(t, db, wantCount)
			for _, row := range before {
				if row.VectorizeStatus != store.VectorPending || row.VectorID != nil {
					t.Fatalf("interrupted chunk %d was finalized", row.ID)
				}
			}
			hits, err := milvus.Search(ctx, vector, wantCount+1)
			if err != nil || (phase == "after-mysql" && len(hits) != 0) || (phase == "after-upsert" && len(hits) == 0) {
				t.Fatalf("unexpected Milvus state after %s: %d hits, %v", phase, len(hits), err)
			}

			out.Reset()
			hooks.afterPersist, hooks.afterUpsert = nil, nil
			if err := runWithHooks(ctx, args, &out, hooks); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "persisted 0 new knowledge chunks") || !strings.Contains(out.String(), fmt.Sprintf("published %d pending knowledge chunks", wantCount)) {
				t.Fatalf("unexpected retry counts: %q", out.String())
			}
			after := liveKnowledgeRows(t, db, wantCount)
			byID := make(map[int64]store.KnowledgeChunk, wantCount)
			for i, row := range after {
				if row.ID != before[i].ID || row.SourceKey != before[i].SourceKey || row.VectorizeStatus != store.VectorDone || row.VectorID == nil || *row.VectorID != strconv.FormatInt(row.ID, 10) {
					t.Fatalf("unexpected recovered MySQL row %d", row.ID)
				}
				byID[row.ID] = row
			}
			hits, err = milvus.Search(ctx, vector, wantCount+1)
			if err != nil || len(hits) != wantCount {
				t.Fatalf("recovered Milvus rows = %d, %v", len(hits), err)
			}
			for _, hit := range hits {
				row, ok := byID[hit.ID]
				if !ok || hit.Question != row.Questions || hit.Answer != row.Answer || hit.Category != row.Category {
					t.Fatalf("unexpected or duplicated Milvus replica %d", hit.ID)
				}
				delete(byID, hit.ID)
			}
			out.Reset()
			if err := runWithHooks(ctx, []string{"resume", "-env="}, &out, hooks); err != nil || !strings.Contains(out.String(), "published 0 pending knowledge chunks") {
				t.Fatalf("resume after recovery = %q, %v", out.String(), err)
			}
			t.Logf("%s: recovered %d chunks with unchanged MySQL and Milvus IDs", phase, wantCount)
			if phase == "after-upsert" {
				checkLiveStagingFinalize(t, ctx, db, milvus, cfg, vector)
			}
		})
	}
}

func checkLiveStagingFinalize(t *testing.T, ctx context.Context, db *gorm.DB, index *kb.Milvus, cfg kbConfig, vector []float32) {
	t.Helper()
	rows := []store.QAExtraction{
		{BatchNo: "acceptance", Question: "Synthetic review question?", Answer: "Synthetic approved answer.", Status: store.QAKept},
		{BatchNo: "acceptance", Question: "Synthetic rejected question?", Answer: "Synthetic rejected answer.", Status: store.QAKept},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	embed, err := kb.NewEmbedder(cfg.embedURL, cfg.embedKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	repo := store.NewRepo(db)
	publisher := &kb.Publisher{Repo: repo, Embedder: embed, Index: index, AfterUpsert: func() error { return errors.New("injected publication interruption") }}
	const host = "127.0.0.1:8081"
	handler := kbadmin.New(kb.ReviewService{Repo: repo, Publisher: publisher}, host)
	request := func(method, path, body string, code int, fragment string) {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Origin", "http://"+host)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != code || !strings.Contains(w.Body.String(), fragment) {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
	}
	searchCount := func(question string) int {
		t.Helper()
		hits, err := index.Search(ctx, vector, 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, hit := range hits {
			if hit.Question == question {
				n++
			}
		}
		return n
	}
	request("GET", "/api/qa?status=kept", "", 200, rows[0].Question)
	if searchCount(rows[0].Question) != 0 || searchCount(rows[1].Question) != 0 {
		t.Fatal("unreviewed QA visible in Milvus")
	}
	approve := fmt.Sprintf(`{"ids":[%d]}`, rows[0].ID)
	reject := fmt.Sprintf(`{"ids":[%d]}`, rows[1].ID)
	request("POST", "/api/qa/reject", reject, 200, `"updated":1`)
	request("POST", "/api/qa/approve", approve, 500, `"updated":0`)
	request("GET", "/api/qa?status=pending", "", 200, rows[0].Question)
	publisher.AfterUpsert = nil
	request("POST", "/api/qa/approve", approve, 200, `"updated":1`)
	request("POST", "/api/qa/approve", approve, 200, `"updated":0`)
	request("GET", "/api/qa?status=approved", "", 200, rows[0].Question)
	request("GET", "/api/qa?status=rejected", "", 200, rows[1].Question)
	if searchCount(rows[0].Question) != 1 || searchCount(rows[1].Question) != 0 {
		t.Fatal("expected exactly one approved vector and no rejected vector")
	}
	t.Log("review API: unapproved not visible, publication failure retryable, repeat approval idempotent, rejected not published")
}

func liveKnowledgeRows(t *testing.T, db *gorm.DB, wantCount int) []store.KnowledgeChunk {
	t.Helper()
	var rows []store.KnowledgeChunk
	if err := db.Order("id").Find(&rows).Error; err != nil || len(rows) != wantCount {
		t.Fatalf("MySQL knowledge rows = %d, %v", len(rows), err)
	}
	return rows
}
