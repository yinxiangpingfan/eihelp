package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

// main_agent: ReAct 推理步——调模型前按固定顺序现拼精简版上下文(保护前缀缓存、不改 State 完整历史),
// 打 model_ctx 可观测日志,流式调用绑工具模型并把新消息交给 PostHandler 归约并入 State。
func (n *nodeRuntime) mainAgent(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	var msgs []*schema.Message
	var aborted bool
	var convID int64
	var step int
	var summary string
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		aborted = s.Aborted
		if aborted {
			return nil
		}
		convID, step, summary = s.ConversationID, s.Steps, s.Summary
		msgs = assembleAgentMessages(s, n.opts.WindowBudget, n.opts.Layer2Options, false, "")
		return nil
	}); err != nil {
		return nil, err
	}
	if aborted {
		return &TurnSignal{}, nil
	}

	logModelContext(convID, step, summary, msgs)
	cb := callbacksFromContext(ctx)
	activeModel := n.resolveDynamicToolModel(ctx)
	merged, usage, finishReason, streamAborted, err := pumpStream(ctx, activeModel, msgs, cb)
	if err != nil {
		return nil, err
	}
	if streamAborted {
		return &TurnSignal{}, markAborted(ctx)
	}
	merged.Role = schema.Assistant
	if finishReason == "length" {
		slog.Warn("上游回复触发 max_tokens 截断", "conv", convID, "step", step+1)
	}
	if usage != nil {
		slog.Info("agent_step",
			"conv", convID,
			"step", step+1,
			"input", usage.PromptTokens,
			"cache_read", usage.CachedTokens,
			"total", usage.TotalTokens,
			"finish_reason", finishReason,
		)
	}

	if len(merged.ToolCalls) == 0 {
		cleaned := SanitizeContent(merged.Content)
		if cleaned == "" {
			return nil, errors.New("上游返回空内容(推理模型可能把 max_tokens 都花在思考上了)")
		}
		merged.Content = cleaned
		merged.ReasoningContent = ""
	} else {
		for i := range merged.ToolCalls {
			if strings.TrimSpace(merged.ToolCalls[i].ID) == "" {
				merged.ToolCalls[i].ID = fmt.Sprintf("call_auto_s%d_%d", step+1, i+1)
			}
		}
	}

	err = compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.Steps++
		s.TokensUsed.Add(usage)
		if len(merged.ToolCalls) == 0 {
			s.Answer = merged.Content
		}
		return nil
	})
	return &TurnSignal{NewMessages: []*schema.Message{merged}}, err
}

// resolveDynamicToolModel 每步现拉内置 + MCP 工具清单并动态绑定到模型(ch08 现问现拿);
// 未配置动态注册表或绑定失败时回退到启动期绑好的 toolModel,保障老单测与降级路径可用。
func (n *nodeRuntime) resolveDynamicToolModel(ctx context.Context) StreamModel {
	if n.registry == nil || n.toolBinder == nil {
		return n.toolModel
	}
	specs := n.registry.AllSpecs(ctx)
	infos, err := tools.InfosFromSpecs(ctx, specs)
	if err != nil {
		slog.Warn("动态读取工具清单失败,回退静态工具模型", "err", err)
		return n.toolModel
	}
	bound, err := n.toolBinder.WithTools(infos)
	if err != nil {
		slog.Warn("动态绑定工具失败,回退静态工具模型", "err", err)
		return n.toolModel
	}
	return bound
}

