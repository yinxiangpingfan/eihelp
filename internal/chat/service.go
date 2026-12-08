// Package chat 是对话服务的领域编排入口:取会话 → 落库用户消息 → 从 DB 读历史并裁剪 →
// 调用 Eino Workflow+ReAct 图骨架(internal/graph) → 实时转发领域事件。
// 它不认识 HTTP、SSE 或 OpenAI chunk,那些由 api 层翻译;这里只产出领域事件。
package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

var (
	ErrEmptyMessage         = errors.New("message 不能为空")
	ErrEmptyUserID          = errors.New("user_id 不能为空")
	ErrInvalidUserID        = errors.New("user_id 长度不能超过 64")
	ErrEmptyOrderID         = errors.New("order_id 不能为空")
	ErrEmptyResumePayload   = errors.New("order_id 与 confirmed 至少传一个")
	ErrConversationNotFound = errors.New("会话不存在")
	ErrNoPendingInterrupt   = graph.ErrNoPendingInterrupt
	ErrInterruptForbidden   = graph.ErrInterruptForbidden
	ErrConversationBusy     = graph.ErrConversationBusy
	ErrResumeShapeMismatch  = graph.ErrResumeShapeMismatch
)

// EventKind 是一轮对话产出的领域事件类型。
type EventKind int

const (
	EventReasoning  EventKind = iota + 1 // 思考内容增量
	EventContent                         // 正文增量(或确定性节点的固定话术)
	EventToolCall                        // 模型定了要调某个工具(参数已合并完整)
	EventToolStatus                      // 工具执行状态:running / ok / error / skipped
	EventCitations                       // 知识检索通过证据闸后产出的编号来源列表
	EventActions                         // 后端建议给前端的独立交互按钮/卡片(转人工 / 建工单 / 退款表单 / 选单)
	EventInterrupt                       // 图在缺槽位节点暂停(如订单选择器),前端回填后走 /api/actions/resume 续跑
	EventDone                            // 正常结束,Usage/Intent/Route/Steps/Trace 有值,历史已落库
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
	case EventCitations:
		return "EventCitations"
	case EventActions:
		return "EventActions"
	case EventInterrupt:
		return "EventInterrupt"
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

// SuggestedAction 是后端建议前端展示的交互按钮(复用 graph 定义)。
type SuggestedAction = graph.SuggestedAction

// ActionDraft 是建工单按钮的预填草稿(复用 graph 定义)。
type ActionDraft = graph.ActionDraft

// InterruptPayload 是中断暂停载荷(复用 graph 定义)。
type InterruptPayload = graph.InterruptPayload

// Event 是流里的一个事件。
type Event struct {
	Kind           EventKind
	Text           string            // Reasoning / Content
	Usage          *Usage            // Done
	Err            error             // Failed
	ConversationID int64             // Done / ToolStatus / Interrupt
	ToolCall       ToolCallInfo      // ToolCall
	ToolCallID     string            // ToolStatus
	Name           string            // ToolStatus
	Status         string            // ToolStatus: running / ok / error / skipped
	Elapsed        time.Duration     // ToolStatus
	Message        string            // ToolStatus: 错误或跳过原因
	Output         string            // ToolStatus(ok): 工具输出,给 /api/agent 的轨迹用
	Citations      []tools.Citation  // Citations: 知识检索编号来源映射
	Actions        []SuggestedAction // Actions: 建议前端展示的独立按钮/表单卡片
	Interrupt      *InterruptPayload // Interrupt: 中断暂停载荷(如订单选择器)
	ResolvedQuery  string            // Done: 指代消解与改写后的完整问题
	Intent         string            // Done: 本轮识别意图
	Route          string            // Done: 本轮分流出口
	Steps          int               // Done: 主力 Agent ReAct 步数
	Answer         string            // Done: 经过 DSML 清理的最终答复文本
	Trace          map[string]any    // Done: 本轮工作流留痕
}

// Usage 是上游返回的 token 用量(所有推理步之和)。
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
	Model           Model
	Templates       *prompt.Templates
	Repo            *store.Repo
	Tools           *tools.Registry
	Executor        *tools.Executor
	ToolEngine      *tools.Engine           // ch08: 统一工具执行引擎(校验/权限/重试/格式化/审计)
	Coref           graph.CorefResolver     // 可选:指代消解 + 口语归一器
	Classifier      graph.IntentClassifier  // 可选:为空时保守归 business 进主力 Agent
	Expander        graph.QueryExpander     // 可选:退款/售后检索侧 Query 扩写器
	Knowledge       graph.KnowledgeSearcher // 可选:商品咨询路强制检索器
	Policy          graph.PolicySearcher    // 可选:退款/售后子流程多路政策检索器
	CheckpointStore compose.CheckPointStore // 可选:MySQL graph_checkpoints 实现
	ContextManager  *session.ContextManager // 可选:ch07 三层上下文预算与后台摘要管理器
	Observability   graph.Observability     // 可选:ch09 Langfuse 回调与意图元数据回写
}

