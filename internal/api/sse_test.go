package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// flushRecorder 统计 Flush 次数:SSE 每写一帧都必须刷,否则 curl 看不到逐 token 输出。
type flushRecorder struct {
	*httptest.ResponseRecorder
	flushes int
}

func newFlushRecorder() *flushRecorder {
	return &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (f *flushRecorder) Flush() {
	f.flushes++
	f.ResponseRecorder.Flush()
}

// parseFrames 把 SSE 原文切成一帧一帧,每帧返回其 data 行的内容(去掉 "data: " 前缀)。
func parseFrames(t *testing.T, raw string) []string {
	t.Helper()
	var out []string
	for _, frame := range strings.Split(strings.TrimSuffix(raw, "\n\n"), "\n\n") {
		if frame == "" {
			continue
		}
		for _, line := range strings.Split(frame, "\n") {
			if after, ok := strings.CutPrefix(line, "data: "); ok {
				out = append(out, after)
			} else if line != "" {
				t.Fatalf("unexpected non-data line in frame: %q", line)
			}
		}
	}
	return out
}

func decodeChunk(t *testing.T, data string) Chunk {
	t.Helper()
	var ch Chunk
	if err := json.Unmarshal([]byte(data), &ch); err != nil {
		t.Fatalf("frame is not valid JSON: %v\n%s", err, data)
	}
	return ch
}

func TestSSEWriter_FullSequenceIsOpenAICompatible(t *testing.T) {
	rec := newFlushRecorder()
	w := NewSSEWriter(rec, "chatcmpl-abc", "deepseek-chat")
	usage := &Usage{PromptTokens: 132, CompletionTokens: 48, TotalTokens: 180}

	if err := w.Start(42); err != nil {
		t.Fatal(err)
	}
	_ = w.Reasoning("先想想")
	_ = w.Content("您")
	_ = w.Content("好")
	if err := w.Done(42, usage); err != nil {
		t.Fatal(err)
	}

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q", ct)
	}
	for _, h := range []string{"Cache-Control", "Connection", "X-Accel-Buffering", "X-Conversation-Id"} {
		if rec.Header().Get(h) == "" {
			t.Errorf("header %s missing", h)
		}
	}
	if got := rec.Header().Get("X-Conversation-Id"); got != "42" {
		t.Errorf("X-Session-Id = %q", got)
	}

	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 6 {
		t.Fatalf("want 6 frames (role, reasoning, content, content, usage, [DONE]), got %d:\n%s", len(frames), rec.Body.String())
	}
	if frames[5] != "[DONE]" {
		t.Errorf("last frame = %q, want [DONE]", frames[5])
	}

	first := decodeChunk(t, frames[0])
	if first.Object != "chat.completion.chunk" || first.ID != "chatcmpl-abc" || first.Model != "deepseek-chat" {
		t.Errorf("first chunk envelope wrong: %+v", first)
	}
	if first.Created == 0 {
		t.Error("first chunk should carry created")
	}
	if first.ConversationID != 42 {
		t.Errorf("first chunk should carry conversation_id, got %+v", first)
	}
	if len(first.Choices) != 1 || first.Choices[0].Delta.Role != "assistant" || first.Choices[0].Delta.Content != "" {
		t.Errorf("first chunk delta should be role=assistant only, got %+v", first.Choices)
	}
	if first.Usage != nil {
		t.Error("first chunk must not carry usage")
	}

	reason := decodeChunk(t, frames[1])
	if reason.Choices[0].Delta.ReasoningContent != "先想想" || reason.Choices[0].Delta.Content != "" {
		t.Errorf("reasoning frame wrong: %+v", reason.Choices[0].Delta)
	}

	c2 := decodeChunk(t, frames[2])
	c3 := decodeChunk(t, frames[3])
	if c2.Choices[0].Delta.Content != "您" || c3.Choices[0].Delta.Content != "好" {
		t.Errorf("content frames wrong: %q %q", c2.Choices[0].Delta.Content, c3.Choices[0].Delta.Content)
	}
	if c2.Choices[0].Delta.Role != "" || c2.Choices[0].Delta.ReasoningContent != "" {
		t.Errorf("content frames must only carry content: %+v", c2.Choices[0].Delta)
	}

	last := decodeChunk(t, frames[4])
	if len(last.Choices) != 0 || last.Usage == nil || *last.Usage != *usage {
		t.Errorf("usage frame wrong: %+v", last)
	}
	if last.ConversationID != 42 {
		t.Errorf("usage frame should carry conversation_id, got %+v", last)
	}

	// 5 帧 JSON + [DONE],每帧至少刷一次
	if rec.flushes < 6 {
		t.Errorf("expected a Flush after every frame, got %d", rec.flushes)
	}
}

