package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// complaint_reply: 投诉出口(零模型调用)——安抚话术 + 「转人工」「建工单」两独立按钮。
func (n *nodeRuntime) complaintReply(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	cb := callbacksFromContext(ctx)
	aborted := cb.OnContent != nil && !cb.OnContent(complaintReplyText)
	err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.Answer = complaintReplyText
		s.SuggestedActions = append(s.SuggestedActions,
			SuggestedAction{Type: ActionTransferHuman},
			SuggestedAction{
				Type:  ActionCreateTicket,
				Draft: &ActionDraft{Description: s.RawQuery, TicketType: store.TicketTypeComplaint},
			},
		)
		s.Trace["deterministic_reply"] = "complaint"
		if aborted {
			s.Aborted = true
		}
		return nil
	})
	return &TurnSignal{NewMessages: []*schema.Message{schema.AssistantMessage(complaintReplyText, nil)}}, err
}

// script_reply: 闲聊 / 其他 出口(零模型调用)——按 intent 分文案,闲聊引回购物,其他请用户说具体些。
func (n *nodeRuntime) scriptReply(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	var intent string
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		intent = s.Intent
		return nil
	}); err != nil {
		return nil, err
	}
	reply := n.chitchatReply()
	tag := "chitchat"
	if intent == IntentOther {
		reply = otherReplyText
		tag = "other"
	}
	cb := callbacksFromContext(ctx)
	aborted := cb.OnContent != nil && !cb.OnContent(reply)
	err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.Answer = reply
		s.Trace["deterministic_reply"] = tag
		if aborted {
			s.Aborted = true
		}
		return nil
	})
	return &TurnSignal{NewMessages: []*schema.Message{schema.AssistantMessage(reply, nil)}}, err
}

// fallback_reply: 置信度闸拦下后的兜底出口(零模型调用)——回兜底话术、下发「转人工」按钮并入低置信问题池。
func (n *nodeRuntime) fallbackReply(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	var convID int64
	var rawQuery, source, reason string
	var retrievalErrored, retrievedSearched bool
	var retrievedSnapshot []kb.ChunkSnapshot
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		convID, rawQuery, source, reason, retrievalErrored = s.ConversationID, s.RawQuery, s.FallbackSource, s.FallbackReason, s.RetrievalErrored
		retrievedSearched = s.RetrievedSearched
		retrievedSnapshot = cloneSnapshots(s.RetrievedSnapshot)
		return nil
	}); err != nil {
		return nil, err
	}
	if source == "" {
		source = store.LowConfSourceRetrieval
	}
	if !retrievalErrored && n.recorder != nil && rawQuery != "" {
		var convPtr *int64
		if convID > 0 {
			convPtr = &convID
		}
		r := reason
		if _, err := n.recorder.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{
			ConversationID:  convPtr,
			RawQuestion:     rawQuery,
			Source:          source,
			Reason:          &r,
			RetrievedChunks: kb.MarshalChunkSnapshot(retrievedSearched, retrievedSnapshot),
		}); err != nil {
			slog.Warn("置信度兜底写入 low_confidence_questions 失败", "conversation", convID, "err", err)
		}
	}

	cb := callbacksFromContext(ctx)
	aborted := cb.OnContent != nil && !cb.OnContent(fallbackReplyText)
	err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.Answer = fallbackReplyText
		s.SuggestedActions = append(s.SuggestedActions, SuggestedAction{Type: ActionTransferHuman})
		s.Trace["deterministic_reply"] = "fallback"
		if aborted {
			s.Aborted = true
		}
		return nil
	})
	return &TurnSignal{NewMessages: []*schema.Message{schema.AssistantMessage(fallbackReplyText, nil)}}, err
}

