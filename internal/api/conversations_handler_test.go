package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/api"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestConversationsHandler_ListAndMessages(t *testing.T) {
	ctx := context.Background()
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)

	c1, err := repo.CreateConversation(ctx, "u-side")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c1.ID, Role: store.RoleUser, Content: "订单1001到了吗"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendMessage(ctx, &store.Message{ConversationID: c1.ID, Role: store.RoleAssistant, Content: "订单1001已签收"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendSummarySegment(ctx, c1.ID, 1, 2, "用户查询订单1001。", 3); err != nil {
		t.Fatal(err)
	}

	router := api.NewRouter(nil, nil, nil, api.NewConversationsHandler(repo))

	// 1. 缺 user_id 返回 400
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 when user_id missing, got %d", w.Code)
	}

	// 2. 正常列出用户会话（带首问预览 + has_summary）
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations?user_id=u-side", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", w.Code, w.Body.String())
	}
	var listResp struct {
		Items []store.ConversationListItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].Preview != "订单1001到了吗" || !listResp.Items[0].HasSummary {
		t.Fatalf("unexpected list response: %+v", listResp.Items)
	}

	// 3. 回载历史原文消息（对齐 MewHelp，不强制 user_id）
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations/"+strconv.FormatInt(c1.ID, 10)+"/messages", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", w.Code, w.Body.String())
	}
	var msgResp struct {
		Items []api.ConversationMessageItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &msgResp); err != nil {
		t.Fatal(err)
	}
	if len(msgResp.Items) != 2 || msgResp.Items[0].Role != "user" || msgResp.Items[1].Role != "assistant" {
		t.Fatalf("unexpected messages response: %+v", msgResp.Items)
	}

	// 4. 不存在的会话返回 404；非法 id 返回 400
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations/99999/messages", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404 for missing conversation, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations/abc/messages", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for invalid id, got %d", w.Code)
	}
}
