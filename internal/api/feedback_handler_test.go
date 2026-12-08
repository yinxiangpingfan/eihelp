package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestFeedbackHandler_UpLogsOnlyAndDownPoolsWithSnapshotMatch(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	ctx := context.Background()
	conv, err := repo.CreateConversation(ctx, "u-fb")
	if err != nil {
		t.Fatal(err)
	}

	// 写入最近一轮的 audit checkpoint 快照
	snap := graph.CheckpointSnapshot{
		ConversationID:    conv.ID,
		RawQuery:          "买两件能包邮吗？",
		RetrievedSearched: true,
		RetrievedSnapshot: []kb.ChunkSnapshot{
			{Question: "运费规则", Answer: "满99包邮", RerankScore: 0.78, SectionPath: "配送/运费"},
		},
	}
	rawSnap, _ := json.Marshal(snap)
	if err := repo.CheckpointStore().Set(ctx, fmt.Sprintf("audit:conv:%d", conv.ID), rawSnap); err != nil {
		t.Fatal(err)
	}

	router := NewRouter(nil, nil, NewFeedbackHandler(repo, repo.CheckpointStore()))

	// 1. 👍 不落库
	reqUp := httptest.NewRequest(http.MethodPost, "/api/feedback", bytes.NewBufferString(
		fmt.Sprintf(`{"conversation_id":%d,"question":"买两件能包邮吗？","rating":"up"}`, conv.ID),
	))
	reqUp.Header.Set("Content-Type", "application/json")
	wUp := httptest.NewRecorder()
	router.ServeHTTP(wUp, reqUp)
	if wUp.Code != http.StatusOK || !strings.Contains(wUp.Body.String(), `"pooled":false`) {
		t.Fatalf("up failed: %d %s", wUp.Code, wUp.Body.String())
	}

	// 2. 👎 且原话一致(忽略空格) -> 落池并成功回捞快照
	reqDown := httptest.NewRequest(http.MethodPost, "/api/feedback", bytes.NewBufferString(
		fmt.Sprintf(`{"conversation_id":%d,"question":" 买两件 能包邮吗？ ","rating":"down"}`, conv.ID),
	))
	reqDown.Header.Set("Content-Type", "application/json")
	wDown := httptest.NewRecorder()
	router.ServeHTTP(wDown, reqDown)
	if wDown.Code != http.StatusOK || !strings.Contains(wDown.Body.String(), `"pooled":true`) || !strings.Contains(wDown.Body.String(), `"has_snapshot":true`) {
		t.Fatalf("down matched failed: %d %s", wDown.Code, wDown.Body.String())
	}

	// 3. 👎 但原话是早期另一轮 -> 落池但快照必须为 NULL(绝不错配)
	reqOther := httptest.NewRequest(http.MethodPost, "/api/feedback", bytes.NewBufferString(
		fmt.Sprintf(`{"conversation_id":%d,"question":"之前问过的猫砂问题","rating":"down"}`, conv.ID),
	))
	reqOther.Header.Set("Content-Type", "application/json")
	wOther := httptest.NewRecorder()
	router.ServeHTTP(wOther, reqOther)
	if wOther.Code != http.StatusOK || strings.Contains(wOther.Body.String(), `"has_snapshot":true`) {
		t.Fatalf("down mismatched should have no snapshot: %d %s", wOther.Code, wOther.Body.String())
	}

	rows, err := repo.ListLowConfidence(ctx, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected 2 pooled rows, got %d err=%v", len(rows), err)
	}
	if rows[0].RetrievedChunks != nil {
		t.Fatalf("mismatched turn must store nil snapshot, got %q", *rows[0].RetrievedChunks)
	}
	if rows[1].RetrievedChunks == nil || !strings.Contains(*rows[1].RetrievedChunks, "满99包邮") {
		t.Fatalf("matched turn missing snapshot: %v", rows[1].RetrievedChunks)
	}
}
