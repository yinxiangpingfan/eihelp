// Package chat 是对话服务的编排核心:取会话 → 落库 → 从 DB 读历史并裁剪 → 第一轮(绑工具)流式 →
// 有 tool_calls 就执行、落库、回灌 → 第二轮(不绑工具)流式 → 落库。它不认识 HTTP、SSE 或 OpenAI chunk,
// 那些由 api 层翻译;这里只产出领域事件。
//
// 单轮边界是硬约束:第二轮不绑工具,模型无从再发起工具调用,一轮里工具执行一次就收敛。
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

var (
	ErrEmptyMessage         = errors.New("message 不能为空")
	ErrEmptyUserID          = errors.New("user_id 不能为空")
	ErrConversationNotFound = errors.New("会话不存在")
)

// EventKind 是一轮对话产出的领域事件类型。
type EventKind int

const (
	EventReasoning  EventKind = iota + 1 // 思考内容增量
	EventContent                         // 正文增量(第一轮的前置说明或第二轮的最终回答)
	EventToolCall                        // 模型定了要调某个工具(参数已合并完整)
	EventToolStatus                      // 工具执行状态:running / ok / error / skipped
	EventDone                            // 正常结束,Usage 有值,历史已落库
	EventFailed                          // 失败,Err 有值
)

func (k EventKind) String() string {
	switch k {
	case EventReasoning:
		return "EventReasoning"
	case EventContent:
		return "EventContent"
	case EventToolCall:
		return "EventToolCall"
	case EventToolStatus:
		return "EventToolStatus"
	case EventDone:
		return "EventDone"
	case EventFailed:
		return "EventFailed"
	}
	return fmt.Sprintf("EventKind(%d)", int(k))
}

// ToolCallInfo 是一次完整的工具调用。
type ToolCallInfo struct {
	ID        string
	Name      string
	Arguments string
}

// Event 是流里的一个事件。
type Event struct {
	Kind           EventKind
	Text           string        // Reasoning / Content
	Usage          *Usage        // Done
	Err            error         // Failed
	ConversationID int64         // Done / ToolStatus
	ToolCall       ToolCallInfo  // ToolCall
	ToolCallID     string        // ToolStatus
	Name           string        // ToolStatus
	Status         string        // ToolStatus: running / ok / error / skipped
	Elapsed        time.Duration // ToolStatus
	Message        string        // ToolStatus: 错误或跳过原因
	Output         string        // ToolStatus(ok): 工具输出,给 /api/agent 的轨迹用
}

// Usage 是上游返回的 token 用量(两轮之和)。
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Model 是编排对模型的依赖:流式 + 能绑工具,即 eino 的 ToolCallingChatModel。
type Model interface {
	Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error)
	WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error)
}

// Deps 是编排所需的全部依赖。
type Deps struct {
	Model     Model
	Templates *prompt.Templates
	Repo      *store.Repo
	Tools     *tools.Registry
	Executor  *tools.Executor
}

// Options 是可调项。
type Options struct {
	ShopName     string
	AgentName    string
	TokenBudget  int // 历史裁剪预算(估算 token),<=0 取 2000
	HistoryLimit int // 从 DB 最多读多少条可回放消息,<=0 取 100
}

// Service 编排一轮对话。无状态(状态都在 DB),并发安全。
type Service struct {
	model     Model
	withTools model.ToolCallingChatModel
	tpl       *prompt.Templates
	repo      *store.Repo
	exec      *tools.Executor
	opts      Options
}

// New 装配服务:在这里把工具绑到模型上一次,之后每轮复用。
func New(d Deps, opts Options) (*Service, error) {
	if opts.TokenBudget <= 0 {
		opts.TokenBudget = 2000
	}
	if opts.HistoryLimit <= 0 {
		opts.HistoryLimit = 100
	}
	infos, err := d.Tools.Infos(context.Background())
	if err != nil {
		return nil, fmt.Errorf("读取工具清单: %w", err)
	}
	withTools, err := d.Model.WithTools(infos)
	if err != nil {
		return nil, fmt.Errorf("绑定工具: %w", err)
	}
	return &Service{model: d.Model, withTools: withTools, tpl: d.Templates, repo: d.Repo, exec: d.Executor, opts: opts}, nil
}

