package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const objectChunk = "chat.completion.chunk"

// NewChunkID 生成 chatcmpl- 前缀的帧 id,和 OpenAI 的形状一致。
func NewChunkID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b) // Go 1.24 起 crypto/rand.Read 不会失败
	return "chatcmpl-" + hex.EncodeToString(b)
}

// SSEWriter 把一次对话响应写成 OpenAI 兼容的 SSE 流:首帧 role + conversation_id,中间若干 delta 帧
// (正文 / 思考 / 标准 tool_calls),工具执行状态走 tool_status 扩展帧,末帧 usage,最后 [DONE]。
// 每写一帧立即 Flush,保证 curl -N 能看到逐 token 输出。
type SSEWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	id      string
	model   string
	created int64
}

func NewSSEWriter(w http.ResponseWriter, id, model string) *SSEWriter {
	fl, _ := w.(http.Flusher)
	return &SSEWriter{w: w, flusher: fl, id: id, model: model, created: time.Now().Unix()}
}

// Start 写响应头和首帧。必须在任何正文写出之前调用;ResponseWriter 不支持 Flush 时直接报错。
func (s *SSEWriter) Start(conversationID int64) error {
	if s.flusher == nil {
		return errors.New("SSE 需要支持 Flush 的 ResponseWriter")
	}
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Conversation-Id", fmt.Sprint(conversationID))
	s.w.WriteHeader(http.StatusOK)
	return s.write(Chunk{
		ID:             s.id,
		Object:         objectChunk,
		Created:        s.created,
		Model:          s.model,
		ConversationID: conversationID,
		Choices:        []Choice{{Index: 0, Delta: Delta{Role: "assistant"}}},
	})
}

// Content 推一段正文。
func (s *SSEWriter) Content(text string) error {
	return s.write(s.chunk(Delta{Content: text}))
}

// Reasoning 推一段思考内容,和正文分开,不混进 content。
func (s *SSEWriter) Reasoning(text string) error {
	return s.write(s.chunk(Delta{ReasoningContent: text}))
}

// ToolCall 推标准 delta.tool_calls 帧:模型定下的工具调用(参数已合并完整)。
func (s *SSEWriter) ToolCall(index int, id, name, arguments string) error {
	return s.write(s.chunk(Delta{ToolCalls: []ToolCallDelta{{
		Index: index, ID: id, Type: "function", Function: Function{Name: name, Arguments: arguments},
	}}}))
}

// ToolStatus 推扩展帧:工具执行状态,给页面画徽章用。
func (s *SSEWriter) ToolStatus(st ToolStatus) error {
	return s.writeRaw(jsonString(ToolStatusFrame{ToolStatus: st}))
}

// Citations 推扩展帧:知识检索编号来源映射,给页面点角标看原文用。
func (s *SSEWriter) Citations(items []Citation) error {
	return s.writeRaw(jsonString(CitationsFrame{Citations: items}))
}

// Actions 推扩展帧:向前端下发独立交互按钮/表单建议(转人工 / 建工单 / 退款表单)。
func (s *SSEWriter) Actions(items []SuggestedAction) error {
	return s.writeRaw(jsonString(ActionsFrame{Actions: items}))
}

// Interrupt 推中断暂停帧(如订单选择器),并写 [DONE] 结束本次流(不发 done 帧,等前端调 /api/actions/resume 续跑)。
func (s *SSEWriter) Interrupt(p InterruptPayload) error {
	if err := s.writeRaw(jsonString(InterruptFrame{Interrupt: p})); err != nil {
		return err
	}
	return s.writeRaw("[DONE]")
}

// Done 写末帧(choices 为空数组 + usage + conversation_id)和 [DONE]。
func (s *SSEWriter) Done(conversationID int64, usage *Usage) error {
	if err := s.write(Chunk{
		ID:             s.id,
		Object:         objectChunk,
		Created:        s.created,
		Model:          s.model,
		ConversationID: conversationID,
		Choices:        []Choice{},
		Usage:          usage,
	}); err != nil {
		return err
	}
	return s.writeRaw("[DONE]")
}

// Fail 在流中途出错时写一帧 OpenAI 风格错误体,再写 [DONE] 收尾。
func (s *SSEWriter) Fail(message, typ string) error {
	if err := s.writeRaw(jsonString(ErrorBody{Error: ErrorObject{Message: message, Type: typ}})); err != nil {
		return err
	}
	return s.writeRaw("[DONE]")
}

func (s *SSEWriter) chunk(d Delta) Chunk {
	return Chunk{
		ID:      s.id,
		Object:  objectChunk,
		Created: s.created,
		Model:   s.model,
		Choices: []Choice{{Index: 0, Delta: d}},
	}
}

func (s *SSEWriter) write(v any) error { return s.writeRaw(jsonString(v)) }

func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":{"message":"序列化帧失败","type":"internal_error"}}`
	}
	return string(b)
}

// writeRaw 按 SSE 规范写一帧:每个物理行一个 "data: ",帧尾空行,然后 Flush。
// encoding/json 已把字符串里的换行转义成 \n 两个字符,按行拆只是保险。
// 写失败(客户端断开)时把错误返回给调用方,让它取消上游请求。
func (s *SSEWriter) writeRaw(data string) error {
	for _, line := range strings.Split(data, "\n") {
		if _, err := fmt.Fprintf(s.w, "data: %s\n", line); err != nil {
			return err
		}
	}
	if _, err := s.w.Write([]byte("\n")); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}
