package api

// 这里是 HTTP 线上的契约:请求体、OpenAI 兼容的流式 chunk、工具状态扩展帧、错误体。
// 业务服务(chat / aftersales)不认识这些类型,它们只产出领域事件,由 api 层翻译。

// ChatRequest 是 POST /api/chat 和 POST /api/agent 的请求体。
type ChatRequest struct {
	UserID         string `json:"user_id"`                   // 必填,页面生成的稳定用户标识
	Message        string `json:"message"`                   // 必填,买家本轮消息
	ConversationID int64  `json:"conversation_id,omitempty"` // 可选;为 0 时新建会话,随首帧与响应头 X-Conversation-Id 回传
}

// Chunk 是 OpenAI 兼容的 chat.completion.chunk。
// conversation_id 是扩展字段,只出现在首帧和末帧;tool_calls 走标准的 delta.tool_calls。
type Chunk struct {
	ID             string   `json:"id"`
	Object         string   `json:"object"`
	Created        int64    `json:"created"`
	Model          string   `json:"model"`
	ConversationID int64    `json:"conversation_id,omitempty"`
	Choices        []Choice `json:"choices"`
	Usage          *Usage   `json:"usage,omitempty"` // 只在末帧
}

// Choice 的 FinishReason 恒为 null(显式输出),和 OpenAI 的中间帧一致;真正的结束信息靠末帧 + [DONE]。
type Choice struct {
	Index        int     `json:"index"`
	Delta        Delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

// Delta 里 Content 是正文,ReasoningContent 是推理模型的思考内容,ToolCalls 是模型定下的工具调用。
type Delta struct {
	Role             string          `json:"role,omitempty"`
	Content          string          `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCallDelta `json:"tool_calls,omitempty"`
}

// ToolCallDelta 对齐 OpenAI 的 delta.tool_calls[];本服务在参数合并完整后一次给全,不分片。
type ToolCallDelta struct {
	Index    int      `json:"index"`
	ID       string   `json:"id,omitempty"`
	Type     string   `json:"type,omitempty"`
	Function Function `json:"function"`
}

// Function 是工具调用的名字与参数(JSON 串)。
type Function struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// Usage 原样转发上游的 token 用量(有工具时为两轮之和)。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ToolStatusFrame 是扩展帧(非 OpenAI 标准),只在流里给页面画"执行中 → 成功 / 失败"徽章,不入库。
type ToolStatusFrame struct {
	ToolStatus ToolStatus `json:"tool_status"`
}

// Citation 是答案角标 [n] 到来源 chunk 的映射。
type Citation struct {
	N           int    `json:"n"`
	ID          int64  `json:"id"`
	SectionPath string `json:"section_path"`
	Question    string `json:"question"`
	Answer      string `json:"answer"`
	ContentType string `json:"content_type"`
}

// CitationsFrame 是扩展帧,在知识检索过闸后下发给前端渲染可点引用角标,不入库。
type CitationsFrame struct {
	Citations []Citation `json:"citations"`
}

// ActionDraft 是建工单建议按钮的预填草稿。
type ActionDraft struct {
	Description string `json:"description"`
	TicketType  string `json:"ticket_type"`
}

// OrderSummary 是订单选择器卡片展示的单笔订单摘要。
type OrderSummary struct {
	OrderID string  `json:"order_id"`
	Product string  `json:"product"`
	Status  string  `json:"status"`
	Amount  float64 `json:"amount"`
}

// RefundActionDraft 是退款单表单卡片的预填信息与固定原因选项。
type RefundActionDraft struct {
	OrderID string   `json:"order_id"`
	Reason  string   `json:"reason,omitempty"`
	Reasons []string `json:"reasons,omitempty"`
}

// SuggestedAction 是后端向前端下发的独立交互按钮/表单建议(transfer_human / create_ticket / refund_form / select_order)。
type SuggestedAction struct {
	Type        string             `json:"type"`
	Draft       *ActionDraft       `json:"draft,omitempty"`
	RefundDraft *RefundActionDraft `json:"refund_draft,omitempty"`
	Orders      []OrderSummary     `json:"orders,omitempty"`
}

// ActionsFrame 是扩展帧,向前端下发独立按钮/表单建议,不入库。
type ActionsFrame struct {
	Actions []SuggestedAction `json:"actions"`
}

// TicketPreview 是建工单预览卡片展示的待确认工单信息。
type TicketPreview struct {
	TicketType  string `json:"ticket_type"`
	Description string `json:"description"`
}

// InterruptPayload 是图执行暂停时的中断载荷(订单选择器 select_order / 工单确认 confirm_ticket)。
type InterruptPayload struct {
	Kind           string         `json:"kind"`
	InterruptID    string         `json:"interrupt_id,omitempty"`
	ConversationID int64          `json:"conversation_id"`
	Orders         []OrderSummary `json:"orders,omitempty"`
	Preview        *TicketPreview `json:"preview,omitempty"`
}

// InterruptFrame 是扩展帧,在图触发中断暂停时发送给前端渲染交互卡片(此时不发 done 帧)。
type InterruptFrame struct {
	Interrupt InterruptPayload `json:"interrupt"`
}

// CreateTicketRequest 是 POST /api/actions/create-ticket 的请求体。
type CreateTicketRequest struct {
	UserID         string `json:"user_id"`
	ConversationID int64  `json:"conversation_id"`
	Description    string `json:"description"`
	TicketType     string `json:"ticket_type"`
}

// CreateTicketResponse 是 POST /api/actions/create-ticket 的响应体。
type CreateTicketResponse struct {
	TicketNo       string `json:"ticket_no"`
	Status         string `json:"status"`
	TicketType     string `json:"ticket_type"`
	ConversationID int64  `json:"conversation_id"`
	Message        string `json:"message"`
}

// CreateRefundRequest 是 POST /api/actions/create-refund 的请求体。
type CreateRefundRequest struct {
	UserID         string `json:"user_id"`
	ConversationID int64  `json:"conversation_id"`
	OrderID        string `json:"order_id"`
	Reason         string `json:"reason"`
}

// CreateRefundResponse 是 POST /api/actions/create-refund 的响应体。
type CreateRefundResponse struct {
	TicketNo       string `json:"ticket_no"`
	Status         string `json:"status"`
	TicketType     string `json:"ticket_type"`
	ConversationID int64  `json:"conversation_id"`
	OrderID        string `json:"order_id"`
	Reason         string `json:"reason"`
	Message        string `json:"message"`
}

// ResumeRequest 是 POST /api/actions/resume 的请求体(订单选择器传 order_id;工单预览卡传 confirmed)。
type ResumeRequest struct {
	UserID         string `json:"user_id"`
	ConversationID int64  `json:"conversation_id"`
	OrderID        string `json:"order_id,omitempty"`
	Confirmed      *bool  `json:"confirmed,omitempty"`
	InterruptID    string `json:"interrupt_id,omitempty"`
}

type ToolStatus struct {
	Name       string `json:"name"`
	ToolCallID string `json:"tool_call_id"`
	Status     string `json:"status"` // running / ok / error / skipped
	ElapsedMs  int64  `json:"elapsed_ms,omitempty"`
	Message    string `json:"message,omitempty"` // error / skipped 的原因
}

// ErrorBody 是 OpenAI 风格的错误体:{"error":{"message":…,"type":…,"code":…}}。
type ErrorBody struct {
	Error ErrorObject `json:"error"`
}

type ErrorObject struct {
	Message string `json:"message"`
	Type    string `json:"type"` // invalid_request_error | upstream_error | database_error | not_found
	Code    string `json:"code,omitempty"`
}

const (
	ErrorTypeInvalidRequest = "invalid_request_error"
	ErrorTypeUpstream       = "upstream_error"
	ErrorTypeDatabase       = "database_error"
	ErrorTypeNotFound       = "not_found"
	ErrorTypeInternal       = "internal_error"
)

// AgentResponse 是 POST /api/agent 的非流式响应:一次看完整工作流轨迹与最终回答。
type AgentResponse struct {
	ConversationID   int64             `json:"conversation_id"`
	ResolvedQuery    string            `json:"resolved_query,omitempty"`
	Intent           string            `json:"intent,omitempty"`
	Route            string            `json:"route,omitempty"`
	Steps            int               `json:"steps"`
	Preamble         string            `json:"preamble,omitempty"` // 首步调工具前说的前置说明
	Answer           string            `json:"answer"`
	ToolCalls        []AgentToolCall   `json:"tool_calls"`
	ToolResults      []AgentToolResult `json:"tool_results"`
	Citations        []Citation        `json:"citations,omitempty"`
	SuggestedActions []SuggestedAction `json:"suggested_actions,omitempty"`
	Interrupt        *InterruptPayload `json:"interrupt,omitempty"`
	Trace            map[string]any    `json:"trace,omitempty"`
	Usage            *Usage            `json:"usage,omitempty"`
}

type AgentToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type AgentToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	Status     string `json:"status"` // ok / error / skipped
	Result     string `json:"result,omitempty"`
	Error      string `json:"error,omitempty"`
	ElapsedMs  int64  `json:"elapsed_ms"`
}
