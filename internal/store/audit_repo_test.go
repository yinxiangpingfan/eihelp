package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestInsertToolAudit_RoundTripAndTruncation(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()

	// 1. 不存在对应会话时也能落审计(无外键约束)
	row, err := repo.InsertToolAudit(ctx, store.ToolAuditInput{
		ConversationID: 99999,
		ToolCallID:     strings.Repeat("c", 100),
		ToolName:       strings.Repeat("tool_", 40),
		ToolSource:     store.ToolSourceMCP,
		MCPServer:      "logistics",
		Arguments:      `{"tracking_no":"SF123456"}`,
		ResultSummary:  `{"status":"运输中"}`,
		Status:         store.ToolAuditStatusSuccess,
		RetryCount:     1,
		DurationMs:     42,
	})
	if err != nil {
		t.Fatalf("InsertToolAudit failed: %v", err)
	}
	if row.ID <= 0 {
		t.Fatalf("expected positive ID, got %d", row.ID)
	}
	if utf8.RuneCountInString(row.ToolName) != 128 {
		t.Fatalf("expected tool_name truncated to 128 runes, got %d", utf8.RuneCountInString(row.ToolName))
	}
	if row.ToolCallID == nil || utf8.RuneCountInString(*row.ToolCallID) != 64 {
		t.Fatalf("expected tool_call_id truncated to 64 runes, got %v", row.ToolCallID)
	}
	if row.MCPServer == nil || *row.MCPServer != "logistics" {
		t.Fatalf("unexpected mcp_server: %v", row.MCPServer)
	}

	// 2. 非法 JSON 参数自动包成合法 JSON 对象,且无会话上下文(ConversationID=0)可存 NULL
	row2, err := repo.InsertToolAudit(ctx, store.ToolAuditInput{
		ConversationID: 0,
		ToolName:       "create_ticket",
		ToolSource:     store.ToolSourceBuiltin,
		Arguments:      `{not-valid-json`,
		Status:         store.ToolAuditStatusPermissionDeny,
		ErrorMessage:   strings.Repeat("错", 600),
		RetryCount:     0,
		DurationMs:     5,
	})
	if err != nil {
		t.Fatalf("InsertToolAudit invalid json args failed: %v", err)
	}
	if row2.ConversationID != nil {
		t.Fatalf("expected nil conversation_id for 0, got %v", *row2.ConversationID)
	}
	if row2.Arguments == nil || !json.Valid([]byte(*row2.Arguments)) {
		t.Fatalf("expected normalized valid JSON arguments, got %v", row2.Arguments)
	}
	if row2.ErrorMessage == nil || utf8.RuneCountInString(*row2.ErrorMessage) != 500 {
		t.Fatalf("expected error_message truncated to 500 runes, got %v", row2.ErrorMessage)
	}

	latest, err := repo.LatestToolAudit(ctx, "create_ticket")
	if err != nil {
		t.Fatalf("LatestToolAudit failed: %v", err)
	}
	if latest.Status != store.ToolAuditStatusPermissionDeny {
		t.Fatalf("expected 权限拒绝, got %s", latest.Status)
	}

	list, err := repo.ListToolAuditsByConversation(ctx, 99999, 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("expected 1 audit for conv 99999, got %d err=%v", len(list), err)
	}

	if _, err := repo.LatestToolAudit(ctx, "never_called"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
