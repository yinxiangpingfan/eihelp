//go:build mysql

package store_test

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

func TestMiningReviewMySQL(t *testing.T) {
	dsn := os.Getenv("MYSQL_KB_TEST_DSN")
	if dsn == "" {
		t.Skip("set MYSQL_KB_TEST_DSN to an isolated database initialized with ch02 and ch03 DDL")
	}
	ctx := t.Context()
	db, err := store.OpenMySQL(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repo := store.NewRepo(db)
	c, err := repo.CreateConversation(ctx, "synthetic-mining")
	if err != nil {
		t.Fatal(err)
	}
	runA := fmt.Sprintf("mining-mysql-%d-a", c.ID)
	runB := fmt.Sprintf("mining-mysql-%d-b", c.ID)
	defer func() {
		var rows []store.QAExtraction
		if err := db.Where("batch_no IN ?", []string{runA, runB}).Find(&rows).Error; err != nil {
			t.Error(err)
		}
		if err := db.Where("batch_no IN ?", []string{runA, runB}).Delete(&store.QAExtraction{}).Error; err != nil {
			t.Error(err)
		}
		for _, row := range rows {
			if row.KnowledgeChunkID != nil {
				if err := db.Delete(&store.KnowledgeChunk{}, *row.KnowledgeChunkID).Error; err != nil {
					t.Error(err)
				}
			}
		}
		if err := db.Where("conversation_id = ?", c.ID).Delete(&store.Message{}).Error; err != nil {
			t.Error(err)
		}
		if err := db.Delete(c).Error; err != nil {
			t.Error(err)
		}
	}()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	question := fmt.Sprintf("How can I print test receipt %d?", c.ID)
	answer := "Select Print Receipt on the order details page."
	tool := `[{"arguments":"private-json"}]`
	if err := repo.AppendMessages(ctx, []*store.Message{
		{ConversationID: c.ID, Role: store.RoleUser, Content: question, CreatedAt: from},
		{ConversationID: c.ID, Role: store.RoleAssistant, Content: "hidden", ToolCalls: &tool, CreatedAt: from},
		{ConversationID: c.ID, Role: store.RoleTool, Content: "hidden", ToolCallID: "tool", CreatedAt: from},
		{ConversationID: c.ID, Role: store.RoleAssistant, Content: answer, CreatedAt: from},
	}); err != nil {
		t.Fatal(err)
	}
	h, err := repo.ReadApprovedHistory(ctx, []int64{c.ID}, from, from.Add(time.Hour))
	if err != nil || len(h) != 1 || len(h[0].Messages) != 2 || h[0].Messages[1].Content != answer {
		t.Fatalf("isolated snapshot: %+v %v", h, err)
	}
	var counts [2]int
	var stageErrors [2]error
	var wg sync.WaitGroup
	source := fmt.Sprintf("conversation:%d", c.ID)
	for i, key := range []string{runA, runB} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			counts[i], stageErrors[i] = repo.StageMinedQA(ctx, key, []store.QAExtraction{{SourceRef: &source, Question: question, Answer: answer}})
		}()
	}
	wg.Wait()
	if stageErrors[0] != nil || stageErrors[1] != nil || counts[0]+counts[1] != 1 {
		t.Fatalf("concurrent runs: counts=%v errs=%v", counts, stageErrors)
	}
	var winner store.QAExtraction
	if err := db.Where("batch_no IN ? AND status = ?", []string{runA, runB}, store.QAKept).Take(&winner).Error; err != nil {
		t.Fatal(err)
	}
	var chunks [2][]int64
	var approvalErrors [2]error
	for i := range chunks {
		wg.Add(1)
		go func() { defer wg.Done(); chunks[i], approvalErrors[i] = repo.StartQAApproval(ctx, []int64{winner.ID}) }()
	}
	wg.Wait()
	if approvalErrors[0] != nil || approvalErrors[1] != nil || len(chunks[0]) != 1 || len(chunks[1]) != 1 || chunks[0][0] != chunks[1][0] {
		t.Fatalf("concurrent approval must link one chunk: ids=%v errs=%v", chunks, approvalErrors)
	}
	if done, err := repo.FinalizeKnowledge(ctx, chunks[0][0]); err != nil || !done {
		t.Fatalf("finalize: %v %v", done, err)
	}
	if chunks, err := repo.StartQAApproval(ctx, []int64{winner.ID}); err != nil || len(chunks) != 0 {
		t.Fatalf("completed replay: %v %v", chunks, err)
	}
	if err := db.First(&winner, winner.ID).Error; err != nil || winner.Status != store.QAApproved {
		t.Fatalf("staging finalize: %+v %v", winner, err)
	}
}
