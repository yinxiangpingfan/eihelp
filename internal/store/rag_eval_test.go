package store_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestLowConfidenceQuestion_InsertAndList(t *testing.T) {
	db := storetest.NewDB(t)
	ctx, repo := t.Context(), store.NewRepo(db)

	conv, err := repo.CreateConversation(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	reason := "top=0.120 < 0.3"
	id, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{
		ConversationID: &conv.ID,
		RawQuestion:    "你们卖不卖汽车机油",
		Source:         store.LowConfSourceRetrieval,
		Reason:         &reason,
	})
	if err != nil || id <= 0 {
		t.Fatalf("InsertLowConfidence = %d, %v", id, err)
	}
	rows, err := repo.ListLowConfidence(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListLowConfidence = %d, %v", len(rows), err)
	}
	if rows[0].RawQuestion != "你们卖不卖汽车机油" || rows[0].Source != store.LowConfSourceRetrieval {
		t.Fatalf("unexpected row: %+v", rows[0])
	}
	if rows[0].ConversationID == nil || *rows[0].ConversationID != conv.ID {
		t.Fatalf("conversation_id mismatch: %v", rows[0].ConversationID)
	}

	if _, err := repo.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{RawQuestion: "test", Source: "bad"}); !errors.Is(err, store.ErrInvalidLowConfSource) {
		t.Fatalf("want ErrInvalidLowConfSource, got %v", err)
	}
}

func TestFaithCases_UpsertResolveAndRecurrence(t *testing.T) {
	db := storetest.NewDB(t)
	ctx, repo := t.Context(), store.NewRepo(db)

	citations := []map[string]any{
		{"n": 1, "chunk_id": 10, "section_path": "退货政策", "question": "退货", "answer": "7天无理由"},
	}
	in := store.FaithCaseInput{
		EvalID:     "A1",
		Bucket:     "A_policy",
		Query:      "退货政策是什么",
		Answer:     "支持15天无理由退货[1]",
		Reason:     "证据只说7天，未提15天",
		Citations:  citations,
		JudgeModel: "deepseek-chat",
	}
	if err := repo.UpsertFaithCase(ctx, in); err != nil {
		t.Fatal(err)
	}
	rows, total, counts, err := repo.ListFaithCases(ctx, "", 1, 20)
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("list = %d/%d, %v", len(rows), total, err)
	}
	if rows[0].Status != store.FaithStatusUnresolved || rows[0].SeenCount != 1 || counts[store.FaithStatusUnresolved] != 1 {
		t.Fatalf("unexpected initial case: %+v counts=%v", rows[0], counts)
	}
	if rows[0].Citations == nil || !strings.Contains(*rows[0].Citations, "7天无理由") {
		t.Fatalf("citations not saved: %v", rows[0].Citations)
	}

	// Mark resolved requires non-empty resolution
	if _, err := repo.UpdateFaithCaseStatus(ctx, rows[0].ID, store.FaithStatusResolved, "  "); !errors.Is(err, store.ErrResolutionRequired) {
		t.Fatalf("want ErrResolutionRequired, got %v", err)
	}
	resolved, err := repo.UpdateFaithCaseStatus(ctx, rows[0].ID, store.FaithStatusResolved, "已加强 Prompt 约束")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != store.FaithStatusResolved || resolved.ResolvedAt == nil || resolved.Resolution == nil || *resolved.Resolution != "已加强 Prompt 约束" {
		t.Fatalf("unexpected resolved case: %+v", resolved)
	}

	// Re-failing same eval_id reverts status to 未解决, clears resolution, increments seen_count, and keeps resolved_at (recurrence signal).
	in.Answer = "支持30天退货[1]"
	in.Reason = "再次编造30天"
	if err := repo.UpsertFaithCase(ctx, in); err != nil {
		t.Fatal(err)
	}
	rows, _, counts, err = repo.ListFaithCases(ctx, store.FaithStatusUnresolved, 1, 20)
	if err != nil || len(rows) != 1 {
		t.Fatalf("recurrence list = %d, %v", len(rows), err)
	}
	got := rows[0]
	if got.SeenCount != 2 || got.Status != store.FaithStatusUnresolved {
		t.Fatalf("want seen_count=2 unresolved, got %+v", got)
	}
	if got.Resolution != nil {
		t.Fatalf("resolution should be cleared on recurrence, got %q", *got.Resolution)
	}
	if got.ResolvedAt == nil {
		t.Fatal("resolved_at must be preserved on recurrence to flag relapse")
	}
	if counts[store.FaithStatusUnresolved] != 1 || counts[store.FaithStatusResolved] != 0 {
		t.Fatalf("unexpected counts: %v", counts)
	}
}
