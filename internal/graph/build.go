package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// Observability 抽象 ch09 可观测追踪器(*observability.Tracker 天然满足),未配置时可为 nil。
type Observability interface {
	Enabled() bool
	Handler() callbacks.Handler
	StartTurnTrace(ctx context.Context, name string, convID int64, userID, input string) (context.Context, string)
	TagIntent(ctx context.Context, intent string, confidence float64, route string)
	FinishTrace(ctx context.Context, traceID, intent string, confidence float64, route, output string)
}

// 图骨架节点常量(单一来源,边与条件分支共用)。
const (
	NodeResolveReference  = "resolve_reference"
	NodeClassifyIntent    = "classify_intent"
	NodeRetrieveKnowledge = "retrieve_knowledge"
	NodeConfidenceCheck   = "confidence_check"
	NodeFetchOrder        = "fetch_order"
	NodeRetrievePolicy    = "retrieve_policy"
	NodeMainAgent         = "main_agent"
	NodeAgentTools        = "agent_tools"
	NodeFinalAnswer       = "final_answer"
	NodeComplaintReply    = "complaint_reply"
	NodeScriptReply       = "script_reply"
	NodeFallbackReply     = "fallback_reply"
	NodeLog               = "log"
)

var (
	ErrNoPendingInterrupt  = errors.New("当前会话没有待续跑的中断步骤")
	ErrInterruptForbidden  = errors.New("无权续跑该会话的中断步骤")
	ErrConversationBusy    = errors.New("当前会话正在处理上一条请求，请稍候再试")
	ErrResumeShapeMismatch = errors.New("续跑载荷与当前待确认的中断类型不匹配")
)

const cleanupTimeout = 3 * time.Second

type checkpointDeleter interface {
	Delete(ctx context.Context, checkPointID string) error
}

// HistoryLoader 用于老会话无 state:conv:<id> checkpoint 时从 MySQL messages 表冷启动重建对话历史。
type HistoryLoader interface {
	ListDialogMessages(ctx context.Context, conversationID int64) ([]*store.Message, error)
}

// Deps 是编排图运行所需的全部外部依赖。
type Deps struct {
	PlainModel      StreamModel
	ToolModel       StreamModel
	ToolBinder      ToolCallingBinder   // 可选(ch08): 支持每步按最新工具清单动态 WithTools
	Registry        *toolsRegistryAlias // 可选(ch08): 统一工具注册中心(内置 + MCP 现问现拿)
	ToolEngine      *toolsEngineAlias   // 可选(ch08): 统一六步执行引擎
	Coref           CorefResolver
	Classifier      IntentClassifier
	Expander        QueryExpander
	Knowledge       KnowledgeSearcher
	Policy          PolicySearcher
	Executor        *toolsExecutorAlias
	Recorder        MessageRecorder
	HistoryLoader   HistoryLoader
	CheckpointStore compose.CheckPointStore
	ContextManager  *session.ContextManager
	Observability   Observability // 可选(ch09): Langfuse Eino 回调与意图元数据回写
}

// Options 控制图骨架的可调参数。
type Options struct {
	ShopName      string
	AgentName     string
	MaxAgentSteps int
	WindowBudget  int                   // ch07: 动态倒推的滑窗总预算;<=0 时退回默认 20000
	Layer2Options session.Layer2Options // ch07: 层 2 规则压缩参数
}

// Engine 持有编译好的 Eino Runnable[*TurnInput, *TurnOutput],并发安全;
// 按 conversation_id 防止同一会话并发 Run/Resume 造成重复落库或互相误删断点。
type Engine struct {
	runnable      compose.Runnable[*TurnInput, *TurnOutput]
	checkpoint    compose.CheckPointStore
	historyLoader HistoryLoader
	ctxMgr        *session.ContextManager
	obs           Observability

	mu         sync.Mutex
	activeConv map[int64]struct{}
}

