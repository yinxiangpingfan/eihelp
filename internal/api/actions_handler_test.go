package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

type fixedClassifier struct {
	intent string
}

func (f fixedClassifier) Classify(_ context.Context, _, _ string) graph.IntentResult {
	return graph.IntentResult{Intent: f.intent, Confidence: 0.99}
}

func TestActionsHandler_CreateTicketEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	conv, err := repo.CreateConversation(context.Background(), "u-act")
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.Local) }
	r := NewRouter(nil, nil, NewActionsHandler(repo, fixedNow))

	// 1. 合法创建
	body := fmt.Sprintf(`{"user_id":"u-act","conversation_id":%d,"description":"物流延迟严重,我要投诉","ticket_type":"投诉"}`, conv.ID)
	rec := postJSON(r, "/api/actions/create-ticket", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp CreateTicketResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TicketNo != "TK20261206001" || resp.ConversationID != conv.ID || resp.TicketType != store.TicketTypeComplaint {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	saved, err := repo.GetTicket(context.Background(), resp.TicketNo)
	if err != nil || saved.Description != "物流延迟严重,我要投诉" {
		t.Fatalf("saved ticket mismatch: %+v err=%v", saved, err)
	}

	// 2. 越权创建 -> 403
	rec403 := postJSON(r, "/api/actions/create-ticket", fmt.Sprintf(`{"user_id":"other-user","conversation_id":%d,"description":"越权投诉","ticket_type":"投诉"}`, conv.ID))
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d body=%s", rec403.Code, rec403.Body.String())
	}

	// 3. 会话不存在 -> 404
	rec404 := postJSON(r, "/api/actions/create-ticket", `{"user_id":"u-act","conversation_id":999999,"description":"投诉","ticket_type":"投诉"}`)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d body=%s", rec404.Code, rec404.Body.String())
	}

	// 4. 参数非法 -> 400 (空描述 & 空白 user_id 防 IDOR 绕过)
	rec400 := postJSON(r, "/api/actions/create-ticket", fmt.Sprintf(`{"user_id":"u-act","conversation_id":%d,"description":"","ticket_type":"投诉"}`, conv.ID))
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", rec400.Code, rec400.Body.String())
	}
	recSpaceUID := postJSON(r, "/api/actions/create-ticket", fmt.Sprintf(`{"user_id":"   ","conversation_id":%d,"description":"尝试空白user_id绕过","ticket_type":"投诉"}`, conv.ID))
	if recSpaceUID.Code != http.StatusBadRequest {
		t.Fatalf("want 400 on whitespace user_id, got %d body=%s", recSpaceUID.Code, recSpaceUID.Body.String())
	}
}

