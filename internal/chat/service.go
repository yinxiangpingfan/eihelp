// Package chat 是对话服务:拼消息 → 流式调模型 → 产出领域事件 → 成功后落历史。
// 它不认识 HTTP、SSE 或 OpenAI chunk,那些由 api 层翻译;这里只关心"这一轮怎么回"和"历史怎么记"。
package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
)

// ErrEmptyMessage 表示用户消息为空,调用方应回 400 而不是开流。
var ErrEmptyMessage = errors.New("message 不能为空")

// EventKind 是一轮对话产出的领域事件类型。
type EventKind int

const (
	EventReasoning EventKind = iota + 1 // 思考内容增量(推理模型才有)
	EventContent                        // 正文增量
	EventDone                           // 正常结束,Usage 有值,历史已落库
	EventFailed                         // 失败,Err 有值,这一轮不落历史
)

// Event 是流里的一个事件。
type Event struct {
	Kind  EventKind
	Text  string // Reasoning / Content
	Usage *Usage // Done
	Err   error  // Failed
}

// Usage 是上游返回的 token 用量。
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Model 是对话服务对模型的全部依赖:model.BaseChatModel 的流式子集,方便用假模型测。
type Model interface {
	Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error)
}

// Options 是服务的可调项。
type Options struct {
	ShopName    string // 模板变量 {shop_name}
	AgentName   string // 模板变量 {agent_name}
	TokenBudget int    // 历史裁剪预算(估算 token),<=0 时取 2000
}

// Service 编排一轮对话。无状态,并发安全(状态都在 session.Store 里)。
type Service struct {
	model Model
	tpl   *prompt.Templates
	store *session.Store
	opts  Options
}

func New(m Model, tpl *prompt.Templates, store *session.Store, opts Options) *Service {
	if opts.TokenBudget <= 0 {
		opts.TokenBudget = 2000
	}
	return &Service{model: m, tpl: tpl, store: store, opts: opts}
}

// Stream 处理一轮对话:取出(或创建)会话,裁剪历史,渲染模板,流式调模型。
// 返回会话 id 和事件通道;通道关闭即本轮结束。取消 ctx 会取消上游调用且这一轮不落历史。
// 只有 ErrEmptyMessage 之类调用前就能发现的错误走返回值,其余都以 EventFailed 事件出现。
func (s *Service) Stream(ctx context.Context, sessionID, message string) (string, <-chan Event, error) {
	if strings.TrimSpace(message) == "" {
		return "", nil, ErrEmptyMessage
	}
	sess := s.store.GetOrCreate(sessionID)
	history := append(sess.Messages(), schema.UserMessage(message))
	window := session.TrimHistory(history, s.opts.TokenBudget)

	events := make(chan Event, 16)
	input, err := s.tpl.Chat.Format(ctx, s.tpl.ChatVars(s.opts.ShopName, s.opts.AgentName, window))
	if err != nil {
		events <- Event{Kind: EventFailed, Err: fmt.Errorf("渲染对话模板: %w", err)}
		close(events)
		return sess.ID, events, nil
	}
	go s.run(ctx, sess.ID, message, input, events)
	return sess.ID, events, nil
}

func (s *Service) run(ctx context.Context, sessionID, message string, input []*schema.Message, events chan<- Event) {
	defer close(events)
	emit := func(ev Event) bool {
		select {
		case events <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	fail := func(err error) { emit(Event{Kind: EventFailed, Err: err}) }

	sr, err := s.model.Stream(ctx, input)
	if err != nil {
		fail(fmt.Errorf("上游流式调用: %w", err))
		return
	}
	defer sr.Close()

	var content strings.Builder
	var usage *Usage
	for {
		msg, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fail(fmt.Errorf("上游流式调用: %w", err))
			return
		}
		if msg == nil {
			continue
		}
		if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
			usage = toUsage(msg.ResponseMeta.Usage)
		}
		if msg.ReasoningContent != "" && !emit(Event{Kind: EventReasoning, Text: msg.ReasoningContent}) {
			return
		}
		if msg.Content != "" {
			content.WriteString(msg.Content)
			if !emit(Event{Kind: EventContent, Text: msg.Content}) {
				return
			}
		}
	}

	if ctx.Err() != nil {
		return // 客户端已断开:不落历史,也不再多发事件
	}
	if content.Len() == 0 {
		fail(errors.New("上游返回空内容(推理模型可能把 max_tokens 都花在思考上了)"))
		return
	}
	s.store.Append(sessionID, schema.UserMessage(message), schema.AssistantMessage(content.String(), nil))
	emit(Event{Kind: EventDone, Usage: usage})
}

func toUsage(u *schema.TokenUsage) *Usage {
	out := &Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	return out
}
