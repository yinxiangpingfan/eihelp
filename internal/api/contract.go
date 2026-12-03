package api

// 这里是 HTTP 线上的契约:请求体、OpenAI 兼容的流式 chunk、错误体。
// 业务服务(chat / aftersales)不认识这些类型,它们只产出领域事件,由 api 层翻译。

// ChatRequest 是 POST /api/chat 的请求体。
type ChatRequest struct {
	SessionID string `json:"session_id"` // 可选;为空时服务端生成,随首帧与响应头 X-Session-Id 回传
	Message   string `json:"message"`    // 必填,买家本轮消息
}

// Chunk 是 OpenAI 兼容的 chat.completion.chunk。
// session_id 是扩展字段,只出现在首帧和末帧;OpenAI 客户端会忽略不认识的字段。
type Chunk struct {
	ID        string   `json:"id"`
	Object    string   `json:"object"`
	Created   int64    `json:"created"`
	Model     string   `json:"model"`
	SessionID string   `json:"session_id,omitempty"`
	Choices   []Choice `json:"choices"`
	Usage     *Usage   `json:"usage,omitempty"` // 只在末帧
}

// Choice 的 FinishReason 恒为 null(显式输出),和 OpenAI 的中间帧一致;真正的结束信息靠末帧 + [DONE]。
type Choice struct {
	Index        int     `json:"index"`
	Delta        Delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

// Delta 里 Content 是正文,ReasoningContent 是 DeepSeek 一类推理模型的思考内容,二者互斥出现。
type Delta struct {
	Role             string `json:"role,omitempty"`
	Content          string `json:"content,omitempty"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// Usage 原样转发上游的 token 用量。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ErrorBody 是 OpenAI 风格的错误体:{"error":{"message":…,"type":…,"code":…}}。
type ErrorBody struct {
	Error ErrorObject `json:"error"`
}

type ErrorObject struct {
	Message string `json:"message"`
	Type    string `json:"type"` // invalid_request_error | upstream_error
	Code    string `json:"code,omitempty"`
}

const (
	ErrorTypeInvalidRequest = "invalid_request_error"
	ErrorTypeUpstream       = "upstream_error"
)