func TestChatHandler_ComplaintEmitsSSEActionsAndAgentResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	if err := tools.RegisterBusiness(reg, &tools.Deps{Repo: repo, Now: time.Now}); err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	svc, err := chat.New(chat.Deps{
		Model:           fm,
		Templates:       tpl,
		Repo:            repo,
		Tools:           reg,
		Executor:        tools.NewExecutor(reg, time.Second, 3, 3),
		Classifier:      fixedClassifier{intent: graph.IntentComplaint},
		CheckpointStore: repo.CheckpointStore(),
	}, chat.Options{ShopName: "喵喵优选", AgentName: "小易", MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRouter(NewChatHandler(svc, "deepseek-chat"), nil, NewActionsHandler(repo, time.Now))

	// /api/chat SSE 流里应包含 actions 扩展帧
	recSSE := postJSON(r, "/api/chat", `{"user_id":"u-c1","message":"我要投诉"}`)
	if recSSE.Code != http.StatusOK {
		t.Fatalf("sse status=%d body=%s", recSSE.Code, recSSE.Body.String())
	}
	frames := parseFrames(t, recSSE.Body.String())
	foundActions := false
	for _, fr := range frames {
		if fr == "[DONE]" {
			continue
		}
		var af ActionsFrame
		if err := json.Unmarshal([]byte(fr), &af); err == nil && len(af.Actions) == 2 {
			if af.Actions[0].Type == graph.ActionTransferHuman && af.Actions[1].Type == graph.ActionCreateTicket {
				foundActions = true
			}
		}
	}
	if !foundActions {
		t.Fatalf("expected SSE actions frame with 2 buttons, got:\n%s", recSSE.Body.String())
	}

	// /api/agent 非流式响应包含 intent / route / suggested_actions
	recAgent := postJSON(r, "/api/agent", `{"user_id":"u-c2","message":"我要投诉你们"}`)
	if recAgent.Code != http.StatusOK {
		t.Fatalf("agent status=%d body=%s", recAgent.Code, recAgent.Body.String())
	}
	var agentResp AgentResponse
	if err := json.Unmarshal(recAgent.Body.Bytes(), &agentResp); err != nil {
		t.Fatal(err)
	}
	if agentResp.Intent != graph.IntentComplaint || agentResp.Route != graph.RouteComplaint || len(agentResp.SuggestedActions) != 2 {
		t.Fatalf("unexpected agentResp: %+v", agentResp)
	}
}

type stubPolicy struct{}

func (stubPolicy) SearchHybridRerank(_ context.Context, _ string) ([]kb.VectorHit, error) {
	return []kb.VectorHit{{ID: 1, Question: "退货政策", Answer: "7天无理由可退", RerankScore: 0.9}}, nil
}

func TestActionsHandler_CreateRefundAndResumeSSEFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	if err := tools.RegisterBusiness(reg, &tools.Deps{Repo: repo, Now: time.Now}); err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_rf",
			Type:     "function",
			Function: schema.FunctionCall{Name: "submit_refund", Arguments: `{"order_id":"1001"}`},
		}},
	})
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "订单 1001 符合退货条件[1]，请在下方表单选择原因提交。",
	})

	svc, err := chat.New(chat.Deps{
		Model:           fm,
		Templates:       tpl,
		Repo:            repo,
		Tools:           reg,
		Executor:        tools.NewExecutor(reg, time.Second, 3, 3),
		Classifier:      fixedClassifier{intent: graph.IntentRefund},
		Policy:          stubPolicy{},
		CheckpointStore: repo.CheckpointStore(),
	}, chat.Options{ShopName: "喵喵优选", AgentName: "小易", MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 7, 14, 0, 0, 0, time.Local) }
	r := NewRouter(NewChatHandler(svc, "deepseek-chat"), nil, NewActionsHandler(repo, fixedNow).WithChat(svc, "deepseek-chat"))

	// 1. 不带订单号发 /api/chat → 收到 interrupt(select_order) 帧
	rec1 := postJSON(r, "/api/chat", `{"user_id":"u-rf","message":"我要退款"}`)
	if rec1.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var intr InterruptPayload
	for _, fr := range parseFrames(t, rec1.Body.String()) {
		if fr == "[DONE]" {
			continue
		}
		var inf InterruptFrame
		if err := json.Unmarshal([]byte(fr), &inf); err == nil && inf.Interrupt.Kind != "" {
			intr = inf.Interrupt
		}
	}
	if intr.Kind != graph.InterruptKindSelectOrder || intr.ConversationID == 0 || len(intr.Orders) < 2 {
		t.Fatalf("expected select_order interrupt frame, got %+v raw:\n%s", intr, rec1.Body.String())
	}

	// 1.5 携带不匹配的 override interrupt_id → 409 Conflict(不误覆盖断点)
	recMismatch := postJSON(r, "/api/actions/resume", fmt.Sprintf(`{"user_id":"u-rf","conversation_id":%d,"order_id":"1001","interrupt_id":"wrong-id"}`, intr.ConversationID))
	if recMismatch.Code != http.StatusConflict {
		t.Fatalf("want 409 on mismatched interrupt_id, got %d body=%s", recMismatch.Code, recMismatch.Body.String())
	}

	// 1.6 越权用户 resume → 403 Forbidden
	rec403 := postJSON(r, "/api/actions/resume", fmt.Sprintf(`{"user_id":"other","conversation_id":%d,"order_id":"1001"}`, intr.ConversationID))
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("want 403 on cross-user resume, got %d body=%s", rec403.Code, rec403.Body.String())
	}

	// 2. 点选订单 1001 调 /api/actions/resume → 续跑完成并下发 refund_form 动作
	resumeBody := fmt.Sprintf(`{"user_id":"u-rf","conversation_id":%d,"order_id":"1001"}`, intr.ConversationID)
	rec2 := postJSON(r, "/api/actions/resume", resumeBody)
	if rec2.Code != http.StatusOK {
		t.Fatalf("resume status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), `"refund_form"`) || !strings.Contains(rec2.Body.String(), `"1001"`) {
		t.Fatalf("expected refund_form in resumed SSE, got:\n%s", rec2.Body.String())
	}

	// 3. 再次 resume 应返回 409 Conflict(断点已清理)
	recConflict := postJSON(r, "/api/actions/resume", resumeBody)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("want 409 after completion, got %d body=%s", recConflict.Code, recConflict.Body.String())
	}

	// 4. 提交退款表单 POST /api/actions/create-refund → 写 tickets(ticket_type='退款')
	refundBody := fmt.Sprintf(`{"user_id":"u-rf","conversation_id":%d,"order_id":"1001","reason":"七天无理由"}`, intr.ConversationID)
	rec3 := postJSON(r, "/api/actions/create-refund", refundBody)
	if rec3.Code != http.StatusOK {
		t.Fatalf("create-refund status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	var rfResp CreateRefundResponse
	if err := json.Unmarshal(rec3.Body.Bytes(), &rfResp); err != nil {
		t.Fatal(err)
	}
	if rfResp.TicketNo != "TK20261207001" || rfResp.TicketType != store.TicketTypeRefund || rfResp.OrderID != "1001" {
		t.Fatalf("unexpected refund resp: %+v", rfResp)
	}

	// 5. 非法退款原因 → 400
	recBad := postJSON(r, "/api/actions/create-refund", fmt.Sprintf(`{"user_id":"u-rf","conversation_id":%d,"order_id":"1001","reason":"随便"}`, intr.ConversationID))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("want 400 on bad reason, got %d", recBad.Code)
	}
}