// Stream 处理一轮对话。conversationID 为 0 时新建会话;返回会话 id 和事件通道,通道关闭即本轮结束。
// 只有调用前就能发现的错误(空消息 / 空 user_id / 会话不存在)走返回值,其余都以 EventFailed 出现。
// 取消 ctx 会取消上游调用和工具执行;第一轮没跑完就不落 assistant 行。
func (s *Service) Stream(ctx context.Context, userID string, conversationID int64, message string) (int64, <-chan Event, error) {
	if strings.TrimSpace(message) == "" {
		return 0, nil, ErrEmptyMessage
	}
	if strings.TrimSpace(userID) == "" {
		return 0, nil, ErrEmptyUserID
	}
	var conv *store.Conversation
	var err error
	if conversationID == 0 {
		conv, err = s.repo.CreateConversation(ctx, userID)
	} else {
		conv, err = s.repo.GetConversation(ctx, conversationID)
		if errors.Is(err, store.ErrNotFound) {
			return 0, nil, ErrConversationNotFound
		}
	}
	if err != nil {
		return 0, nil, fmt.Errorf("%w: 打开会话: %v", store.ErrDB, err)
	}

	events := make(chan Event, 32)
	if err := s.repo.AppendMessage(ctx, &store.Message{ConversationID: conv.ID, Role: store.RoleUser, Content: message}); err != nil {
		events <- Event{Kind: EventFailed, Err: fmt.Errorf("%w: 落库用户消息: %v", store.ErrDB, err)}
		close(events)
		return conv.ID, events, nil
	}
	input, err := s.buildInput(ctx, conv.ID)
	if err != nil {
		events <- Event{Kind: EventFailed, Err: err}
		close(events)
		return conv.ID, events, nil
	}
	go s.run(ctx, conv.ID, input, events)
	return conv.ID, events, nil
}

// buildInput 从 DB 读可回放的历史(已含刚落库的本轮用户消息),按预算裁剪,渲染 agent 模板。
func (s *Service) buildInput(ctx context.Context, conversationID int64) ([]*schema.Message, error) {
	rows, err := s.repo.ListReplayable(ctx, conversationID, s.opts.HistoryLimit)
	if err != nil {
		return nil, fmt.Errorf("%w: 读取历史: %v", store.ErrDB, err)
	}
	history := make([]*schema.Message, 0, len(rows))
	for _, r := range rows {
		history = append(history, &schema.Message{Role: schema.RoleType(r.Role), Content: r.Content})
	}
	window := session.TrimHistory(history, s.opts.TokenBudget)
	return s.tpl.Agent.Format(ctx, s.tpl.ChatVars(s.opts.ShopName, s.opts.AgentName, window))
}