// Build 组装并编译 Eino Workflow + ReAct 混合架构状态图(ch08: 9 类意图 → 5 出口 + 退款确定性子流程 + 工具确认流)。
func Build(ctx context.Context, d Deps, opts Options) (*Engine, error) {
	if d.PlainModel == nil || d.ToolModel == nil {
		return nil, fmt.Errorf("构建图失败: PlainModel 与 ToolModel 均不能为空")
	}
	if opts.MaxAgentSteps <= 0 {
		opts.MaxAgentSteps = 6
	}
	if opts.WindowBudget <= 0 && d.ContextManager != nil && d.ContextManager.Budget().WindowBudget > 0 {
		opts.WindowBudget = d.ContextManager.Budget().WindowBudget
	}
	if opts.WindowBudget <= 0 {
		opts.WindowBudget = 20000
	}
	if opts.Layer2Options.ReplyMaxChars <= 0 && d.ContextManager != nil {
		opts.Layer2Options = d.ContextManager.Layer2Options()
	}
	if opts.Layer2Options.ReplyMaxChars <= 0 {
		opts.Layer2Options = session.DefaultLayer2Options()
	}
	rt := &nodeRuntime{
		plainModel: d.PlainModel,
		toolModel:  d.ToolModel,
		toolBinder: d.ToolBinder,
		registry:   d.Registry,
		toolEngine: d.ToolEngine,
		coref:      d.Coref,
		classifier: d.Classifier,
		expander:   d.Expander,
		knowledge:  d.Knowledge,
		policy:     d.Policy,
		executor:   d.Executor,
		recorder:   d.Recorder,
		checkpoint: d.CheckpointStore,
		obs:        d.Observability,
		opts:       opts,
	}

	g := compose.NewGraph[*TurnInput, *TurnOutput](
		compose.WithGenLocalState(func(_ context.Context) *ConversationState {
			return &ConversationState{Trace: map[string]any{}}
		}),
	)

	if err := registerGraphNodes(g, rt); err != nil {
		return nil, err
	}
	if err := wireGraphEdges(g, opts.MaxAgentSteps); err != nil {
		return nil, err
	}

	compileOpts := []compose.GraphCompileOption{
		compose.WithGraphName("eihelp_workflow"),
		compose.WithMaxRunSteps(opts.MaxAgentSteps*2 + 14),
	}
	if d.CheckpointStore != nil {
		compileOpts = append(compileOpts, compose.WithCheckPointStore(d.CheckpointStore))
	}
	runnable, err := g.Compile(ctx, compileOpts...)
	if err != nil {
		return nil, fmt.Errorf("编译 Eino 图失败: %w", err)
	}
	return &Engine{
		runnable:      runnable,
		checkpoint:    d.CheckpointStore,
		historyLoader: d.HistoryLoader,
		ctxMgr:        d.ContextManager,
		obs:           d.Observability,
		activeConv:    make(map[int64]struct{}),
	}, nil
}

func registerGraphNodes(g *compose.Graph[*TurnInput, *TurnOutput], rt *nodeRuntime) error {
	msgReducerOpt := compose.WithStatePostHandler(addMessagesPostHandler)
	if err := g.AddLambdaNode(NodeResolveReference, compose.InvokableLambda(rt.resolveReference), msgReducerOpt, compose.WithNodeName(NodeResolveReference)); err != nil {
		return err
	}
	for _, item := range []struct {
		key         string
		fn          func(context.Context, *TurnSignal) (*TurnSignal, error)
		withReducer bool
	}{
		{NodeClassifyIntent, rt.classifyIntent, false},
		{NodeRetrieveKnowledge, rt.retrieveKnowledge, false},
		{NodeConfidenceCheck, rt.confidenceCheck, false},
		{NodeFetchOrder, rt.fetchOrder, false},
		{NodeRetrievePolicy, rt.retrievePolicy, false},
		{NodeMainAgent, rt.mainAgent, true},
		{NodeAgentTools, rt.agentTools, true},
		{NodeFinalAnswer, rt.finalAnswer, true},
		{NodeComplaintReply, rt.complaintReply, true},
		{NodeScriptReply, rt.scriptReply, true},
		{NodeFallbackReply, rt.fallbackReply, true},
	} {
		opts := []compose.GraphAddNodeOpt{compose.WithNodeName(item.key)}
		if item.withReducer {
			opts = append(opts, msgReducerOpt)
		}
		if err := g.AddLambdaNode(item.key, compose.InvokableLambda(item.fn), opts...); err != nil {
			return fmt.Errorf("注册节点 %s: %w", item.key, err)
		}
	}
	return g.AddLambdaNode(NodeLog, compose.InvokableLambda(rt.logNode), compose.WithNodeName(NodeLog))
}