func TestActionsHandler_ConfirmTicketInterruptAndResumeSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := func() time.Time { return time.Date(2026, 12, 7, 20, 0, 0, 0, time.Local) }
	reg := tools.NewRegistry()
	if err := tools.RegisterBusiness(reg, &tools.Deps{Repo: repo, Now: fixedNow}); err != nil {
		t.Fatal(err)
	}
	toolEng := tools.NewEngine(tools.EngineConfig{Audit: repo, RetryBaseDelay: time.Millisecond})

	fm := fakemodel.New()
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_api_tk",
			Type:     "function",
			Function: schema.FunctionCall{Name: "create_ticket", Arguments: `{"description":"猫砂盆故障","ticket_type":"售后"}`},
		}},
	})
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "已为您创建工单 TK20261207001。",
	})

	svc, err := chat.New(chat.Deps{
		Model:           fm,
		Templates:       tpl,
		Repo:            repo,
		Tools:           reg,
		ToolEngine:      toolEng,
		Classifier:      fixedClassifier{intent: graph.IntentHuman},
		CheckpointStore: repo.CheckpointStore(),
	}, chat.Options{ShopName: "喵喵优选", AgentName: "小易", MaxAgentSteps: 4})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRouter(NewChatHandler(svc, "deepseek-chat"), nil, NewActionsHandler(repo, fixedNow).WithChat(svc, "deepseek-chat"))

	// 1. /api/agent 触发 confirm_ticket 中断
	rec1 := postJSON(r, "/api/agent", `{"user_id":"u-tk-api","message":"帮我建个工单，猫砂盆故障"}`)
	if rec1.Code != http.StatusOK {
		t.Fatalf("agent status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var agentResp AgentResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &agentResp); err != nil {
		t.Fatal(err)
	}
	if agentResp.Interrupt == nil || agentResp.Interrupt.Kind != graph.InterruptKindConfirmTicket || agentResp.Interrupt.Preview == nil {
		t.Fatalf("expected confirm_ticket interrupt, got %+v", agentResp)
	}

	// 2. 缺 order_id 和 confirmed → 400
	rec400 := postJSON(r, "/api/actions/resume", fmt.Sprintf(`{"user_id":"u-tk-api","conversation_id":%d}`, agentResp.ConversationID))
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("want 400 on empty resume payload, got %d body=%s", rec400.Code, rec400.Body.String())
	}

	// 3. confirmed=true 续跑 → 写 tickets + 流式返回工单号
	recOK := postJSON(r, "/api/actions/resume", fmt.Sprintf(`{"user_id":"u-tk-api","conversation_id":%d,"confirmed":true,"interrupt_id":%q}`, agentResp.ConversationID, agentResp.Interrupt.InterruptID))
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), "TK20261207001") {
		t.Fatalf("expected confirmed SSE with ticket_no, status=%d body=%s", recOK.Code, recOK.Body.String())
	}
	if _, err := repo.GetTicket(context.Background(), "TK20261207001"); err != nil {
		t.Fatalf("expected ticket persisted in DB: %v", err)
	}
}
