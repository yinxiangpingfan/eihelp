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

// SSEWriter 把一次对话响应写成 OpenAI 兼容的 SSE 流:首帧 role + session_id,中间若干 delta 帧,
// 末帧 usage + session_id,最后 [DONE]。每写一帧立即 Flush,保证 curl -N 能看到逐 token 输出。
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

// Start 写响应头和首帧。必须在任何正文写出之前调用;ResponseWriter 不支持 Flush 时直接报错,
// 因为没有 Flush 的 SSE 等于攒完再一次吐出。
func (s *SSEWriter) Start(sessionID string) error {
	if s.flusher == nil {
		return errors.New("SSE 需要 支持 Flush 的 ResponseWriter")
	}
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Session-Id", sessionID)
	s.w.WriteHeader(http.StatusOK)
	return s.write(Chunk{
		ID:        s.id,
		Object:    objectChunk,
		Created:   s.created,
		Model:     s.model,
		SessionID: sessionID,
		Choices:   []Choice{{Index: 0, Delta: Delta{Role: "assistant"}}},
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

// Done 写末帧(choices 为空数组 + usage + session_id)和 [DONE]。
func (s *SSEWriter) Done(sessionID string, usage *Usage) error {
	if err := s.write(Chunk{
		ID:        s.id,
		Object:    objectChunk,
		Created:   s.created,
		Model:     s.model,
		SessionID: sessionID,
		Choices:   []Choice{},
		Usage:     usage,
	}); err != nil {
		return err
	}
	return s.writeRaw("[DONE]")
}

// Fail 在流中途出错时写一帧 OpenAI 风格错误体,再写 [DONE] 收尾。
func (s *SSEWriter) Fail(message, typ string) error {
	body, err := json.Marshal(ErrorBody{Error: ErrorObject{Message: message, Type: typ}})
	if err != nil {
		return err
	}
	if err := s.writeRaw(string(body)); err != nil {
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

func (s *SSEWriter) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.writeRaw(string(b))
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