func (s *Service) run(ctx context.Context, conversationID int64, input []*schema.Message, events chan<- Event) {
	defer close(events)
	emit := func(ev Event) bool {
		if ev.ConversationID == 0 {
			ev.ConversationID = conversationID
		}
		select {
		case events <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	fail := func(err error) { emit(Event{Kind: EventFailed, Err: err}) }

	// ---- 第一轮:绑工具,流式;正文 / 思考边到边转发,tool_calls 分片攒起来合并 ----
	started := time.Now()
	merged, usage1, ok := s.pump(ctx, s.withTools, input, emit)
	if !ok {
		return // 失败事件已发,或消费者已离开
	}
	if merged == nil {
		return
	}
	var toolCallsJSON *string
	if len(merged.ToolCalls) > 0 {
		b, err := json.Marshal(merged.ToolCalls)
		if err != nil {
			fail(fmt.Errorf("序列化 tool_calls: %w", err))
			return
		}
		toolCallsJSON = ptr(string(b))
	}
	if ctx.Err() != nil {
		return
	}
	if err := s.repo.AppendMessage(ctx, &store.Message{ConversationID: conversationID, Role: store.RoleAssistant, Content: merged.Content, ToolCalls: toolCallsJSON}); err != nil {
		fail(fmt.Errorf("%w: 落库助手消息: %v", store.ErrDB, err))
		return
	}
	if len(merged.ToolCalls) == 0 {
		if merged.Content == "" {
			fail(errors.New("上游返回空内容(推理模型可能把 max_tokens 都花在思考上了)"))
			return
		}
		emit(Event{Kind: EventDone, Usage: usage1})
		slog.Info("chat 完成(无工具)", "conversation", conversationID, "elapsed", time.Since(started))
		return
	}

	// ---- 执行工具:先广播"定了哪个工具 / 正在执行",并行跑,再落库、广播结果 ----
	for _, tc := range merged.ToolCalls {
		if !emit(Event{Kind: EventToolCall, ToolCall: ToolCallInfo{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments}}) {
			return
		}
	}
	for _, tc := range merged.ToolCalls {
		if !emit(Event{Kind: EventToolStatus, ToolCallID: tc.ID, Name: tc.Function.Name, Status: "running"}) {
			return
		}
	}
	results := s.exec.Run(tools.WithConversationID(ctx, conversationID), merged.ToolCalls)
	rows := make([]*store.Message, 0, len(results))
	toolMsgs := make([]*schema.Message, 0, len(results))
	for i, res := range results {
		content := res.Output
		switch {
		case res.Skipped != "":
			content = "已跳过: " + res.Skipped
		case !res.OK:
			content = res.Err
		}
		rows = append(rows, &store.Message{ConversationID: conversationID, Role: store.RoleTool, Content: content, ToolCallID: res.ToolCallID})
		toolMsgs = append(toolMsgs, schema.ToolMessage(content, res.ToolCallID, schema.WithToolName(results[i].Name)))
	}
	if ctx.Err() != nil {
		return
	}
	if err := s.repo.AppendMessages(ctx, rows); err != nil {
		fail(fmt.Errorf("%w: 落库工具结果: %v", store.ErrDB, err))
		return
	}
	for _, res := range results {
		ev := Event{Kind: EventToolStatus, ToolCallID: res.ToolCallID, Name: res.Name, Elapsed: res.Elapsed}
		switch {
		case res.Skipped != "":
			ev.Status, ev.Message = "skipped", res.Skipped
		case res.OK:
			ev.Status, ev.Output = "ok", res.Output
		default:
			ev.Status, ev.Message = "error", res.Err
		}
		if !emit(ev) {
			return
		}
		slog.Info("工具执行", "conversation", conversationID, "tool", res.Name, "status", ev.Status, "elapsed", res.Elapsed, "attempts", res.Attempts)
	}

	// ---- 第二轮:不绑工具(单轮边界),回灌后流式出最终回答 ----
	merged.Role = schema.Assistant
	round2 := append(append(append([]*schema.Message{}, input...), merged), toolMsgs...)
	// 注意:第二轮的正文是边到边转发给页面的,漏进来的工具标记要到流结束才能整体清掉(落库的是清过的);
	// 页面端也会做一次同样的清理,详见 api 层的 static/index.html。
	final, usage2, ok := s.pump(ctx, s.model, round2, emit)
	if !ok {
		return
	}
	if final == nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	final.Content = sanitizeContent(final.Content)
	if final.Content == "" && merged.Content == "" {
		fail(errors.New("上游返回空内容"))
		return
	}
	if err := s.repo.AppendMessage(ctx, &store.Message{ConversationID: conversationID, Role: store.RoleAssistant, Content: final.Content}); err != nil {
		fail(fmt.Errorf("%w: 落库最终回答: %v", store.ErrDB, err))
		return
	}
	emit(Event{Kind: EventDone, Usage: addUsage(usage1, usage2)})
	slog.Info("chat 完成", "conversation", conversationID, "tools", len(merged.ToolCalls), "elapsed", time.Since(started))
}

// pump 跑一轮模型流:转发 reasoning / content 事件,攒分片,结束时返回合并后的消息与 usage。
// 第二个返回值为 nil 表示流以失败告终(事件已发)或消费者已离开;ok=false 时调用方直接返回。
func (s *Service) pump(ctx context.Context, m Model, input []*schema.Message, emit func(Event) bool) (*schema.Message, *Usage, bool) {
	sr, err := m.Stream(ctx, input)
	if err != nil {
		emit(Event{Kind: EventFailed, Err: fmt.Errorf("上游流式调用: %w", err)})
		return nil, nil, false
	}
	defer sr.Close()
	var chunks []*schema.Message
	var usage *Usage
	for {
		msg, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() == nil {
				emit(Event{Kind: EventFailed, Err: fmt.Errorf("上游流式调用: %w", err)})
			}
			return nil, nil, false
		}
		if msg == nil {
			continue
		}
		if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
			usage = toUsage(msg.ResponseMeta.Usage)
		}
		if msg.ReasoningContent != "" && !emit(Event{Kind: EventReasoning, Text: msg.ReasoningContent}) {
			return nil, nil, false
		}
		if msg.Content != "" && !emit(Event{Kind: EventContent, Text: msg.Content}) {
			return nil, nil, false
		}
		chunks = append(chunks, msg)
	}
	merged, err := schema.ConcatMessages(chunks)
	if err != nil {
		emit(Event{Kind: EventFailed, Err: fmt.Errorf("合并流式分片: %w", err)})
		return nil, nil, false
	}
	if len(chunks) == 0 {
		merged = &schema.Message{Role: schema.Assistant}
	}
	return merged, usage, true
}

// toolCallMarkup 匹配 DeepSeek 在没绑工具时把工具调用当正文吐出来的内部标记(<｜DSML｜ calls> … </｜DSML｜ calls>),
// 全角半角竖线都认。
var toolCallMarkup = regexp.MustCompile(`(?s)<[｜|]+\s*DSML[｜|]+\s*calls>.*?(?:</[｜|]+\s*DSML[｜|]+\s*calls>|$)`)

// sanitizeContent 去掉漏进正文的工具调用标记;清完为空返回 true,调用方据此决定是否算"空内容"。
func sanitizeContent(s string) string {
	return strings.TrimSpace(toolCallMarkup.ReplaceAllString(s, ""))
}

func toUsage(u *schema.TokenUsage) *Usage {
	out := &Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	return out
}

func addUsage(a, b *Usage) *Usage {
	out := &Usage{}
	for _, u := range []*Usage{a, b} {
		if u != nil {
			out.PromptTokens += u.PromptTokens
			out.CompletionTokens += u.CompletionTokens
			out.TotalTokens += u.TotalTokens
		}
	}
	return out
}

func ptr[T any](v T) *T { return &v }