// Options 是可调项。
type Options struct {
	ShopName      string
	AgentName     string
	TokenBudget   int // ch01 兜底滑窗预算(仅在未注入 ContextManager 时生效),<=0 取 2000
	HistoryLimit  int // 兼容字段
	MaxAgentSteps int // ReAct 步数硬上限,<=0 取 6
}

// Service 编排一轮对话。无状态(状态都在 DB / Eino LocalState),并发安全。
type Service struct {
	engine *graph.Engine
	tpl    *prompt.Templates
	repo   *store.Repo
	opts   Options
}

// New 装配服务:绑定工具一次,编译 Eino Workflow+ReAct 状态图,之后每轮并发复用。
func New(d Deps, opts Options) (*Service, error) {
	if d.Model == nil || d.Templates == nil || d.Repo == nil || d.Tools == nil {
		return nil, errors.New("chat.New 缺少必填依赖(Model / Templates / Repo / Tools)")
	}
	if opts.TokenBudget <= 0 {
		opts.TokenBudget = 2000
	}
	if opts.HistoryLimit <= 0 {
		opts.HistoryLimit = 100
	}
	if opts.MaxAgentSteps <= 0 {
		opts.MaxAgentSteps = 6
	}
	infos, err := d.Tools.Infos(context.Background())
	if err != nil {
		return nil, fmt.Errorf("读取工具清单: %w", err)
	}
	withTools, err := d.Model.WithTools(infos)
	if err != nil {
		return nil, fmt.Errorf("绑定工具: %w", err)
	}
	windowBudget := opts.TokenBudget
	layer2Opts := session.DefaultLayer2Options()
	if d.ContextManager != nil {
		if b := d.ContextManager.Budget().WindowBudget; b > 0 {
			windowBudget = b
		}
		layer2Opts = d.ContextManager.Layer2Options()
	}
	engine, err := graph.Build(context.Background(), graph.Deps{
		PlainModel:      d.Model,
		ToolModel:       withTools,
		ToolBinder:      d.Model,
		Registry:        d.Tools,
		ToolEngine:      d.ToolEngine,
		Coref:           d.Coref,
		Classifier:      d.Classifier,
		Expander:        d.Expander,
		Knowledge:       d.Knowledge,
		Policy:          d.Policy,
		Executor:        d.Executor,
		Recorder:        d.Repo,
		HistoryLoader:   d.Repo,
		CheckpointStore: d.CheckpointStore,
		ContextManager:  d.ContextManager,
		Observability:   d.Observability,
	}, graph.Options{
		ShopName:      opts.ShopName,
		AgentName:     opts.AgentName,
		MaxAgentSteps: opts.MaxAgentSteps,
		WindowBudget:  windowBudget,
		Layer2Options: layer2Opts,
	})
	if err != nil {
		return nil, fmt.Errorf("构建工作流图: %w", err)
	}
	return &Service{engine: engine, tpl: d.Templates, repo: d.Repo, opts: opts}, nil
}

