package graph

import (
	"context"
	"slices"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

func init() {
	schema.RegisterName[*ConversationState]("eihelp_ch06_conversation_state_v1")
	schema.RegisterName[*TurnSignal]("eihelp_ch06_turn_signal_v1")
	schema.RegisterName[*InterruptPayload]("eihelp_ch06_interrupt_payload_v1")
	schema.RegisterName[*fetchOrderInterruptState]("eihelp_ch06_fetch_order_interrupt_v1")
	schema.RegisterName[*tools.OrderOutput]("eihelp_ch06_order_output_v1")
	schema.RegisterName[tools.OrderItem]("eihelp_ch06_order_item_v1")
	schema.RegisterName[tools.OrderSummary]("eihelp_ch06_order_summary_v1")
	schema.RegisterName[tools.Citation]("eihelp_ch06_citation_v1")
	schema.RegisterName[SuggestedAction]("eihelp_ch06_suggested_action_v1")
	schema.RegisterName[*ActionDraft]("eihelp_ch06_action_draft_v1")
	schema.RegisterName[*RefundActionDraft]("eihelp_ch06_refund_draft_v1")
	schema.RegisterName[*TicketPreview]("eihelp_ch08_ticket_preview_v1")
	schema.RegisterName[TicketConfirmResume]("eihelp_ch08_ticket_confirm_resume_v1")
	schema.RegisterName[*confirmTicketInterruptState]("eihelp_ch08_confirm_ticket_interrupt_v1")
	schema.RegisterName[kb.ConfidenceSignals]("eihelp_ch09_confidence_signals_v1")
	schema.RegisterName[kb.ChunkSnapshot]("eihelp_ch09_chunk_snapshot_v1")
}

// 建议动作类型(下发给前端渲染独立交互卡片/按钮,后端不自动执行写操作)。
const (
	ActionTransferHuman = "transfer_human"
	ActionCreateTicket  = "create_ticket"
	ActionRefundForm    = "refund_form"
	ActionSelectOrder   = "select_order"
)

// 中断类型常量(供前端按 kind 分发渲染)。
const (
	InterruptKindSelectOrder   = "select_order"
	InterruptKindConfirmTicket = "confirm_ticket"
)

// TicketPreview 是建工单确认中断推给前端的预览载荷。
type TicketPreview struct {
	TicketType  string `json:"ticket_type"`
	Description string `json:"description"`
}

// TicketConfirmResume 是建工单确认中断恢复时回传给 agent_tools 的结构化决议。
type TicketConfirmResume struct {
	Confirmed bool `json:"confirmed"`
}

// ResumeInput 是通用中断续跑入参(订单选择器传 OrderID;工单预览卡传 Confirmed)。
type ResumeInput struct {
	OrderID   string
	Confirmed *bool
}

// confirmTicketInterruptState 是 agent_tools 在建工单确认中断时持久化的节点私有状态。
type confirmTicketInterruptState struct {
	UserID      string `json:"user_id"`
	TicketType  string `json:"ticket_type"`
	Description string `json:"description"`
}

// ActionDraft 是建工单按钮的预填草稿。
type ActionDraft struct {
	Description string `json:"description"`
	TicketType  string `json:"ticket_type"`
}

// RefundActionDraft 是退款单表单卡片的预填草稿与固定原因列表。
type RefundActionDraft struct {
	OrderID string   `json:"order_id"`
	Reason  string   `json:"reason,omitempty"`
	Reasons []string `json:"reasons,omitempty"`
}

// SuggestedAction 是后端向前端下发的独立交互建议(按钮 / 退款表单 / 订单列表)。
type SuggestedAction struct {
	Type        string               `json:"type"`
	Draft       *ActionDraft         `json:"draft,omitempty"`
	RefundDraft *RefundActionDraft   `json:"refund_draft,omitempty"`
	Orders      []tools.OrderSummary `json:"orders,omitempty"`
}

// InterruptPayload 是图在 fetch_order / agent_tools 等节点触发中断时向前端推送的暂停载荷。
type InterruptPayload struct {
	Kind           string               `json:"kind"`
	InterruptID    string               `json:"interrupt_id,omitempty"`
	ConversationID int64                `json:"conversation_id"`
	Orders         []tools.OrderSummary `json:"orders,omitempty"`
	Preview        *TicketPreview       `json:"preview,omitempty"`
}

// PendingInterrupt 持久化在 graph_checkpoints(pending:conv:<id>) 下的轻量中断元数据,
// 使 POST /api/actions/resume 只需传 conversation_id + user_id + order_id 即可定位并校验断点。
type PendingInterrupt struct {
	InterruptID    string    `json:"interrupt_id"`
	Kind           string    `json:"kind"`
	UserID         string    `json:"user_id"`
	ConversationID int64     `json:"conversation_id"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// fetchOrderInterruptState 是 fetch_order 节点经 StatefulInterrupt 持久化的节点私有状态。
type fetchOrderInterruptState struct {
	UserID  string `json:"user_id"`
	Attempt int    `json:"attempt"`
}

// Usage 累计本轮所有 ReAct 推理步的 token 用量。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CachedTokens     int `json:"cached_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func (u *Usage) Add(delta *Usage) {
	if delta == nil {
		return
	}
	u.PromptTokens += delta.PromptTokens
	u.CachedTokens += delta.CachedTokens
	u.CompletionTokens += delta.CompletionTokens
	u.TotalTokens += delta.TotalTokens
}

// ToolStatusEvent 描述一次工具执行状态变化(用于实时 SSE 徽章和 /api/agent 轨迹)。
type ToolStatusEvent struct {
	ToolCallID string
	Name       string
	Status     string // running | ok | error | skipped
	Elapsed    time.Duration
	Message    string
	Output     string
}

// TurnCallbacks 允许图内节点在 Invoke 期间向调用方实时发射流式事件(正文/思考/工具/引用/动作)。
// 返回 false 表示下游消费者已取消或离开,节点应尽早停止流式转发。
type TurnCallbacks struct {
	OnReasoning  func(text string) bool
	OnContent    func(text string) bool
	OnToolCall   func(id, name, arguments string) bool
	OnToolStatus func(ev ToolStatusEvent) bool
	OnCitations  func(items []tools.Citation) bool
	OnActions    func(items []SuggestedAction) bool
}

type callbacksCtxKey struct{}

// WithTurnCallbacks 把本轮流式回调挂进 context,供图内节点读取。
func WithTurnCallbacks(ctx context.Context, cb TurnCallbacks) context.Context {
	return context.WithValue(ctx, callbacksCtxKey{}, cb)
}

func callbacksFromContext(ctx context.Context) TurnCallbacks {
	if v, ok := ctx.Value(callbacksCtxKey{}).(TurnCallbacks); ok {
		return v
	}
	return TurnCallbacks{}
}

// TurnInput 是每轮对话进入 Eino 图的输入载荷。
type TurnInput struct {
	ConversationID   int64
	UserID           string
	RawQuery         string
	UserMsgID        int64             // ch07: 本轮用户消息落库后的 MySQL 主键 id,用于挂 db-<id> 锚点
	SystemPrompt     string            // ch07: 静态人设+红线 System Prompt(绝不混入可变摘要/证据)
	Summary          string            // ch07: conversations.summary 投影(最近几段梗概)
	SummaryUptoMsgID int64             // ch07: 摘要覆盖上沿锚点
	Layer1FromMsgID  int64             // ch07: 层 1 原文起点锚点
	FullHistory      []*schema.Message // ch07: 跨轮全量历史(不含本轮新消息,由 checkpoint 或 DB 载入)
	HistoryText      string            // 兼容旧单测:显式传入的历史纯文本
	Messages         []*schema.Message // 兼容旧单测:未提供 FullHistory/UserMsgID 时退回使用
}

// TurnSignal 在图内节点之间传递的轻量令牌。
// NewMessages 由各节点产出,经 Eino WithStatePostHandler 统一归约并入 ConversationState.Messages(等效 add_messages)。
type TurnSignal struct {
	Seq         int               `json:"seq,omitempty"`
	NewMessages []*schema.Message `json:"new_messages,omitempty"`
}

// TurnOutput 是图运行结束(log 节点)或遇中断暂停时返回的本轮结果。
type TurnOutput struct {
	ConversationID   int64
	ResolvedQuery    string
	Intent           string
	IntentConfidence float64
	Route            string
	Answer           string
	Steps            int
	Usage            Usage
	Citations        []tools.Citation
	SuggestedActions []SuggestedAction
	Interrupt        *InterruptPayload
	Trace            map[string]any
	FullMessages     []*schema.Message // ch07: 本轮结束后的完整只进不出历史,供轮末分层结算
	Aborted          bool
}

// ConversationState 是贯穿整条 Eino 图骨架的会话状态(通过 WithGenLocalState 初始化)。
// 注意:
//   - 不可给 Messages / HistoryText 加 json:"-",否则 Eino Interrupt 检查点反序列化时会丢消息历史;
//   - Messages 遵循只进不出纪律:存跨轮完整历史(不含 SystemPrompt 与本轮 turn_ctx),调模型前另拼精简版。
type ConversationState struct {
	ConversationID   int64              `json:"conversation_id"`
	UserID           string             `json:"user_id"`
	RawQuery         string             `json:"raw_query"`
	ResolvedQuery    string             `json:"resolved_query"`
	SystemPrompt     string             `json:"system_prompt,omitempty"`
	Summary          string             `json:"summary,omitempty"`
	SummaryUptoMsgID int64              `json:"summary_upto_msg_id,omitempty"`
	Layer1FromMsgID  int64              `json:"layer1_from_msg_id,omitempty"`
	HistoryText      string             `json:"history_text,omitempty"`
	Messages         []*schema.Message  `json:"messages,omitempty"`
	Intent           string             `json:"intent"`
	IntentConfidence float64            `json:"intent_confidence"`
	Route            string             `json:"route"`
	OrderID          string             `json:"order_id,omitempty"`
	OrderData        *tools.OrderOutput `json:"order_data,omitempty"`
	Evidence           string             `json:"evidence,omitempty"`
	Citations          []tools.Citation   `json:"citations,omitempty"`
	EvidenceStrong     bool               `json:"evidence_strong"`
	EvidenceConfidence float64            `json:"evidence_confidence,omitempty"`
	RetrievedSearched  bool               `json:"retrieved_searched,omitempty"`
	RetrievedSnapshot  []kb.ChunkSnapshot `json:"retrieved_snapshot,omitempty"`
	RetrievalErrored   bool               `json:"retrieval_errored,omitempty"`
	FallbackSource   string             `json:"fallback_source,omitempty"`
	FallbackReason   string             `json:"fallback_reason,omitempty"`
	Answer           string             `json:"answer"`
	SuggestedActions []SuggestedAction  `json:"suggested_actions,omitempty"`
	Steps            int                `json:"steps"`
	TokensUsed       Usage              `json:"tokens_used"`
	Trace            map[string]any     `json:"trace"`
	Aborted          bool               `json:"aborted,omitempty"`
}

// CheckpointSnapshot 是每轮写入 MySQL graph_checkpoints(audit:conv:<id>) 的轻量可审计快照。
type CheckpointSnapshot struct {
	ConversationID   int64             `json:"conversation_id"`
	UserID           string            `json:"user_id"`
	RawQuery         string            `json:"raw_query"`
	ResolvedQuery    string            `json:"resolved_query"`
	Intent           string            `json:"intent"`
	IntentConfidence float64           `json:"intent_confidence"`
	Route            string            `json:"route"`
	OrderID          string            `json:"order_id,omitempty"`
	EvidenceStrong     bool               `json:"evidence_strong"`
	EvidenceConfidence float64            `json:"evidence_confidence,omitempty"`
	RetrievedSearched  bool               `json:"retrieved_searched,omitempty"`
	RetrievedSnapshot  []kb.ChunkSnapshot `json:"retrieved_snapshot,omitempty"`
	Steps              int                `json:"steps"`
	TokensUsed       Usage             `json:"tokens_used"`
	SuggestedActions []SuggestedAction `json:"suggested_actions,omitempty"`
	Trace            map[string]any    `json:"trace"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

func dedupActions(actions []SuggestedAction) []SuggestedAction {
	if len(actions) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(actions))
	out := make([]SuggestedAction, 0, len(actions))
	for _, a := range actions {
		if a.Type == "" || seen[a.Type] {
			continue
		}
		seen[a.Type] = true
		cp := a
		if a.Draft != nil {
			d := *a.Draft
			cp.Draft = &d
		}
		if a.RefundDraft != nil {
			rd := *a.RefundDraft
			rd.Reasons = slices.Clone(a.RefundDraft.Reasons)
			cp.RefundDraft = &rd
		}
		if len(a.Orders) > 0 {
			cp.Orders = slices.Clone(a.Orders)
		}
		out = append(out, cp)
	}
	return out
}