// agent_tools: ReAct 行动步——ch08 起一切工具走统一执行引擎;create_ticket 先纯校验,
// 参数齐则节点顶部 StatefulInterrupt 推工单预览卡(resume 重跑安全),参数缺则交引擎按「校验拦下」回灌追问;
// submit_refund 仍拦成前端退款表单(ch06 语义不变)。
func (n *nodeRuntime) agentTools(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	var convID int64
	var userID, rawQuery, lockedOrderID string
	var evidenceStrong bool
	var lastAssistant *schema.Message
	var toolCalls []schema.ToolCall
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		convID, userID, rawQuery, lockedOrderID, evidenceStrong = s.ConversationID, s.UserID, s.RawQuery, s.OrderID, s.EvidenceStrong
		if len(s.Messages) > 0 {
			lastAssistant = s.Messages[len(s.Messages)-1]
			toolCalls = append([]schema.ToolCall(nil), lastAssistant.ToolCalls...)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(toolCalls) == 0 {
		return &TurnSignal{}, nil
	}

	if n.toolEngine != nil && n.registry != nil {
		return n.agentToolsWithEngine(ctx, convID, userID, lockedOrderID, evidenceStrong, lastAssistant, toolCalls)
	}
	return n.agentToolsLegacy(ctx, convID, userID, rawQuery, lockedOrderID, evidenceStrong, lastAssistant, toolCalls)
}

type ticketConfirmDecision struct {
	confirmPos   int          // 选中要触发确认流的首个合法 create_ticket 下标,-1 表示无
	validPosSet  map[int]bool // 同轮中所有参数合法的 create_ticket 下标(用于抑制第 2+ 个重复建单)
	decided      bool         // 是否已通过 resume 拿到用户确认决议
	confirmed    bool         // 用户是否点击确认提交
}

// resolveTicketConfirmInterrupt 在节点顶部执行纯计算检查(零副作用,resume 重跑安全):
// 遍历本轮所有 create_ticket 调用,选出第一个参数合法且反序列化完好的调用触发 StatefulInterrupt;
// 若全部参数缺失/畸形,不弹卡,留给执行引擎按「校验拦下」回灌促模型追问。
func resolveTicketConfirmInterrupt(
	ctx context.Context,
	convID int64,
	userID string,
	toolCalls []schema.ToolCall,
	specs map[string]*tools.ToolSpec,
) (ticketConfirmDecision, error) {
	dec := ticketConfirmDecision{confirmPos: -1, validPosSet: map[int]bool{}}
	tspec := specs["create_ticket"]
	if tspec == nil {
		return dec, nil
	}

	var firstPreview tools.TicketInput
	for pos, tc := range toolCalls {
		if strings.TrimSpace(tc.Function.Name) != "create_ticket" {
			continue
		}
		valErr, schemaErr := tools.ValidateArgs(tspec.Schema, tc.Function.Arguments)
		if valErr != "" || schemaErr != nil {
			continue
		}
		var parsed tools.TicketInput
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &parsed); err != nil {
			continue
		}
		parsed.Description = strings.TrimSpace(parsed.Description)
		parsed.TicketType = strings.TrimSpace(parsed.TicketType)
		if parsed.Description == "" || !isAllowedTicketType(parsed.TicketType) {
			continue
		}
		dec.validPosSet[pos] = true
		if dec.confirmPos < 0 {
			dec.confirmPos = pos
			firstPreview = parsed
		}
	}
	if dec.confirmPos < 0 {
		return dec, nil
	}

	isResume, hasData, confirmRes := compose.GetResumeContext[TicketConfirmResume](ctx)
	if !isResume {
		return dec, compose.StatefulInterrupt(ctx,
			&InterruptPayload{
				Kind:           InterruptKindConfirmTicket,
				ConversationID: convID,
				Preview: &TicketPreview{
					TicketType:  firstPreview.TicketType,
					Description: firstPreview.Description,
				},
			},
			&confirmTicketInterruptState{
				UserID:      userID,
				TicketType:  firstPreview.TicketType,
				Description: firstPreview.Description,
			},
		)
	}
	dec.decided = true
	dec.confirmed = hasData && confirmRes.Confirmed
	return dec, nil
}