func TestSSEWriter_RawJSONShape(t *testing.T) {
	rec := newFlushRecorder()
	w := NewSSEWriter(rec, "chatcmpl-abc", "m")
	_ = w.Start(7)
	_ = w.Content("您")
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 2 {
		t.Fatalf("want 2 frames, got %d", len(frames))
	}
	// 键顺序与 OpenAI 一致:conversation_id 作为扩展字段放在 model 后面
	if want := `{"id":"chatcmpl-abc","object":"chat.completion.chunk","created":`; !strings.HasPrefix(frames[0], want) {
		t.Errorf("first frame prefix = %s", frames[0])
	}
	if !strings.Contains(frames[0], `"model":"m","conversation_id":7,"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`) {
		t.Errorf("first frame shape = %s", frames[0])
	}
	if !strings.HasSuffix(frames[1], `"choices":[{"index":0,"delta":{"content":"您"},"finish_reason":null}]}`) {
		t.Errorf("content frame shape = %s", frames[1])
	}
	if strings.Contains(frames[1], "conversation_id") {
		t.Errorf("content frames should not repeat conversation_id: %s", frames[1])
	}
}

func TestSSEWriter_NewlineInContentStaysOneFrame(t *testing.T) {
	rec := newFlushRecorder()
	w := NewSSEWriter(rec, "id", "m")
	_ = w.Start(1)
	_ = w.Content("第一行\n第二行\r\n{\"json\":true}")
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 2 {
		t.Fatalf("newline inside content must not break the frame, got %d frames:\n%s", len(frames), rec.Body.String())
	}
	if got := decodeChunk(t, frames[1]).Choices[0].Delta.Content; got != "第一行\n第二行\r\n{\"json\":true}" {
		t.Errorf("content did not round-trip: %q", got)
	}
}

func TestSSEWriter_FailEmitsErrorThenDone(t *testing.T) {
	rec := newFlushRecorder()
	w := NewSSEWriter(rec, "id", "m")
	_ = w.Start(1)
	if err := w.Fail("上游超时", "upstream_error"); err != nil {
		t.Fatal(err)
	}
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 3 {
		t.Fatalf("want 3 frames, got %d:\n%s", len(frames), rec.Body.String())
	}
	var body struct {
		Error ErrorObject `json:"error"`
	}
	if err := json.Unmarshal([]byte(frames[1]), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Message != "上游超时" || body.Error.Type != "upstream_error" {
		t.Errorf("error frame wrong: %+v", body.Error)
	}
	if frames[2] != "[DONE]" {
		t.Errorf("error must be followed by [DONE], got %q", frames[2])
	}
}

func TestNewChunkID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := NewChunkID()
		if !strings.HasPrefix(id, "chatcmpl-") || len(id) != len("chatcmpl-")+24 {
			t.Fatalf("unexpected id format %q", id)
		}
		for _, r := range strings.TrimPrefix(id, "chatcmpl-") {
			if !strings.ContainsRune("0123456789abcdef", r) {
				t.Fatalf("id must be lowercase hex: %q", id)
			}
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestSSEWriter_ToolCallFrameIsOpenAIShaped(t *testing.T) {
	rec := newFlushRecorder()
	w := NewSSEWriter(rec, "id", "m")
	_ = w.Start(1)
	if err := w.ToolCall(0, "call_1", "query_logistics", `{"order_id":"1001"}`); err != nil {
		t.Fatal(err)
	}
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 2 {
		t.Fatalf("frames = %d", len(frames))
	}
	if !strings.HasSuffix(frames[1], `"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"query_logistics","arguments":"{\"order_id\":\"1001\"}"}}]},"finish_reason":null}]}`) {
		t.Errorf("tool_calls frame shape = %s", frames[1])
	}
	var ch Chunk
	if err := json.Unmarshal([]byte(frames[1]), &ch); err != nil || len(ch.Choices[0].Delta.ToolCalls) != 1 || ch.Choices[0].Delta.ToolCalls[0].Function.Name != "query_logistics" {
		t.Errorf("tool_calls frame must round-trip: %v %s", err, frames[1])
	}
}

func TestSSEWriter_ToolStatusExtensionFrame(t *testing.T) {
	rec := newFlushRecorder()
	w := NewSSEWriter(rec, "id", "m")
	_ = w.Start(1)
	_ = w.ToolStatus(ToolStatus{Name: "query_faq", ToolCallID: "call_9", Status: "error", ElapsedMs: 12, Message: "工具 query_faq 执行失败:boom"})
	frames := parseFrames(t, rec.Body.String())
	if len(frames) != 2 || frames[1] != `{"tool_status":{"name":"query_faq","tool_call_id":"call_9","status":"error","elapsed_ms":12,"message":"工具 query_faq 执行失败:boom"}}` {
		t.Fatalf("frames = %v", frames)
	}
}

var _ http.Flusher = (*flushRecorder)(nil)
