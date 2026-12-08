package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestRepo_Layer1AnchorAndSegmentedSummary(t *testing.T) {
	ctx := context.Background()
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)

	conv, err := repo.CreateConversation(ctx, "u-ch07")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if conv.Summary != nil || conv.SummaryUptoMsgID != nil || conv.Layer1FromMsgID != nil {
		t.Fatalf("expected nil context fields on new conv, got %+v", conv)
	}

	if err := repo.UpdateLayer1Anchor(ctx, conv.ID, 12); err != nil {
		t.Fatalf("UpdateLayer1Anchor: %v", err)
	}
	got, err := repo.GetConversation(ctx, conv.ID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if got.Layer1FromMsgID == nil || *got.Layer1FromMsgID != 12 {
		t.Fatalf("want Layer1FromMsgID=12, got %v", got.Layer1FromMsgID)
	}

	// 连续追加 4 段摘要，投影仅保留最近 3 段，且新段绝不重复出现。
	for i := 1; i <= 4; i++ {
		fromID := int64((i-1)*10 + 1)
		uptoID := int64(i * 10)
		content := "第" + string(rune('0'+i)) + "段事实：订单100" + string(rune('0'+i))
		seg, err := repo.AppendSummarySegment(ctx, conv.ID, fromID, uptoID, content, 3)
		if err != nil {
			t.Fatalf("AppendSummarySegment #%d: %v", i, err)
		}
		if seg.Seq != i {
			t.Fatalf("want seq=%d, got %d", i, seg.Seq)
		}
	}

	recent, err := repo.ListRecentSummaries(ctx, conv.ID, 3)
	if err != nil {
		t.Fatalf("ListRecentSummaries: %v", err)
	}
	if len(recent) != 3 {
		t.Fatalf("want 3 recent segments, got %d", len(recent))
	}
	if recent[0].Seq != 2 || recent[1].Seq != 3 || recent[2].Seq != 4 {
		t.Fatalf("want ascending seq [2,3,4], got [%d,%d,%d]", recent[0].Seq, recent[1].Seq, recent[2].Seq)
	}

	got, err = repo.GetConversation(ctx, conv.ID)
	if err != nil {
		t.Fatalf("GetConversation after summaries: %v", err)
	}
	if got.SummaryUptoMsgID == nil || *got.SummaryUptoMsgID != 40 {
		t.Fatalf("want SummaryUptoMsgID=40, got %v", got.SummaryUptoMsgID)
	}
	if got.Summary == nil {
		t.Fatal("want non-nil Summary projection")
	}
	proj := *got.Summary
	if strings.Contains(proj, "第1段事实") {
		t.Fatalf("projection should keep only last 3 segments, got: %q", proj)
	}
	for _, want := range []string{"第2段事实", "第3段事实", "第4段事实"} {
		if strings.Count(proj, want) != 1 {
			t.Fatalf("want %q once in projection, got %q", want, proj)
		}
	}
	// 过期边界写入（upto <= 当前 40）应被单调性保护拒绝
	if _, err := repo.AppendSummarySegment(ctx, conv.ID, 31, 40, "过期重复写入", 3); err == nil {
		t.Fatal("expected error when summary upto regresses or duplicates")
	}
	// 不存在的会话应返回 ErrNotFound
	if _, err := repo.AppendSummarySegment(ctx, 999999, 1, 5, "孤儿摘要", 3); err == nil {
		t.Fatal("expected error for missing conversation")
	}
}

func TestRepo_ListConversationsByUserAndDialogMessages(t *testing.T) {
	ctx := context.Background()
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)

	c1, err := repo.CreateConversation(ctx, "u-list")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c1.ID, Role: store.RoleUser, Content: "订单 1001 什么时候到？"}); err != nil {
		t.Fatal(err)
	}
	rawCalls := `[{"id":"c1","function":{"name":"query_order","arguments":"{}"}}]`
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c1.ID, Role: store.RoleAssistant, Content: "", ToolCalls: &rawCalls}); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c1.ID, Role: store.RoleTool, Content: `{"status":"已签收"}`, ToolCallID: "c1"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c1.ID, Role: store.RoleAssistant, Content: "订单 1001 已签收。"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendSummarySegment(ctx, c1.ID, 1, 4, "用户询问订单1001物流，已告知签收。", 3); err != nil {
		t.Fatal(err)
	}

	time.Sleep(10 * time.Millisecond)
	c2, err := repo.CreateConversation(ctx, "u-list")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c2.ID, Role: store.RoleUser, Content: "运费怎么算？"}); err != nil {
		t.Fatal(err)
	}

	// 另一用户的会话不应混入
	if _, err := repo.CreateConversation(ctx, "u-other"); err != nil {
		t.Fatal(err)
	}

	items, err := repo.ListConversationsByUser(ctx, "u-list", 50)
	if err != nil {
		t.Fatalf("ListConversationsByUser: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("want 2 conversations for u-list, got %d", len(items))
	}
	// 新在前
	if items[0].ID != c2.ID || items[1].ID != c1.ID {
		t.Fatalf("want newest first [%d, %d], got [%d, %d]", c2.ID, c1.ID, items[0].ID, items[1].ID)
	}
	if items[0].Preview != "运费怎么算？" || items[0].HasSummary {
		t.Fatalf("unexpected c2 summary item: %+v", items[0])
	}
	if items[1].Preview != "订单 1001 什么时候到？" || !items[1].HasSummary {
		t.Fatalf("unexpected c1 summary item: %+v", items[1])
	}

	// ListDialogMessages 只返回 user 和最终 assistant 原文（跳过 tool 与纯 tool_calls 中间行）
	msgs, err := repo.ListDialogMessages(ctx, c1.ID)
	if err != nil {
		t.Fatalf("ListDialogMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("want 2 dialog messages, got %d", len(msgs))
	}
	if msgs[0].Role != store.RoleUser || msgs[1].Role != store.RoleAssistant {
		t.Fatalf("unexpected dialog roles: %+v", msgs)
	}
	if msgs[0].ID >= msgs[1].ID {
		t.Fatalf("want ascending IDs, got %d >= %d", msgs[0].ID, msgs[1].ID)
	}

	// 往旧会话 c1 继续追加消息，应刷新 updated_at 并使其浮回列表首位
	time.Sleep(15 * time.Millisecond)
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c1.ID, Role: store.RoleUser, Content: "续聊一条"}); err != nil {
		t.Fatal(err)
	}
	items2, err := repo.ListConversationsByUser(ctx, "u-list", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items2) != 2 || items2[0].ID != c1.ID {
		t.Fatalf("continuing c1 should bubble it to top, got %+v", items2)
	}
	if items2[0].Preview != "订单 1001 什么时候到？" {
		t.Fatalf("preview must remain the first user message, got %q", items2[0].Preview)
	}
}