func (n *nodeRuntime) agentToolsWithEngine(
	ctx context.Context,
	convID int64,
	userID, lockedOrderID string,
	evidenceStrong bool,
	lastAssistant *schema.Message,
	toolCalls []schema.ToolCall,
) (*TurnSignal, error) {
	specs := tools.SpecMap(n.registry.AllSpecs(ctx))

	// 1. 建工单确认流(纯计算、零副作用):参数齐才 StatefulInterrupt 弹预览卡;resume 重跑幂等安全。
	ticketDec, err := resolveTicketConfirmInterrupt(ctx, convID, userID, toolCalls, specs)
	if err != nil {
		return nil, err
	}

	cb := callbacksFromContext(ctx)
	for _, tc := range toolCalls {
		name := strings.TrimSpace(tc.Function.Name)
		if cb.OnToolCall != nil && !cb.OnToolCall(tc.ID, name, tc.Function.Arguments) {
			return &TurnSignal{}, markAborted(ctx)
		}
	}

	// 2. 收集本轮需要走统一引擎并发执行的工具调用(含参数缺失的 create_ticket、普通只读内置与 MCP 工具)。
	batchCalls, batchIdxByPos, aborted := collectEngineBatchCalls(toolCalls, evidenceStrong, ticketDec, cb)
	if aborted {
		return &TurnSignal{}, markAborted(ctx)
	}

	var batchRuns []tools.ToolRun
	if len(batchCalls) > 0 {
		batchRuns = n.toolEngine.ExecuteBatch(ctx, batchCalls, specs, tools.ExecOptions{
			ConversationID: convID,
			UserID:         userID,
			Confirmed:      false,
		})
	}

	rows, err := initToolPersistenceRows(convID, lastAssistant, toolCalls)
	if err != nil {
		return nil, err
	}

	toolMsgs := make([]*schema.Message, 0, len(toolCalls))
	var newActions []SuggestedAction
	var collectedCits []tools.Citation
	notOwned := false

	for pos, tc := range toolCalls {
		name := strings.TrimSpace(tc.Function.Name)
		switch {
		case name == "submit_refund":
			content, action, rejected, status := interceptSubmitRefund(tc, userID, lockedOrderID)
			if rejected {
				notOwned = true
			}
			if action != nil {
				newActions = append(newActions, *action)
			}
			rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: content, ToolCallID: tc.ID})
			toolMsgs = append(toolMsgs, schema.ToolMessage(content, tc.ID, schema.WithToolName(name)))
			if cb.OnToolStatus != nil && !cb.OnToolStatus(status) {
				return &TurnSignal{}, markAborted(ctx)
			}
			slog.Info("拦截 submit_refund 转前端退款表单", "conversation", convID, "status", status.Status, "rejected", rejected)

		case name == "query_faq" && evidenceStrong:
			content := "本轮已通过强制知识检索在系统上下文中提供了带编号的参考证据，请直接依据已有 [1]..[n] 证据作答，无需重复调用 query_faq。"
			rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: content, ToolCallID: tc.ID})
			toolMsgs = append(toolMsgs, schema.ToolMessage(content, tc.ID, schema.WithToolName(name)))
			if cb.OnToolStatus != nil && !cb.OnToolStatus(ToolStatusEvent{
				ToolCallID: tc.ID, Name: name, Status: "skipped", Message: "已有强制检索证据",
			}) {
				return &TurnSignal{}, markAborted(ctx)
			}

		case name == "create_ticket" && ticketDec.decided && ticketDec.validPosSet[pos]:
			if pos == ticketDec.confirmPos {
				if cb.OnToolStatus != nil && !cb.OnToolStatus(ToolStatusEvent{
					ToolCallID: tc.ID, Name: name, Status: "running",
				}) {
					return &TurnSignal{}, markAborted(ctx)
				}
				denyNote := ""
				if !ticketDec.confirmed {
					denyNote = "用户在工单预览卡片上点了取消,本次不建单。请勿再发起,除非用户再次明确要求。"
				}
				run := n.toolEngine.ExecuteOne(ctx, tc, specs, tools.ExecOptions{
					ConversationID: convID,
					UserID:         userID,
					Confirmed:      ticketDec.confirmed,
					DenyNote:       denyNote,
				})
				ev := toolRunToStatusEvent(run)
				rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: run.Output, ToolCallID: tc.ID})
				toolMsgs = append(toolMsgs, run.Message)
				if cb.OnToolStatus != nil && !cb.OnToolStatus(ev) {
					return &TurnSignal{}, markAborted(ctx)
				}
			} else {
				content := "一次只处理一个建工单请求,本次调用已忽略。"
				rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: content, ToolCallID: tc.ID})
				toolMsgs = append(toolMsgs, schema.ToolMessage(content, tc.ID, schema.WithToolName(name)))
				if cb.OnToolStatus != nil && !cb.OnToolStatus(ToolStatusEvent{
					ToolCallID: tc.ID, Name: name, Status: "skipped", Message: content,
				}) {
					return &TurnSignal{}, markAborted(ctx)
				}
			}

		default:
			var run tools.ToolRun
			if idx, ok := batchIdxByPos[pos]; ok && idx < len(batchRuns) {
				run = batchRuns[idx]
			} else {
				run = tools.ToolRun{
					ToolCallID: tc.ID,
					Name:       name,
					Output:     "工具执行失败: 缺少执行结果",
					Message:    schema.ToolMessage("工具执行失败: 缺少执行结果", tc.ID, schema.WithToolName(name)),
				}
			}
			if (name == "query_order" || name == "query_warranty" || name == "query_return_status") && isQueryOrderNotOwned(userID, tc.Function.Arguments) {
				notOwned = true
			}
			if run.OK && run.Name == "query_faq" && run.Output != "" {
				var faqOut tools.FAQOutput
				if err := json.Unmarshal([]byte(run.Output), &faqOut); err == nil && faqOut.IsSufficient() && len(faqOut.Citations) > 0 {
					collectedCits = mergeCitations(collectedCits, faqOut.Citations)
				}
			}
			ev := toolRunToStatusEvent(run)
			rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: run.Output, ToolCallID: tc.ID})
			toolMsgs = append(toolMsgs, run.Message)
			if cb.OnToolStatus != nil && !cb.OnToolStatus(ev) {
				return &TurnSignal{}, markAborted(ctx)
			}
		}
	}

	if notOwned {
		newActions = append(newActions, SuggestedAction{Type: ActionSelectOrder, Orders: tools.ListUserOrders(userID)})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if n.recorder != nil && convID > 0 && len(rows) > 0 {
		if err := n.recorder.AppendMessages(ctx, rows); err != nil {
			return nil, fmt.Errorf("%w: 落库工具交互记录: %w", store.ErrDB, err)
		}
	}

	var mergedCits []tools.Citation
	err = compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		if len(newActions) > 0 {
			s.SuggestedActions = append(s.SuggestedActions, newActions...)
		}
		if len(collectedCits) > 0 {
			s.Citations = mergeCitations(s.Citations, collectedCits)
			mergedCits = cloneCitations(s.Citations)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(mergedCits) > 0 && cb.OnCitations != nil && !cb.OnCitations(mergedCits) {
		return &TurnSignal{}, markAborted(ctx)
	}
	return &TurnSignal{NewMessages: toolMsgs}, nil
}

func collectEngineBatchCalls(toolCalls []schema.ToolCall, evidenceStrong bool, ticketDec ticketConfirmDecision, cb TurnCallbacks) ([]schema.ToolCall, map[int]int, bool) {
	batchCalls := make([]schema.ToolCall, 0, len(toolCalls))
	batchIdxByPos := make(map[int]int, len(toolCalls))
	for pos, tc := range toolCalls {
		name := strings.TrimSpace(tc.Function.Name)
		if name == "submit_refund" {
			continue
		}
		if name == "query_faq" && evidenceStrong {
			continue
		}
		if name == "create_ticket" && ticketDec.decided && ticketDec.validPosSet[pos] {
			continue
		}
		batchIdxByPos[pos] = len(batchCalls)
		batchCalls = append(batchCalls, tc)
		if cb.OnToolStatus != nil && !cb.OnToolStatus(ToolStatusEvent{
			ToolCallID: tc.ID, Name: name, Status: "running",
		}) {
			return nil, nil, true
		}
	}
	return batchCalls, batchIdxByPos, false
}

func toolRunToStatusEvent(run tools.ToolRun) ToolStatusEvent {
	ev := ToolStatusEvent{
		ToolCallID: run.ToolCallID,
		Name:       run.Name,
		Elapsed:    run.Duration,
	}
	switch {
	case run.Skipped != "":
		ev.Status, ev.Message = "skipped", run.Skipped
	case run.OK:
		ev.Status, ev.Output = "ok", run.Output
	default:
		ev.Status, ev.Message = "error", run.Output
	}
	return ev
}

func isQueryOrderNotOwned(userID, rawArgs string) bool {
	if strings.TrimSpace(userID) == "" {
		return false
	}
	var in tools.OrderInput
	if err := json.Unmarshal([]byte(rawArgs), &in); err != nil {
		return false
	}
	oid := strings.TrimSpace(in.OrderID)
	if oid == "" {
		return false
	}
	return !tools.OwnsOrder(userID, oid)
}

func (n *nodeRuntime) agentToolsLegacy(
	ctx context.Context,
	convID int64,
	userID, rawQuery, lockedOrderID string,
	evidenceStrong bool,
	lastAssistant *schema.Message,
	toolCalls []schema.ToolCall,
) (*TurnSignal, error) {

	cb := callbacksFromContext(ctx)
	for _, tc := range toolCalls {
		if cb.OnToolCall != nil && !cb.OnToolCall(tc.ID, tc.Function.Name, tc.Function.Arguments) {
			return &TurnSignal{}, markAborted(ctx)
		}
	}

	execCalls, execIdxByCallPos, aborted := collectRunnableToolCalls(toolCalls, evidenceStrong, cb)
	if aborted {
		return &TurnSignal{}, markAborted(ctx)
	}

	var execResults []tools.Result
	if len(execCalls) > 0 && n.executor != nil {
		toolCtx := tools.WithUserID(tools.WithConversationID(ctx, convID), userID)
		execResults = n.executor.Run(toolCtx, execCalls)
	}

	rows, err := initToolPersistenceRows(convID, lastAssistant, toolCalls)
	if err != nil {
		return nil, err
	}

	toolMsgs := make([]*schema.Message, 0, len(toolCalls))
	var newActions []SuggestedAction
	var collectedCits []tools.Citation
	notOwned := false

	for pos, tc := range toolCalls {
		switch {
		case tc.Function.Name == "create_ticket":
			content, action, status := interceptCreateTicket(tc, rawQuery)
			if action != nil {
				newActions = append(newActions, *action)
			}
			rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: content, ToolCallID: tc.ID})
			toolMsgs = append(toolMsgs, schema.ToolMessage(content, tc.ID, schema.WithToolName(tc.Function.Name)))
			if cb.OnToolStatus != nil && !cb.OnToolStatus(status) {
				return &TurnSignal{}, markAborted(ctx)
			}
			slog.Info("拦截 create_ticket 转前端按钮", "conversation", convID, "status", status.Status)

		case tc.Function.Name == "submit_refund":
			content, action, rejected, status := interceptSubmitRefund(tc, userID, lockedOrderID)
			if rejected {
				notOwned = true
			}
			if action != nil {
				newActions = append(newActions, *action)
			}
			rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: content, ToolCallID: tc.ID})
			toolMsgs = append(toolMsgs, schema.ToolMessage(content, tc.ID, schema.WithToolName(tc.Function.Name)))
			if cb.OnToolStatus != nil && !cb.OnToolStatus(status) {
				return &TurnSignal{}, markAborted(ctx)
			}
			slog.Info("拦截 submit_refund 转前端退款表单", "conversation", convID, "status", status.Status, "rejected", rejected)

		case tc.Function.Name == "query_faq" && evidenceStrong:
			content := "本轮已通过强制知识检索在系统上下文中提供了带编号的参考证据，请直接依据已有 [1]..[n] 证据作答，无需重复调用 query_faq。"
			rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: content, ToolCallID: tc.ID})
			toolMsgs = append(toolMsgs, schema.ToolMessage(content, tc.ID, schema.WithToolName(tc.Function.Name)))
			if cb.OnToolStatus != nil && !cb.OnToolStatus(ToolStatusEvent{
				ToolCallID: tc.ID, Name: tc.Function.Name, Status: "skipped", Message: "已有强制检索证据",
			}) {
				return &TurnSignal{}, markAborted(ctx)
			}

		default:
			content, ev, cits := resolveExecToolResult(pos, tc, execIdxByCallPos, execResults)
			rows = append(rows, &store.Message{ConversationID: convID, Role: store.RoleTool, Content: content, ToolCallID: ev.ToolCallID})
			toolMsgs = append(toolMsgs, schema.ToolMessage(content, ev.ToolCallID, schema.WithToolName(ev.Name)))
			if cb.OnToolStatus != nil && !cb.OnToolStatus(ev) {
				return &TurnSignal{}, markAborted(ctx)
			}
			slog.Info("工具执行", "conversation", convID, "tool", ev.Name, "status", ev.Status, "elapsed", ev.Elapsed)
			if len(cits) > 0 {
				collectedCits = mergeCitations(collectedCits, cits)
			}
		}
	}

	if notOwned {
		newActions = append(newActions, SuggestedAction{Type: ActionSelectOrder, Orders: tools.ListUserOrders(userID)})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if n.recorder != nil && convID > 0 && len(rows) > 0 {
		if err := n.recorder.AppendMessages(ctx, rows); err != nil {
			return nil, fmt.Errorf("%w: 落库工具交互记录: %w", store.ErrDB, err)
		}
	}

	var mergedCits []tools.Citation
	err = compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		if len(newActions) > 0 {
			s.SuggestedActions = append(s.SuggestedActions, newActions...)
		}
		if len(collectedCits) > 0 {
			s.Citations = mergeCitations(s.Citations, collectedCits)
			mergedCits = cloneCitations(s.Citations)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(mergedCits) > 0 && cb.OnCitations != nil && !cb.OnCitations(mergedCits) {
		return &TurnSignal{}, markAborted(ctx)
	}
	return &TurnSignal{NewMessages: toolMsgs}, nil
}

func collectRunnableToolCalls(toolCalls []schema.ToolCall, evidenceStrong bool, cb TurnCallbacks) ([]schema.ToolCall, map[int]int, bool) {
	execCalls := make([]schema.ToolCall, 0, len(toolCalls))
	execIdxByCallPos := make(map[int]int, len(toolCalls))
	for pos, tc := range toolCalls {
		if tc.Function.Name == "create_ticket" || tc.Function.Name == "submit_refund" {
			continue
		}
		if tc.Function.Name == "query_faq" && evidenceStrong {
			continue
		}
		execIdxByCallPos[pos] = len(execCalls)
		execCalls = append(execCalls, tc)
		if cb.OnToolStatus != nil && !cb.OnToolStatus(ToolStatusEvent{
			ToolCallID: tc.ID, Name: tc.Function.Name, Status: "running",
		}) {
			return nil, nil, true
		}
	}
	return execCalls, execIdxByCallPos, false
}

func initToolPersistenceRows(convID int64, lastAssistant *schema.Message, toolCalls []schema.ToolCall) ([]*store.Message, error) {
	rows := make([]*store.Message, 0, len(toolCalls)+1)
	if lastAssistant != nil {
		b, err := json.Marshal(toolCalls)
		if err != nil {
			return nil, fmt.Errorf("序列化 tool_calls: %w", err)
		}
		raw := string(b)
		rows = append(rows, &store.Message{
			ConversationID: convID,
			Role:           store.RoleAssistant,
			Content:        lastAssistant.Content,
			ToolCalls:      &raw,
		})
	}
	return rows, nil
}

func resolveExecToolResult(pos int, tc schema.ToolCall, idxMap map[int]int, results []tools.Result) (string, ToolStatusEvent, []tools.Citation) {
	var res tools.Result
	if idx, ok := idxMap[pos]; ok && idx < len(results) {
		res = results[idx]
	} else {
		res = tools.Result{ToolCallID: tc.ID, Name: tc.Function.Name, Err: "工具执行器未初始化"}
	}
	content := res.Output
	ev := ToolStatusEvent{ToolCallID: res.ToolCallID, Name: res.Name, Elapsed: res.Elapsed}
	switch {
	case res.Skipped != "":
		content = "已跳过: " + res.Skipped
		ev.Status, ev.Message = "skipped", res.Skipped
	case res.OK:
		ev.Status, ev.Output = "ok", res.Output
	default:
		content = res.Err
		ev.Status, ev.Message = "error", res.Err
	}
	var cits []tools.Citation
	if res.OK && res.Name == "query_faq" && res.Output != "" {
		var faqOut tools.FAQOutput
		if err := json.Unmarshal([]byte(res.Output), &faqOut); err == nil && faqOut.IsSufficient() && len(faqOut.Citations) > 0 {
			cits = faqOut.Citations
		}
	}
	return content, ev, cits
}

// final_answer: 当 ReAct 达到 MAX_AGENT_STEPS 且模型仍想调工具时,用不绑工具的模型做一次优雅收敛答复。
func (n *nodeRuntime) finalAnswer(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	var msgs []*schema.Message
	var aborted bool
	var convID int64
	var step int
	var summary string
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		aborted = s.Aborted
		if aborted {
			return nil
		}
		convID, step, summary = s.ConversationID, s.Steps, s.Summary
		msgs = assembleAgentMessages(s, n.opts.WindowBudget, n.opts.Layer2Options, true, stepLimitNudge)
		return nil
	}); err != nil {
		return nil, err
	}
	if aborted {
		return &TurnSignal{}, nil
	}

	logModelContext(convID, step, summary, msgs)
	cb := callbacksFromContext(ctx)
	merged, usage, finishReason, streamAborted, err := pumpStream(ctx, n.plainModel, msgs, cb)
	if err != nil {
		return nil, err
	}
	if streamAborted {
		return &TurnSignal{}, markAborted(ctx)
	}
	if finishReason == "length" {
		slog.Warn("收敛回复触发 max_tokens 截断", "conv", convID, "step", step)
	}
	cleaned := SanitizeContent(merged.Content)
	emptyFallback := false
	if cleaned == "" {
		emptyFallback = true
		cleaned = stepLimitFallbackReply
		if cb.OnContent != nil && !cb.OnContent(cleaned) {
			return &TurnSignal{}, markAborted(ctx)
		}
	}

	err = compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		// 弹出尾部悬空的 Assistant(ToolCalls)(步骤上限跳过 agentTools 时残留),
		// 避免被写入 state:conv:<id> 导致后续轮次触发上游 400(tool_call_id not found)。
		if n := len(s.Messages); n > 0 && s.Messages[n-1] != nil &&
			s.Messages[n-1].Role == schema.Assistant && len(s.Messages[n-1].ToolCalls) > 0 {
			s.Messages = append([]*schema.Message(nil), s.Messages[:n-1]...)
		}
		s.TokensUsed.Add(usage)
		s.Answer = cleaned
		s.Trace["step_limit_reached"] = true
		if emptyFallback {
			s.SuggestedActions = append(s.SuggestedActions, SuggestedAction{Type: ActionTransferHuman})
		}
		return nil
	})
	return &TurnSignal{NewMessages: []*schema.Message{schema.AssistantMessage(cleaned, nil)}}, err
}