func wireGraphEdges(g *compose.Graph[*TurnInput, *TurnOutput], maxAgentSteps int) error {
	for _, e := range [][2]string{
		{compose.START, NodeResolveReference},
		{NodeResolveReference, NodeClassifyIntent},
		{NodeFetchOrder, NodeRetrievePolicy},
		{NodeRetrievePolicy, NodeMainAgent},
		{NodeRetrieveKnowledge, NodeConfidenceCheck},
		{NodeAgentTools, NodeMainAgent},
		{NodeFinalAnswer, NodeLog},
		{NodeComplaintReply, NodeLog},
		{NodeScriptReply, NodeLog},
		{NodeFallbackReply, NodeLog},
		{NodeLog, compose.END},
	} {
		if err := g.AddEdge(e[0], e[1]); err != nil {
			return err
		}
	}

	intentBranch := compose.NewGraphBranch(func(ctx context.Context, _ *TurnSignal) (string, error) {
		var route string
		if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
			route = s.Route
			return nil
		}); err != nil {
			return "", err
		}
		switch route {
		case RouteKnowledge:
			return NodeRetrieveKnowledge, nil
		case RouteRefundFlow:
			return NodeFetchOrder, nil
		case RouteComplaint:
			return NodeComplaintReply, nil
		case RouteScriptReply:
			return NodeScriptReply, nil
		default:
			return NodeMainAgent, nil
		}
	}, map[string]bool{
		NodeRetrieveKnowledge: true,
		NodeFetchOrder:        true,
		NodeMainAgent:         true,
		NodeComplaintReply:    true,
		NodeScriptReply:       true,
	})
	if err := g.AddBranch(NodeClassifyIntent, intentBranch); err != nil {
		return err
	}

	confidenceBranch := compose.NewGraphBranch(func(ctx context.Context, _ *TurnSignal) (string, error) {
		var strong bool
		if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
			strong = s.EvidenceStrong
			return nil
		}); err != nil {
			return "", err
		}
		if strong {
			return NodeMainAgent, nil
		}
		return NodeFallbackReply, nil
	}, map[string]bool{
		NodeMainAgent:     true,
		NodeFallbackReply: true,
	})
	if err := g.AddBranch(NodeConfidenceCheck, confidenceBranch); err != nil {
		return err
	}

	reactBranch := compose.NewGraphBranch(func(ctx context.Context, _ *TurnSignal) (string, error) {
		var hasTools, aborted bool
		var steps int
		if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
			aborted = s.Aborted
			steps = s.Steps
			if len(s.Messages) > 0 {
				last := s.Messages[len(s.Messages)-1]
				hasTools = last != nil && len(last.ToolCalls) > 0
			}
			return nil
		}); err != nil {
			return "", err
		}
		if aborted || !hasTools {
			return NodeLog, nil
		}
		if steps >= maxAgentSteps {
			return NodeFinalAnswer, nil
		}
		return NodeAgentTools, nil
	}, map[string]bool{
		NodeAgentTools:  true,
		NodeFinalAnswer: true,
		NodeLog:         true,
	})
	return g.AddBranch(NodeMainAgent, reactBranch)
}

func einoCheckpointKey(convID int64) string {
	return fmt.Sprintf("eino:conv:%d", convID)
}

func pendingInterruptKey(convID int64) string {
	return fmt.Sprintf("pending:conv:%d", convID)
}

func stateHistoryKey(convID int64) string {
	return fmt.Sprintf("state:conv:%d", convID)
}

