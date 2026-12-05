package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

type chatRig struct {
	router *gin.Engine
	fm     *fakemodel.Model
	repo   *store.Repo
	db     *gorm.DB
}

// newChatRig 装配一个带 query_logistics 假工具的完整服务(不触网、不花钱)。
func newChatRig(t *testing.T, toolErr error) *chatRig {
	t.Helper()
	db := storetest.NewDB(t)
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	reg := tools.NewRegistry()
	stub, err := utils.InferTool("query_logistics", "查物流", func(ctx context.Context, in struct {
		OrderID string `json:"order_id" jsonschema:"required"`
	}) (stubLogistics, error) {
		if toolErr != nil {
			return stubLogistics{}, toolErr
		}
		return stubLogistics{OrderID: in.OrderID, Status: "运输中", City: "杭州"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(stub, tools.Policy{Retry: 1}); err != nil {
		t.Fatal(err)
	}
	svc, err := chat.New(chat.Deps{Model: fm, Templates: tpl, Repo: store.NewRepo(db), Tools: reg, Executor: tools.NewExecutor(reg, time.Second, 3, 3)},
		chat.Options{ShopName: "喵喵优选", AgentName: "小喵", TokenBudget: 2000})
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	return &chatRig{router: NewRouter(NewChatHandler(svc, "deepseek-chat"), nil), fm: fm, repo: store.NewRepo(db), db: db}
}

type stubLogistics struct {
	OrderID string `json:"order_id"`
	Status  string `json:"status"`
	City    string `json:"city"`
}

func postJSON(r *gin.Engine, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	return rec
}

func ptrInt(i int) *int { return &i }

func toolFragments() []fakemodel.Chunk {
	return []fakemodel.Chunk{
		{ToolCalls: []schema.ToolCall{{Index: ptrInt(0), ID: "call_1", Type: "function", Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_`}}}},
		{ToolCalls: []schema.ToolCall{{Index: ptrInt(0), Function: schema.FunctionCall{Arguments: `id":"1001"}`}}}},
	}
}

func usageChunk(p, c int) fakemodel.Chunk {
	return fakemodel.Chunk{Usage: &schema.TokenUsage{PromptTokens: p, CompletionTokens: c, TotalTokens: p + c}, FinishReason: "stop"}
}

func TestChatHandler_ToolTurnFrames(t *testing.T) {
	r := newChatRig(t, nil)
	r.fm.AddStreamScript(append([]fakemodel.Chunk{{Content: "我帮您查一下"}}, append(toolFragments(), usageChunk(100, 20))...)...)
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "在杭州"}, usageChunk(50, 10))

	rec := postJSON(r.router, "/api/chat", `{"user_id":"u-1","message":"订单 1001 到哪了"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Conversation-Id"); got != "1" {
		t.Errorf("X-Conversation-Id = %q", got)
	}
	frames := parseFrames(t, rec.Body.String())
	// role, content(preamble), tool_calls, tool_status running, tool_status ok, content, usage, [DONE]
	if len(frames) != 8 || frames[7] != "[DONE]" {
		t.Fatalf("frames = %d\n%s", len(frames), rec.Body.String())
	}
	first := decodeChunk(t, frames[0])
	if first.ConversationID != 1 || first.Choices[0].Delta.Role != "assistant" {
		t.Errorf("first frame = %+v", first)
	}
	if d := decodeChunk(t, frames[1]).Choices[0].Delta; d.Content != "我帮您查一下" {
		t.Errorf("preamble frame = %+v", d)
	}
	tc := decodeChunk(t, frames[2]).Choices[0].Delta.ToolCalls
	if len(tc) != 1 || tc[0].ID != "call_1" || tc[0].Function.Name != "query_logistics" || tc[0].Function.Arguments != `{"order_id":"1001"}` {
		t.Errorf("tool_calls frame = %+v", tc)
	}
	if frames[3] != `{"tool_status":{"name":"query_logistics","tool_call_id":"call_1","status":"running"}}` {
		t.Errorf("running frame = %s", frames[3])
	}
	var st ToolStatusFrame
	if err := json.Unmarshal([]byte(frames[4]), &st); err != nil || st.ToolStatus.Status != "ok" || st.ToolStatus.Name != "query_logistics" {
		t.Errorf("ok frame = %s (%v)", frames[4], err)
	}
	if d := decodeChunk(t, frames[5]).Choices[0].Delta; d.Content != "在杭州" {
		t.Errorf("answer frame = %+v", d)
	}
	last := decodeChunk(t, frames[6])
	if last.Usage == nil || last.Usage.PromptTokens != 150 || last.ConversationID != 1 || len(last.Choices) != 0 {
		t.Errorf("usage frame = %+v", last)
	}
	// 落库:user → assistant(tool_calls)→ tool → assistant
	ms, _ := r.repo.ListMessages(context.Background(), 1, 10)
	if len(ms) != 4 || ms[1].ToolCalls == nil || ms[2].Role != store.RoleTool || !strings.Contains(ms[2].Content, "杭州") {
		t.Errorf("db rows = %+v", ms)
	}
}

func TestChatHandler_DirectAnswerAndSecondTurn(t *testing.T) {
	r := newChatRig(t, nil)
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "在的"}, usageChunk(1, 1))
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "MH123"}, usageChunk(1, 1))
	rec := postJSON(r.router, "/api/chat", `{"user_id":"u-1","message":"我订单号是 MH123"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 4 || frames[3] != "[DONE]" { // role, content, usage, [DONE]
		t.Fatalf("frames = %d\n%s", len(frames), rec.Body.String())
	}
	convID := rec.Header().Get("X-Conversation-Id")
	rec2 := postJSON(r.router, "/api/chat", `{"user_id":"u-1","conversation_id":`+convID+`,"message":"我刚才说的订单号是多少"}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec2.Code, rec2.Body.String())
	}
	in := r.fm.Calls()[1].Input
	joined := ""
	for _, m := range in {
		joined += string(m.Role) + ":" + m.Content + "\n"
	}
	if !strings.Contains(joined, "user:我订单号是 MH123") || !strings.Contains(joined, "assistant:在的") {
		t.Errorf("second turn lacks context:\n%s", joined)
	}
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "嗯"}, usageChunk(1, 1))
	if rec3 := postJSON(r.router, "/api/chat", `{"user_id":"u-1","conversation_id":`+rec.Header().Get("X-Conversation-Id")+`,"message":"x"}`); rec3.Code != http.StatusOK {
		t.Errorf("same conversation id must be accepted: %d", rec3.Code)
	}
}

func TestChatHandler_BadRequests(t *testing.T) {
	r := newChatRig(t, nil)
	cases := map[string]struct {
		body string
		code int
		typ  string
	}{
		"missing user_id":        {`{"message":"你好"}`, http.StatusBadRequest, ErrorTypeInvalidRequest},
		"blank message":          {`{"user_id":"u","message":"  "}`, http.StatusBadRequest, ErrorTypeInvalidRequest},
		"invalid json":           {`{"user_id":`, http.StatusBadRequest, ErrorTypeInvalidRequest},
		"unknown conversation":   {`{"user_id":"u","message":"你好","conversation_id":999}`, http.StatusNotFound, ErrorTypeNotFound},
		"conversation_id string": {`{"user_id":"u","message":"你好","conversation_id":"abc"}`, http.StatusBadRequest, ErrorTypeInvalidRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := postJSON(r.router, "/api/chat", tc.body)
			if rec.Code != tc.code {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
				t.Error("must not start an SSE stream")
			}
			var body struct {
				Error ErrorObject `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Type != tc.typ {
				t.Errorf("body = %s", rec.Body.String())
			}
		})
	}
}

func TestChatHandler_UpstreamFailsBeforeFirstTokenIs502(t *testing.T) {
	r := newChatRig(t, nil) // 没有脚本 → 第一轮直接失败
	rec := postJSON(r.router, "/api/chat", `{"user_id":"u-1","message":"你好"}`)
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Header().Get("Content-Type"), "event-stream") {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestChatHandler_MidStreamFailureEmitsErrorFrame(t *testing.T) {
	r := newChatRig(t, nil)
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "您"}, fakemodel.Chunk{Err: ioUnexpectedEOF()})
	rec := postJSON(r.router, "/api/chat", `{"user_id":"u-1","message":"你好"}`)
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 4 || frames[3] != "[DONE]" {
		t.Fatalf("frames = %d\n%s", len(frames), rec.Body.String())
	}
	var body struct {
		Error ErrorObject `json:"error"`
	}
	if err := json.Unmarshal([]byte(frames[2]), &body); err != nil || body.Error.Type != ErrorTypeUpstream {
		t.Errorf("error frame = %s", frames[2])
	}
}

func TestChatHandler_ToolFailureStillStreamsAnswer(t *testing.T) {
	r := newChatRig(t, errors.New("db down"))
	r.fm.AddStreamScript(append(toolFragments(), usageChunk(1, 1))...)
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "暂时查不到"}, usageChunk(1, 1))
	rec := postJSON(r.router, "/api/chat", `{"user_id":"u-1","message":"1001 到哪了"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	frames := parseFrames(t, rec.Body.String())
	var st ToolStatusFrame
	if err := json.Unmarshal([]byte(frames[3]), &st); err != nil || st.ToolStatus.Status != "error" || !strings.Contains(st.ToolStatus.Message, "db down") {
		t.Fatalf("error status frame = %s", frames[3])
	}
	if len(frames) != 7 || frames[6] != "[DONE]" {
		t.Fatalf("frames = %d\n%s", len(frames), rec.Body.String())
	}
}

// ---- /api/agent ----

func TestAgentHandler_ToolTrajectory(t *testing.T) {
	r := newChatRig(t, nil)
	r.fm.AddStreamScript(append([]fakemodel.Chunk{{Content: "我帮您查一下"}}, append(toolFragments(), usageChunk(100, 20))...)...)
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "在杭州"}, usageChunk(50, 10))
	rec := postJSON(r.router, "/api/agent", `{"user_id":"u-1","message":"订单 1001 到哪了"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp AgentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ConversationID != 1 || resp.Preamble != "我帮您查一下" || resp.Answer != "在杭州" {
		t.Errorf("resp = %+v", resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "query_logistics" || resp.ToolCalls[0].Arguments != `{"order_id":"1001"}` {
		t.Errorf("tool_calls = %+v", resp.ToolCalls)
	}
	if len(resp.ToolResults) != 1 || resp.ToolResults[0].Status != "ok" || !strings.Contains(resp.ToolResults[0].Result, "杭州") {
		t.Errorf("tool_results = %+v", resp.ToolResults)
	}
	if resp.Usage == nil || resp.Usage.TotalTokens != 180 {
		t.Errorf("usage = %+v", resp.Usage)
	}
}

func TestAgentHandler_DirectAnswerAndErrors(t *testing.T) {
	r := newChatRig(t, nil)
	r.fm.AddStreamScript(fakemodel.Chunk{Content: "在的"}, usageChunk(1, 1))
	rec := postJSON(r.router, "/api/agent", `{"user_id":"u-1","message":"在吗"}`)
	var resp AgentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != 200 || resp.Answer != "在的" || resp.Preamble != "" || len(resp.ToolCalls) != 0 {
		t.Fatalf("status=%d resp=%+v err=%v body=%s", rec.Code, resp, err, rec.Body.String())
	}
	if rec := postJSON(r.router, "/api/agent", `{"user_id":"u-1","message":"x","conversation_id":42}`); rec.Code != http.StatusNotFound {
		t.Errorf("unknown conversation: status = %d", rec.Code)
	}
	r.fm.AddStreamScript() // 空脚本 → 上游返回空内容,应 502
	if rec := postJSON(r.router, "/api/agent", `{"user_id":"u-1","message":"x"}`); rec.Code != http.StatusBadGateway {
		t.Errorf("upstream failure: status = %d body=%s", rec.Code, rec.Body.String())
	}
}