func interceptCreateTicket(tc schema.ToolCall, fallbackDesc string) (string, *SuggestedAction, ToolStatusEvent) {
	var in tools.TicketInput
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &in); err != nil {
		msg := "参数解析失败,请补充清晰的问题描述(description)与工单类型(售后/投诉/咨询)后再发起"
		return msg, nil, ToolStatusEvent{ToolCallID: tc.ID, Name: tc.Function.Name, Status: "error", Message: msg}
	}
	desc := strings.TrimSpace(in.Description)
	if desc == "" {
		desc = strings.TrimSpace(fallbackDesc)
	}
	if desc == "" {
		msg := "description 不能为空:请先向用户确认具体问题与诉求"
		return msg, nil, ToolStatusEvent{ToolCallID: tc.ID, Name: tc.Function.Name, Status: "error", Message: msg}
	}
	tType := strings.TrimSpace(in.TicketType)
	if !isAllowedTicketType(tType) {
		tType = store.TicketTypeConsult
	}
	action := &SuggestedAction{
		Type:  ActionCreateTicket,
		Draft: &ActionDraft{Description: desc, TicketType: tType},
	}
	content := "已将「建工单」按钮交给用户确认（后端尚未自动写入工单表）。请用简洁中文告知用户点击下方「建工单」按钮即可提交工单，不要再重复调用 create_ticket。"
	return content, action, ToolStatusEvent{
		ToolCallID: tc.ID, Name: tc.Function.Name, Status: "ok", Output: content,
	}
}

