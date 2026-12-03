package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/chat"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func newChatRouter(t *testing.T, fm *fakemodel.Model) *gin.Engine {
	t.Helper()
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(100, time.Hour)
	svc := chat.New(fm, tpl, store, chat.Options{ShopName: "喵喵优选", AgentName: "小喵", TokenBudget: 2000})
	gin.SetMode(gin.TestMode)
	return NewRouter(NewChatHandler(svc, "deepseek-chat"), nil)
}

func postChat(r *gin.Engine, body string) *flushRecorder {
	rec := newFlushRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	return rec
}

func TestChatHandler_StreamsOpenAICompatibleFrames(t *testing.T) {
	fm := fakemodel.New()
	fm.AddStreamScript(
		fakemodel.Chunk{Reasoning: "先想"},
		fakemodel.Chunk{Content: "您"},
		fakemodel.Chunk{Content: "好"},
		fakemodel.Chunk{Usage: &schema.TokenUsage{PromptTokens: 132, CompletionTokens: 48, TotalTokens: 180}, FinishReason: "stop"},
	)
	rec := postChat(newChatRouter(t, fm), `{"session_id":"sess-9","message":"你好"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Session-Id"); got != "sess-9" {
		t.Errorf("X-Session-Id = %q", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q", ct)
	}
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 6 || frames[5] != "[DONE]" {
		t.Fatalf("frames = %d\n%s", len(frames), rec.Body.String())
	}
	first := decodeChunk(t, frames[0])
	if first.SessionID != "sess-9" || first.Model != "deepseek-chat" || first.Choices[0].Delta.Role != "assistant" {
		t.Errorf("first frame = %+v", first)
	}
	if d := decodeChunk(t, frames[1]).Choices[0].Delta; d.ReasoningContent != "先想" || d.Content != "" {
		t.Errorf("reasoning frame = %+v", d)
	}
	if d := decodeChunk(t, frames[2]).Choices[0].Delta; d.Content != "您" {
		t.Errorf("content frame = %+v", d)
	}
	last := decodeChunk(t, frames[4])
	if last.Usage == nil || last.Usage.PromptTokens != 132 || last.Usage.TotalTokens != 180 || len(last.Choices) != 0 || last.SessionID != "sess-9" {
		t.Errorf("usage frame = %+v", last)
	}
}

func TestChatHandler_GeneratesSessionIDWhenMissing(t *testing.T) {
	fm := fakemodel.New()
	fm.AddStreamScript(fakemodel.Chunk{Content: "在"})
	rec := postChat(newChatRouter(t, fm), `{"message":"在吗"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	sid := rec.Header().Get("X-Session-Id")
	if len(sid) != 32 {
		t.Fatalf("X-Session-Id = %q, want generated 32-hex id", sid)
	}
	frames := parseFrames(t, rec.Body.String())
	if got := decodeChunk(t, frames[0]).SessionID; got != sid {
		t.Errorf("first frame session_id %q != header %q", got, sid)
	}
}

func TestChatHandler_SecondTurnWithSameSessionIDCarriesContext(t *testing.T) {
	fm := fakemodel.New()
	fm.AddStreamScript(fakemodel.Chunk{Content: "在的"})
	fm.AddStreamScript(fakemodel.Chunk{Content: "MH123"})
	r := newChatRouter(t, fm)
	postChat(r, `{"session_id":"sess-2","message":"我订单号是 MH123"}`)
	rec := postChat(r, `{"session_id":"sess-2","message":"我刚才说的订单号是多少"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	second := fm.Inputs()[1]
	joined := ""
	for _, m := range second {
		joined += string(m.Role) + ":" + m.Content + "\n"
	}
	if !strings.Contains(joined, "user:我订单号是 MH123") || !strings.Contains(joined, "assistant:在的") {
		t.Errorf("second turn lacks first turn context:\n%s", joined)
	}
}

func TestChatHandler_EmptyMessageIs400JSON(t *testing.T) {
	rec := postChat(newChatRouter(t, fakemodel.New()), `{"session_id":"s","message":"   "}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Error("must not start an SSE stream for a bad request")
	}
	var body struct {
		Error ErrorObject `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Type != ErrorTypeInvalidRequest || body.Error.Message == "" {
		t.Errorf("error body = %s", rec.Body.String())
	}
}

func TestChatHandler_InvalidJSONIs400(t *testing.T) {
	rec := postChat(newChatRouter(t, fakemodel.New()), `{"message":`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestChatHandler_UpstreamFailsBeforeFirstTokenIs502JSON(t *testing.T) {
	// 没有脚本 → Stream 直接报错,首 token 之前
	rec := postChat(newChatRouter(t, fakemodel.New()), `{"message":"你好"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Error("failure before the first token must be a plain JSON error, not SSE")
	}
	var body struct {
		Error ErrorObject `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Type != ErrorTypeUpstream {
		t.Errorf("error body = %s", rec.Body.String())
	}
}

func TestChatHandler_MidStreamErrorEmitsErrorFrameThenDone(t *testing.T) {
	fm := fakemodel.New()
	fm.AddStreamScript(fakemodel.Chunk{Content: "您"}, fakemodel.Chunk{Err: io.ErrUnexpectedEOF})
	rec := postChat(newChatRouter(t, fm), `{"message":"你好"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 4 || frames[3] != "[DONE]" {
		t.Fatalf("frames = %d\n%s", len(frames), rec.Body.String())
	}
	var body struct {
		Error ErrorObject `json:"error"`
	}
	if err := json.Unmarshal([]byte(frames[2]), &body); err != nil || body.Error.Type != ErrorTypeUpstream || body.Error.Message == "" {
		t.Errorf("error frame = %s", frames[2])
	}
}