// Stream 处理一轮对话。conversationID 为 0 时新建会话;返回会话 id 和事件通道,通道关闭即本轮结束。
// 只有调用前就能发现的错误(空消息 / 空 user_id / 会话不存在)走返回值,其余都以 EventFailed 出现。
func (s *Service) Stream(ctx context.Context, userID string, conversationID int64, message string) (int64, <-chan Event, error) {
	if strings.TrimSpace(message) == "" {
		return 0, nil, ErrEmptyMessage
	}
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return 0, nil, ErrEmptyUserID
	}
	if len(uid) > 64 {
		return 0, nil, ErrInvalidUserID
	}
	var conv *store.Conversation
	var err error
	if conversationID == 0 {
		conv, err = s.repo.CreateConversation(ctx, uid)
	} else {
		conv, err = s.repo.GetConversation(ctx, conversationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && strings.TrimSpace(conv.UserID) != uid) {
			return 0, nil, ErrConversationNotFound
		}
	}
	if err != nil {
		return 0, nil, fmt.Errorf("%w: 打开会话: %v", store.ErrDB, err)
	}

	// 在落库用户消息前先拿同会话并发锁,避免 409 冲突请求在 messages 表留下孤儿 user 行。
	release, ok := s.engine.AcquireConversation(conv.ID)
	if !ok {
		return 0, nil, ErrConversationBusy
	}

	events := make(chan Event, 32)
	userRow := &store.Message{ConversationID: conv.ID, Role: store.RoleUser, Content: message}
	if err := s.repo.AppendMessage(ctx, userRow); err != nil {
		release()
		events <- Event{Kind: EventFailed, Err: fmt.Errorf("%w: 落库用户消息: %v", store.ErrDB, err)}
		close(events)
		return conv.ID, events, nil
	}
	sysPrompt, err := s.renderAgentSystemPrompt(ctx)
	if err != nil {
		release()
		events <- Event{Kind: EventFailed, Err: err}
		close(events)
		return conv.ID, events, nil
	}
	var summary string
	var summaryUpto, layer1From int64
	if conv.Summary != nil {
		summary = *conv.Summary
	}
	if conv.SummaryUptoMsgID != nil {
		summaryUpto = *conv.SummaryUptoMsgID
	}
	if conv.Layer1FromMsgID != nil {
		layer1From = *conv.Layer1FromMsgID
	}
	turnIn := &graph.TurnInput{
		ConversationID:   conv.ID,
		UserID:           uid,
		RawQuery:         message,
		UserMsgID:        userRow.ID,
		SystemPrompt:     sysPrompt,
		Summary:          summary,
		SummaryUptoMsgID: summaryUpto,
		Layer1FromMsgID:  layer1From,
	}
	go s.run(ctx, turnIn, release, events)
	return conv.ID, events, nil
}

// Resume 续跑因缺订单号等中断暂停的会话(兼容 ch06 订单选择器点选回填 order_id)。
func (s *Service) Resume(ctx context.Context, userID string, conversationID int64, orderID, interruptID string) (<-chan Event, error) {
	oid := strings.TrimSpace(orderID)
	if oid == "" {
		return nil, ErrEmptyOrderID
	}
	return s.ResumeWithInput(ctx, userID, conversationID, graph.ResumeInput{OrderID: oid}, interruptID)
}

// ResumeWithInput 续跑暂停中的会话:支持订单选择器(OrderID)与建工单确认卡片(Confirmed)。
// 事件流与 Stream 完全同构。
func (s *Service) ResumeWithInput(ctx context.Context, userID string, conversationID int64, in graph.ResumeInput, interruptID string) (<-chan Event, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, ErrEmptyUserID
	}
	if len(uid) > 64 {
		return nil, ErrInvalidUserID
	}
	if conversationID <= 0 {
		return nil, ErrConversationNotFound
	}
	in.OrderID = strings.TrimSpace(in.OrderID)
	if in.OrderID == "" && in.Confirmed == nil {
		return nil, ErrEmptyResumePayload
	}
	conv, err := s.repo.GetConversation(ctx, conversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrConversationNotFound
		}
		return nil, fmt.Errorf("%w: 打开会话: %v", store.ErrDB, err)
	}
	if strings.TrimSpace(conv.UserID) != uid {
		return nil, ErrInterruptForbidden
	}
	events := make(chan Event, 32)
	go s.runResume(ctx, conversationID, uid, in, strings.TrimSpace(interruptID), events)
	return events, nil
}