func (e *Engine) loadFullHistory(ctx context.Context, convID, excludeUserMsgID int64) []*schema.Message {
	if convID <= 0 {
		return nil
	}
	if e.checkpoint != nil {
		if raw, ok, err := e.checkpoint.Get(ctx, stateHistoryKey(convID)); err == nil && ok && len(raw) > 0 {
			var msgs []*schema.Message
			if uerr := json.Unmarshal(raw, &msgs); uerr == nil {
				return msgs
			} else {
				slog.Warn("反序列化跨轮状态历史失败,回退从 DB 重建", "conv", convID, "err", uerr)
			}
		} else if err != nil {
			slog.Warn("读取跨轮状态 checkpoint 失败,回退从 DB 重建", "conv", convID, "err", err)
		}
	}
	if e.historyLoader != nil {
		rows, err := e.historyLoader.ListDialogMessages(ctx, convID)
		if err != nil {
			slog.Warn("从 DB 冷启动重建对话历史失败", "conv", convID, "err", err)
			return nil
		}
		return reconstructMessagesFromRows(rows, excludeUserMsgID)
	}
	return nil
}

func (e *Engine) tryAcquireConv(convID int64) bool {
	if convID <= 0 {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, busy := e.activeConv[convID]; busy {
		return false
	}
	e.activeConv[convID] = struct{}{}
	return true
}

func (e *Engine) releaseConv(convID int64) {
	if convID <= 0 {
		return
	}
	e.mu.Lock()
	delete(e.activeConv, convID)
	e.mu.Unlock()
}

// AcquireConversation 尝试独占会话并发锁(供上层在落库用户消息前先拦 409,避免留下孤儿消息);
// 成功时返回必须调用一次的 release 函数。
func (e *Engine) AcquireConversation(convID int64) (func(), bool) {
	if !e.tryAcquireConv(convID) {
		return nil, false
	}
	var once sync.Once
	return func() {
		once.Do(func() { e.releaseConv(convID) })
	}, true
}

// Run 执行一轮完整图编排;若节点触发 StatefulInterrupt(如缺订单号弹选择器),
// 持久化 pending 元数据并返回带 Interrupt 的 TurnOutput(不视作错误)。
func (e *Engine) Run(ctx context.Context, in *TurnInput, cb TurnCallbacks) (*TurnOutput, error) {
	if in == nil {
		return nil, errors.New("TurnInput 不能为空")
	}
	release, ok := e.AcquireConversation(in.ConversationID)
	if !ok {
		return nil, ErrConversationBusy
	}
	defer release()
	return e.runLocked(ctx, in, cb)
}

// RunWithAcquiredLock 在调用方已先通过 AcquireConversation 持有会话锁的情况下执行一轮图编排。
func (e *Engine) RunWithAcquiredLock(ctx context.Context, in *TurnInput, cb TurnCallbacks) (*TurnOutput, error) {
	if in == nil {
		return nil, errors.New("TurnInput 不能为空")
	}
	return e.runLocked(ctx, in, cb)
}

func (e *Engine) runLocked(ctx context.Context, in *TurnInput, cb TurnCallbacks) (*TurnOutput, error) {
	ctx = WithTurnCallbacks(ctx, cb)
	runInput := *in
	if runInput.FullHistory == nil && runInput.UserMsgID > 0 && runInput.ConversationID > 0 {
		runInput.FullHistory = e.loadFullHistory(ctx, runInput.ConversationID, runInput.UserMsgID)
	}
	var invokeOpts []compose.Option
	var traceID string
	if e.obs != nil && e.obs.Enabled() {
		ctx, traceID = e.obs.StartTurnTrace(ctx, "chat_turn", runInput.ConversationID, runInput.UserID, runInput.RawQuery)
		if h := e.obs.Handler(); h != nil {
			invokeOpts = append(invokeOpts, compose.WithCallbacks(h))
		}
	}
	if e.checkpoint != nil && runInput.ConversationID > 0 {
		// 新一轮消息开始时主动清理上一轮遗留的 pending 与 Eino 断点,避免旧检查点孤立残留。
		e.clearPending(ctx, runInput.ConversationID, true, "")
		invokeOpts = append(invokeOpts,
			compose.WithCheckPointID(einoCheckpointKey(runInput.ConversationID)),
			compose.WithForceNewRun(),
		)
	}
	out, err := e.runnable.Invoke(ctx, &runInput, invokeOpts...)
	if err != nil {
		if payload, ok := extractInterruptPayload(err, runInput.ConversationID); ok {
			if saveErr := e.savePending(ctx, runInput.ConversationID, strings.TrimSpace(runInput.UserID), payload); saveErr != nil {
				return nil, saveErr
			}
			return &TurnOutput{
				ConversationID: runInput.ConversationID,
				Interrupt:      payload,
			}, nil
		}
		return nil, err
	}
	if e.obs != nil && e.obs.Enabled() && traceID != "" && out != nil {
		e.obs.FinishTrace(ctx, traceID, out.Intent, out.IntentConfidence, out.Route, out.Answer)
	}
	if e.checkpoint != nil && runInput.ConversationID > 0 {
		e.clearPending(ctx, runInput.ConversationID, true, "")
	}
	if e.ctxMgr != nil && out != nil && !out.Aborted && out.Interrupt == nil && runInput.ConversationID > 0 {
		e.ctxMgr.SettleTurn(ctx, runInput.ConversationID, out.FullMessages)
	}
	return out, nil
}

// Resume 从 MySQL graph_checkpoints 续跑暂停中的会话(兼容 ch06 订单选择器回填 order_id)。
func (e *Engine) Resume(ctx context.Context, convID int64, userID, orderID, overrideInterruptID string, cb TurnCallbacks) (*TurnOutput, error) {
	return e.ResumeWithInput(ctx, convID, userID, ResumeInput{OrderID: orderID}, overrideInterruptID, cb)
}

// ResumeWithInput 从 MySQL graph_checkpoints 续跑暂停中的会话(同时支持订单选择器回填 order_id 与工单预览确认 confirmed)。
// 严格执行 fail-closed 归属校验、interrupt_id 一致性校验与载荷形状守卫。
func (e *Engine) ResumeWithInput(ctx context.Context, convID int64, userID string, in ResumeInput, overrideInterruptID string, cb TurnCallbacks) (*TurnOutput, error) {
	if e.checkpoint == nil {
		return nil, ErrNoPendingInterrupt
	}
	if !e.tryAcquireConv(convID) {
		return nil, ErrConversationBusy
	}
	defer e.releaseConv(convID)

	pending, ok, err := e.loadPending(ctx, convID)
	if err != nil {
		return nil, fmt.Errorf("读取中断断点失败: %w", err)
	}
	if !ok || pending == nil || pending.InterruptID == "" {
		return nil, ErrNoPendingInterrupt
	}
	uid := strings.TrimSpace(userID)
	if uid == "" || strings.TrimSpace(pending.UserID) == "" || strings.TrimSpace(pending.UserID) != uid {
		return nil, ErrInterruptForbidden
	}
	if override := strings.TrimSpace(overrideInterruptID); override != "" && override != pending.InterruptID {
		return nil, ErrNoPendingInterrupt
	}

	var resumeData any
	isOneShotConfirm := false
	switch pending.Kind {
	case InterruptKindConfirmTicket:
		// H3: 严格形状守卫——confirm_ticket 只接受 confirmed 且不得混传 order_id,错配直接 400 且保留原断点。
		if in.Confirmed == nil || strings.TrimSpace(in.OrderID) != "" {
			return nil, ErrResumeShapeMismatch
		}
		isOneShotConfirm = true
		resumeData = TicketConfirmResume{Confirmed: *in.Confirmed}
	default:
		// select_order 只接受 order_id 且不得混传 confirmed,错配直接 400 且保留原断点。
		oid := strings.TrimSpace(in.OrderID)
		if oid == "" || in.Confirmed != nil {
			return nil, ErrResumeShapeMismatch
		}
		resumeData = oid
	}

	// H2: confirm_ticket 是一次性写操作确认断点——在唤醒图执行 create_ticket 之前先消费 pending:conv:<id>,
	// 避免落单后若下游 LLM 失败/客户端断连导致同一断点被重放、产生重复工单。
	if isOneShotConfirm {
		e.clearPending(ctx, convID, false, pending.InterruptID)
	}

	resumeCtx := compose.ResumeWithData(WithTurnCallbacks(ctx, cb), pending.InterruptID, resumeData)
	resumeOpts := []compose.Option{compose.WithCheckPointID(einoCheckpointKey(convID))}
	var traceID string
	if e.obs != nil && e.obs.Enabled() {
		resumeCtx, traceID = e.obs.StartTurnTrace(resumeCtx, "resume_turn", convID, uid, pending.Kind)
		if h := e.obs.Handler(); h != nil {
			resumeOpts = append(resumeOpts, compose.WithCallbacks(h))
		}
	}
	out, err := e.runnable.Invoke(resumeCtx, nil, resumeOpts...)
	if err != nil {
		if payload, ok := extractInterruptPayload(err, convID); ok {
			if saveErr := e.savePending(ctx, convID, uid, payload); saveErr != nil {
				return nil, saveErr
			}
			return &TurnOutput{
				ConversationID: convID,
				Interrupt:      payload,
			}, nil
		}
		if isOneShotConfirm {
			e.clearPending(ctx, convID, true, "")
		}
		return nil, err
	}
	if e.obs != nil && e.obs.Enabled() && traceID != "" && out != nil {
		e.obs.FinishTrace(resumeCtx, traceID, out.Intent, out.IntentConfidence, out.Route, out.Answer)
	}
	e.clearPending(ctx, convID, true, pending.InterruptID)
	if e.ctxMgr != nil && out != nil && !out.Aborted && out.Interrupt == nil && convID > 0 {
		e.ctxMgr.SettleTurn(ctx, convID, out.FullMessages)
	}
	return out, nil
}

func extractInterruptPayload(err error, convID int64) (*InterruptPayload, bool) {
	info, ok := compose.ExtractInterruptInfo(err)
	if !ok || info == nil || len(info.InterruptContexts) == 0 {
		return nil, false
	}
	ic := info.InterruptContexts[0]
	var payload InterruptPayload
	switch v := ic.Info.(type) {
	case *InterruptPayload:
		if v != nil {
			payload = *v
		}
	case InterruptPayload:
		payload = v
	default:
		payload.Kind = InterruptKindSelectOrder
	}
	payload.InterruptID = ic.ID
	if payload.ConversationID == 0 {
		payload.ConversationID = convID
	}
	return &payload, true
}

func (e *Engine) savePending(ctx context.Context, convID int64, userID string, payload *InterruptPayload) error {
	if e.checkpoint == nil || convID <= 0 || payload == nil {
		return nil
	}
	meta := PendingInterrupt{
		InterruptID:    payload.InterruptID,
		Kind:           payload.Kind,
		UserID:         userID,
		ConversationID: convID,
		UpdatedAt:      time.Now(),
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("序列化 pending interrupt 失败: %w", err)
	}
	if err := e.checkpoint.Set(ctx, pendingInterruptKey(convID), raw); err != nil {
		return fmt.Errorf("%w: 写入 pending interrupt 失败: %w", store.ErrDB, err)
	}
	return nil
}

func (e *Engine) loadPending(ctx context.Context, convID int64) (*PendingInterrupt, bool, error) {
	if e.checkpoint == nil || convID <= 0 {
		return nil, false, nil
	}
	raw, ok, err := e.checkpoint.Get(ctx, pendingInterruptKey(convID))
	if err != nil || !ok || len(raw) == 0 {
		return nil, false, err
	}
	var p PendingInterrupt
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, false, err
	}
	return &p, true, nil
}

func (e *Engine) clearPending(ctx context.Context, convID int64, alsoEino bool, expectedInterruptID string) {
	del, ok := e.checkpoint.(checkpointDeleter)
	if !ok || convID <= 0 {
		return
	}
	// 使用脱离请求取消的短超时上下文,确保客户端中途断开时也能把已执行完/废弃的断点清干净。
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	if expectedInterruptID != "" {
		if cur, exists, err := e.loadPending(cleanCtx, convID); err == nil && exists && cur != nil && cur.InterruptID != expectedInterruptID {
			return
		}
	}
	if err := del.Delete(cleanCtx, pendingInterruptKey(convID)); err != nil {
		slog.Warn("清理 pending interrupt 失败", "conversation", convID, "err", err)
	}
	if alsoEino {
		if err := del.Delete(cleanCtx, einoCheckpointKey(convID)); err != nil {
			slog.Warn("清理 eino checkpoint 失败", "conversation", convID, "err", err)
		}
	}
}