func isAllowedTicketType(t string) bool {
	for _, v := range store.TicketTypes {
		if v == t {
			return true
		}
	}
	return false
}

func pumpStream(ctx context.Context, m StreamModel, input []*schema.Message, cb TurnCallbacks) (*schema.Message, *Usage, string, bool, error) {
	sr, err := m.Stream(ctx, input)
	if err != nil {
		return nil, nil, "", false, fmt.Errorf("上游流式调用: %w", err)
	}
	defer sr.Close()

	var chunks []*schema.Message
	var usage *Usage
	var finishReason string
	for {
		msg, err := sr.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, "", true, nil
			}
			return nil, nil, "", false, fmt.Errorf("上游流式调用: %w", err)
		}
		if msg == nil {
			continue
		}
		if msg.ResponseMeta != nil {
			if msg.ResponseMeta.Usage != nil {
				usage = toUsage(msg.ResponseMeta.Usage)
			}
			if msg.ResponseMeta.FinishReason != "" {
				finishReason = msg.ResponseMeta.FinishReason
			}
		}
		if msg.ReasoningContent != "" && cb.OnReasoning != nil && !cb.OnReasoning(msg.ReasoningContent) {
			return nil, nil, "", true, nil
		}
		if msg.Content != "" && cb.OnContent != nil && !cb.OnContent(msg.Content) {
			return nil, nil, "", true, nil
		}
		chunks = append(chunks, msg)
	}
	merged, err := schema.ConcatMessages(chunks)
	if err != nil {
		return nil, nil, "", false, fmt.Errorf("合并流式分片: %w", err)
	}
	if len(chunks) == 0 {
		merged = &schema.Message{Role: schema.Assistant}
	}
	return merged, usage, finishReason, false, nil
}

var toolCallMarkup = regexp.MustCompile(`(?s)<[｜|]+\s*DSML[｜|]+\s*calls>.*?(?:</[｜|]+\s*DSML[｜|]+\s*calls>|$)`)

// SanitizeContent 清除个别推理模型漏进正文的工具调用内部标记(<｜DSML｜ calls>...)。
func SanitizeContent(s string) string {
	return strings.TrimSpace(toolCallMarkup.ReplaceAllString(s, ""))
}

func toUsage(u *schema.TokenUsage) *Usage {
	out := &Usage{
		PromptTokens:     u.PromptTokens,
		CachedTokens:     u.PromptTokenDetails.CachedTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	return out
}
