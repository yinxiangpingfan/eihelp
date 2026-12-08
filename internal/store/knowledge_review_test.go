package store_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"gorm.io/gorm"
)

func reviewDB(t *testing.T) (*store.Repo, *gorm.DB) {
	t.Helper()
	db := storetest.NewDB(t)
	if err := db.AutoMigrate(&store.KnowledgeChunk{}, &store.QAExtraction{}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return store.NewRepo(db), db
}

func TestApprovedHistorySnapshot(t *testing.T) {
	repo, db := reviewDB(t)
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	until := from.Add(time.Hour)
	tool := `[{"arguments":"private"}]`
	for _, id := range []int64{1, 2, 3} {
		if err := db.Create(&store.Conversation{ID: id, UserID: "private-user"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	rows := []store.Message{
		{ConversationID: 1, Role: store.RoleUser, Content: "before", CreatedAt: from.Add(-time.Second)},
		{ConversationID: 1, Role: store.RoleUser, Content: "question", CreatedAt: from},
		{ConversationID: 1, Role: store.RoleAssistant, Content: "tool prefix", ToolCalls: &tool, CreatedAt: from},
		{ConversationID: 1, Role: store.RoleTool, Content: "raw tool response", CreatedAt: from},
		{ConversationID: 1, Role: store.RoleAssistant, Content: "answer", CreatedAt: from},
		{ConversationID: 1, Role: store.RoleAssistant, Content: "at end", CreatedAt: until},
		{ConversationID: 2, Role: store.RoleUser, Content: "unapproved", CreatedAt: from},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if got, err := repo.ReadApprovedHistory(ctx, nil, from, until); err != nil || len(got) != 0 {
		t.Fatalf("empty allowlist: %+v, %v", got, err)
	}
	got, err := repo.ReadApprovedHistory(ctx, []int64{3, 1, 1}, from, until)
	if err != nil || len(got) != 1 || got[0].ConversationID != 1 || got[0].UserID != "private-user" {
		t.Fatalf("snapshot: %+v, %v", got, err)
	}
	msgs := got[0].Messages
	if len(msgs) != 2 || msgs[0].Content != "question" || msgs[1].Content != "answer" {
		t.Fatalf("replayable in-window messages: %+v", msgs)
	}
}

func TestMinedQAGlobalDedup(t *testing.T) {
	repo, db := reviewDB(t)
	if err := db.Create(&store.KnowledgeChunk{SourceKey: "doc:1", Category: "doc", Questions: "Other\n运费怎么收？", Answer: "Existing answer"}).Error; err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if kept, err := repo.StageMinedQA(ctx, "prior", []store.QAExtraction{{Question: "退货期限？", Answer: "先到的答案"}}); err != nil || kept != 1 {
		t.Fatalf("initial %d, %v", kept, err)
	}
	batch := []store.QAExtraction{
		{Question: "运费 怎么收!", Answer: "Conflicts with a document alias"},
		{Question: "退货 期限", Answer: "Conflicts with earlier staging"},
		{Question: "Ｗｈｅｎ　ｉｓ　ｐｉｃｋｕｐ？", Answer: "First answer"},
		{Question: "When is pickup?", Answer: "Conflicts across model batches"},
	}
	if kept, err := repo.StageMinedQA(ctx, "all-batches", batch); err != nil || kept != 1 {
		t.Fatalf("stage %d, %v", kept, err)
	}
	if kept, err := repo.StageMinedQA(ctx, "all-batches", batch); err != nil || kept != 0 {
		t.Fatalf("exact retry %d, %v", kept, err)
	}
	var got []store.QAExtraction
	if err := db.Where("batch_no = ?", "all-batches").Order("id").Find(&got).Error; err != nil || len(got) != 4 || got[0].Status != store.QADiscarded || got[1].Status != store.QADiscarded || got[2].Status != store.QAKept || got[3].Status != store.QADiscarded {
		t.Fatalf("global dedup: %+v, %v", got, err)
	}
}

func TestMinedQARollsBackIfDedupFails(t *testing.T) {
	repo, db := reviewDB(t)
	if err := db.Migrator().DropTable(&store.KnowledgeChunk{}); err != nil {
		t.Fatal(err)
	}
	_, err := repo.StageMinedQA(t.Context(), "rollback", []store.QAExtraction{{Question: "A reusable question?", Answer: "A reusable answer."}})
	if !errors.Is(err, store.ErrDB) {
		t.Fatalf("expected dedup to fail: %v", err)
	}
	var count int64
	if err := db.Model(&store.QAExtraction{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("partial run committed %d staging rows: %v", count, err)
	}
}

func TestQAReviewConcurrencyAndRollback(t *testing.T) {
	repo, db := reviewDB(t)
	ctx := t.Context()
	rows := []store.QAExtraction{{BatchNo: "test", Status: store.QAKept, Question: "Approve?", Answer: "Yes"}, {BatchNo: "test", Status: store.QAKept, Question: "Reject?", Answer: "No"}}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := repo.StartQAApproval(ctx, []int64{rows[0].ID, 9999}); !errors.Is(err, store.ErrQAReviewConflict) {
		t.Fatalf("mixed invalid batch: %v", err)
	}
	if n, err := repo.ListQAExtractions(ctx, "pending", 0, 10); err != nil || len(n) != 0 {
		t.Fatalf("mixed batch must not commit: %+v, %v", n, err)
	}
	var chunkIDs [2][]int64
	var errs [2]error
	var wg sync.WaitGroup
	for i := range chunkIDs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			chunkIDs[i], errs[i] = repo.StartQAApproval(ctx, []int64{rows[0].ID, rows[0].ID})
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || len(chunkIDs[0]) != 1 || len(chunkIDs[1]) != 1 || chunkIDs[0][0] != chunkIDs[1][0] {
		t.Fatalf("concurrent approval produced different IDs: %v, %v", chunkIDs, errs)
	}
	if n, err := repo.RejectQA(ctx, []int64{rows[0].ID, rows[1].ID}); n != 0 || !errors.Is(err, store.ErrQAReviewConflict) {
		t.Fatalf("reject pending: %d, %v", n, err)
	}
	if n, err := repo.RejectQA(ctx, []int64{rows[1].ID}); n != 1 || err != nil {
		t.Fatalf("reject untouched row: %d, %v", n, err)
	}
	if n, err := repo.RejectQA(ctx, []int64{rows[1].ID}); n != 0 || err != nil {
		t.Fatalf("repeated reject: %d, %v", n, err)
	}
	if n, err := repo.ListQAExtractions(ctx, "pending", 0, 10); err != nil || len(n) != 1 || n[0].ID != rows[0].ID || n[0].Status != store.QAKept {
		t.Fatalf("pending derived state: %+v, %v", n, err)
	}
	if n, err := repo.ListQAExtractions(ctx, store.QAKept, 0, 10); err != nil || len(n) != 0 {
		t.Fatalf("kept status excludes pending: %+v, %v", n, err)
	}
}