// logNode: 所有出口汇合点——发射去重后的 suggested_actions、落最终 assistant 消息、写结构化日志与 checkpoint 审计快照。
func (n *nodeRuntime) logNode(ctx context.Context, _ *TurnSignal) (*TurnOutput, error) {
	var out TurnOutput
	var snap CheckpointSnapshot
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		actions := dedupActions(s.SuggestedActions)
		traceCopy := make(map[string]any, len(s.Trace))
		for k, v := range s.Trace {
			traceCopy[k] = v
		}
		out = TurnOutput{
			ConversationID:   s.ConversationID,
			ResolvedQuery:    s.ResolvedQuery,
			Intent:           s.Intent,
			IntentConfidence: s.IntentConfidence,
			Route:            s.Route,
			Answer:           s.Answer,
			Steps:            s.Steps,
			Usage:            s.TokensUsed,
			Citations:        cloneCitations(s.Citations),
			SuggestedActions: actions,
			Trace:            traceCopy,
			FullMessages:     cloneMessages(s.Messages),
			Aborted:          s.Aborted,
		}
		snap = CheckpointSnapshot{
			ConversationID:   s.ConversationID,
			UserID:           s.UserID,
			RawQuery:         s.RawQuery,
			ResolvedQuery:    s.ResolvedQuery,
			Intent:           s.Intent,
			IntentConfidence: s.IntentConfidence,
			Route:            s.Route,
			OrderID:            s.OrderID,
			EvidenceStrong:     s.EvidenceStrong,
			EvidenceConfidence: s.EvidenceConfidence,
			RetrievedSearched:  s.RetrievedSearched,
			RetrievedSnapshot:  cloneSnapshots(s.RetrievedSnapshot),
			Steps:              s.Steps,
			TokensUsed:       s.TokensUsed,
			SuggestedActions: dedupActions(actions),
			Trace:            traceCopy,
			UpdatedAt:        time.Now(),
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if out.Aborted || ctx.Err() != nil {
		return &out, nil
	}

	cb := callbacksFromContext(ctx)
	if len(out.SuggestedActions) > 0 && cb.OnActions != nil {
		if !cb.OnActions(dedupActions(out.SuggestedActions)) {
			out.Aborted = true
			return &out, nil
		}
	}

	if n.recorder != nil && out.ConversationID > 0 && out.Answer != "" {
		if err := n.recorder.AppendMessage(ctx, &store.Message{
			ConversationID: out.ConversationID,
			Role:           store.RoleAssistant,
			Content:        out.Answer,
		}); err != nil {
			return nil, fmt.Errorf("%w: 落库最终回答: %w", store.ErrDB, err)
		}
	}

	if n.checkpoint != nil && out.ConversationID > 0 {
		// 回复已落库 MySQL,用脱离请求取消的短超时上下文持久化跨轮完整历史与审计快照,
		// 避免客户端在响应收尾瞬间断开导致 state:conv:<id> 漏掉本轮。
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		// 1. 持久化跨轮完整对话历史(只进不出,剥离历史思考链),供下一轮入口载入并按双锚点动态切窗。
		if persisted := stripReasoningForPersist(out.FullMessages); len(persisted) > 0 {
			stateKey := stateHistoryKey(out.ConversationID)
			if rawMsgs, err := json.Marshal(persisted); err != nil {
				slog.Warn("序列化跨轮完整状态历史失败", "key", stateKey, "err", err)
			} else if err := n.checkpoint.Set(persistCtx, stateKey, rawMsgs); err != nil {
				slog.Warn("写入跨轮完整状态历史失败", "key", stateKey, "err", err)
			}
		}
		// 2. 持久化轻量可审计快照。
		key := fmt.Sprintf("audit:conv:%d", out.ConversationID)
		raw, err := json.Marshal(snap)
		if err != nil {
			slog.Warn("序列化 graph_checkpoints 快照失败", "key", key, "err", err)
		} else if err := n.checkpoint.Set(persistCtx, key, raw); err != nil {
			slog.Warn("写入 graph_checkpoints 快照失败", "key", key, "err", err)
		}
	}

	slog.Info("workflow_turn",
		"conversation", out.ConversationID,
		"resolved_query", out.ResolvedQuery,
		"intent", out.Intent,
		"route", out.Route,
		"steps", out.Steps,
		"prompt_tokens", out.Usage.PromptTokens,
		"completion_tokens", out.Usage.CompletionTokens,
		"total_tokens", out.Usage.TotalTokens,
		"actions", len(out.SuggestedActions),
		"trace", out.Trace,
	)
	return &out, nil
}