// renderAgentSystemPrompt 渲染静态人设+红线 System Prompt(不含任何动态历史/摘要/证据,保护前缀缓存)。
func (s *Service) renderAgentSystemPrompt(ctx context.Context) (string, error) {
	msgs, err := s.tpl.Agent.Format(ctx, s.tpl.ChatVars(s.opts.ShopName, s.opts.AgentName, nil))
	if err != nil {
		return "", err
	}
	if len(msgs) > 0 && msgs[0] != nil && msgs[0].Role == schema.System {
		return msgs[0].Content, nil
	}
	return "", nil
}

func (s *Service) run(
	ctx context.Context,
	turnIn *graph.TurnInput,
	release func(),
	events chan<- Event,
) {
	defer release()
	defer close(events)
	conversationID := turnIn.ConversationID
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

	out, err := s.engine.RunWithAcquiredLock(ctx, turnIn, s.callbacks(emit))
	s.finishTurn(ctx, out, err, emit)
}

func (s *Service) runResume(
	ctx context.Context,
	conversationID int64,
	userID string,
	in graph.ResumeInput,
	interruptID string,
	events chan<- Event,
) {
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
	out, err := s.engine.ResumeWithInput(ctx, conversationID, userID, in, interruptID, s.callbacks(emit))
	s.finishTurn(ctx, out, err, emit)
}

func (s *Service) callbacks(emit func(Event) bool) graph.TurnCallbacks {
	return graph.TurnCallbacks{
		OnReasoning: func(text string) bool {
			return emit(Event{Kind: EventReasoning, Text: text})
		},
		OnContent: func(text string) bool {
			return emit(Event{Kind: EventContent, Text: text})
		},
		OnToolCall: func(id, name, arguments string) bool {
			return emit(Event{Kind: EventToolCall, ToolCall: ToolCallInfo{ID: id, Name: name, Arguments: arguments}})
		},
		OnToolStatus: func(ev graph.ToolStatusEvent) bool {
			return emit(Event{
				Kind:       EventToolStatus,
				ToolCallID: ev.ToolCallID,
				Name:       ev.Name,
				Status:     ev.Status,
				Elapsed:    ev.Elapsed,
				Message:    ev.Message,
				Output:     ev.Output,
			})
		},
		OnCitations: func(items []tools.Citation) bool {
			return emit(Event{Kind: EventCitations, Citations: items})
		},
		OnActions: func(items []graph.SuggestedAction) bool {
			return emit(Event{Kind: EventActions, Actions: items})
		},
	}
}

func (s *Service) finishTurn(ctx context.Context, out *graph.TurnOutput, err error, emit func(Event) bool) {
	if err != nil {
		if ctx.Err() == nil {
			emit(Event{Kind: EventFailed, Err: err})
		}
		return
	}
	if out == nil || out.Aborted || ctx.Err() != nil {
		return
	}
	if out.Interrupt != nil {
		emit(Event{
			Kind:           EventInterrupt,
			ConversationID: out.ConversationID,
			Interrupt:      out.Interrupt,
		})
		return
	}
	var usage *Usage
	if out.Usage.TotalTokens > 0 || out.Usage.PromptTokens > 0 || out.Usage.CompletionTokens > 0 {
		u := Usage{
			PromptTokens:     out.Usage.PromptTokens,
			CompletionTokens: out.Usage.CompletionTokens,
			TotalTokens:      out.Usage.TotalTokens,
		}
		usage = &u
	}
	emit(Event{
		Kind:          EventDone,
		Usage:         usage,
		ResolvedQuery: out.ResolvedQuery,
		Intent:        out.Intent,
		Route:         out.Route,
		Steps:         out.Steps,
		Answer:        out.Answer,
		Trace:         out.Trace,
	})
}
