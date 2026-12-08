package graph

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

const (
	complaintReplyText     = "非常抱歉给您带来不好的体验，我们非常重视您的反馈。您可以点击下方「转人工」立即对接人工客服，或点击「建工单」登记投诉由专员跟进处理。"
	otherReplyText         = "抱歉，我不太确定您的具体意思。您可以把问题说得更具体些吗？比如您想咨询的商品、某个订单的物流进度，或需要办理的退款/售后问题。"
	fallbackReplyText      = "抱歉，我暂时没有在知识库中查到足够确定的信息来回答您的问题，为避免误导，建议您点击下方「转人工」联系人工客服为您核实处理。"
	stepLimitFallbackReply = "抱歉，本轮查询步骤已达上限，暂时无法为您提供完整结论，建议您点击下方「转人工」联系人工客服为您进一步核实处理。"
	knowledgeHint          = "\n\n## 已检索到的知识证据（请严格据此作答，每个关键结论后标注来源编号如[1]；证据已给，不要再调用 query_faq；若涉及具体订单/物流仍可按需调用订单或物流工具）\n型号编号必须逐字复制证据里的写法，证据里没有的型号不要写；带条件的结论必须连条件一起说。\n"
	stepLimitNudge         = "\n\n## 本轮收敛要求\n已达到本轮最大工具调用步数上限，请直接根据上面已查到的信息给出完整、简洁的中文答复；若信息仍不完整请如实说明并建议联系人工客服，不要再尝试调用工具。"
)

// KnowledgeSearcher 抽象知识路强制检索(复用 ch03/ch04 FAQPipeline),便于单测注入 stub。
type KnowledgeSearcher interface {
	Query(ctx context.Context, rawQuery, category string, conversationID *int64) (kb.FAQPipelineResult, error)
}

// MessageRecorder 抽象对话落库与低置信度问题池写入(*store.Repo 天然满足)。
type MessageRecorder interface {
	AppendMessage(ctx context.Context, m *store.Message) error
	AppendMessages(ctx context.Context, ms []*store.Message) error
	InsertLowConfidence(ctx context.Context, row *store.LowConfidenceQuestion) (int64, error)
}

// StreamModel 是编排层对聊天模型的最小接口。
type StreamModel interface {
	Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error)
}

// ToolCallingBinder 支持每步动态绑定最新工具清单(ch08 现问现拿)。
type ToolCallingBinder interface {
	WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error)
}

type nodeRuntime struct {
	plainModel StreamModel
	toolModel  StreamModel
	toolBinder ToolCallingBinder
	registry   *tools.Registry
	toolEngine *tools.Engine
	coref      CorefResolver
	classifier IntentClassifier
	expander   QueryExpander
	knowledge  KnowledgeSearcher
	policy     PolicySearcher
	executor   *tools.Executor
	recorder   MessageRecorder
	checkpoint compose.CheckPointStore
	obs        Observability
	opts       Options
}

func (n *nodeRuntime) chitchatReply() string {
	shop := strings.TrimSpace(n.opts.ShopName)
	if shop == "" {
		shop = "喵喵优选"
	}
	agent := strings.TrimSpace(n.opts.AgentName)
	if agent == "" {
		agent = "小喵"
	}
	return fmt.Sprintf("您好！我是「%s」的智能客服%s，可以帮您查询商品咨询、订单状态、物流进度和售后退换货政策，请问有什么可以帮您？", shop, agent)
}

// resolve_reference: ch06/ch07 正式版——先载入完整历史与摘要锚点、生成并记录 history_ctx(摘要行+滑窗),
// 再做指代消解 + 口语归一,并通过 TurnSignal.NewMessages 把带 db-<id> 锚点的本轮用户消息交给 PostHandler 归约并入 State。
func (n *nodeRuntime) resolveReference(ctx context.Context, in *TurnInput) (*TurnSignal, error) {
	if in == nil {
		return nil, errors.New("TurnInput 不能为空")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	raw := strings.TrimSpace(in.RawQuery)
	sysPrompt := strings.TrimSpace(in.SystemPrompt)
	var baseHistory []*schema.Message
	var incoming []*schema.Message
	excludeLastUser := false

	if in.UserMsgID > 0 || in.FullHistory != nil {
		baseHistory = cloneMessages(in.FullHistory)
		if raw != "" {
			u := schema.UserMessage(raw)
			if in.UserMsgID > 0 {
				u = session.AttachDBMsgID(u, in.UserMsgID)
			}
			incoming = []*schema.Message{u}
		}
	} else {
		// 兼容旧单测：直接把含 System + 本轮 User 的 in.Messages 拆成静态 SystemPrompt 与纯净对话历史。
		excludeLastUser = true
		for _, m := range in.Messages {
			if m == nil {
				continue
			}
			if m.Role == schema.System {
				if sysPrompt == "" {
					sysPrompt = m.Content
				}
				continue
			}
			baseHistory = append(baseHistory, session.CloneMessage(m))
		}
	}

	historyText := strings.TrimSpace(in.HistoryText)
	if historyText == "" {
		historyText = buildHistoryText(
			baseHistory,
			in.Summary,
			in.SummaryUptoMsgID,
			in.Layer1FromMsgID,
			n.opts.WindowBudget,
			n.opts.Layer2Options,
			excludeLastUser,
			6,
		)
	}
	logHistoryContext(in.ConversationID, historyText)

	resolved := raw
	if n.coref != nil && raw != "" {
		if r := strings.TrimSpace(n.coref.Resolve(ctx, raw, historyText)); r != "" {
			resolved = r
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	mode := "passthrough"
	if resolved != raw {
		mode = "rewrite"
	}
	err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.ConversationID = in.ConversationID
		s.UserID = strings.TrimSpace(in.UserID)
		s.RawQuery = raw
		s.ResolvedQuery = resolved
		s.SystemPrompt = sysPrompt
		s.Summary = in.Summary
		s.SummaryUptoMsgID = in.SummaryUptoMsgID
		s.Layer1FromMsgID = in.Layer1FromMsgID
		s.HistoryText = historyText
		s.Messages = baseHistory
		if s.Trace == nil {
			s.Trace = map[string]any{}
		}
		s.Trace["coref"] = mode
		s.Trace["resolved_query"] = resolved
		return nil
	})
	return &TurnSignal{NewMessages: incoming}, err
}

// classify_intent: ch06 四件套 8 类 JSON 意图识别(含「其他」兜底),按单一来源 IntentToRoute 归入 5 出口。
func (n *nodeRuntime) classifyIntent(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var query, history string
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		query = strings.TrimSpace(s.ResolvedQuery)
		if query == "" {
			query = s.RawQuery
		}
		history = s.HistoryText
		return nil
	}); err != nil {
		return nil, err
	}
	res := IntentResult{Fallback: true, Reason: "no_classifier"}
	if n.classifier != nil {
		res = n.classifier.Classify(ctx, query, history)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	route := RouteForIntent(res.Intent)
	if n.obs != nil && n.obs.Enabled() {
		n.obs.TagIntent(ctx, res.Intent, res.Confidence, route)
	}
	err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.Intent = res.Intent
		s.IntentConfidence = res.Confidence
		s.Route = route
		s.Trace["intent"] = res.Intent
		s.Trace["intent_confidence"] = res.Confidence
		s.Trace["intent_fallback"] = res.Fallback
		s.Trace["route"] = route
		return nil
	})
	return &TurnSignal{}, err
}

// retrieve_knowledge: 商品咨询路强制先做 ch04 混合检索+重排+两段闸(使用消解后的 resolved_query,不走 3 条扩写)。
func (n *nodeRuntime) retrieveKnowledge(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	var query string
	var convID int64
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		query = strings.TrimSpace(s.ResolvedQuery)
		if query == "" {
			query = s.RawQuery
		}
		convID = s.ConversationID
		return nil
	}); err != nil {
		return nil, err
	}
	if n.knowledge == nil {
		return &TurnSignal{}, n.markKnowledgeError(ctx, "知识检索器未配置")
	}

	var convPtr *int64
	if convID > 0 {
		convPtr = &convID
	}
	res, err := n.knowledge.Query(ctx, query, "", convPtr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.Warn("强制知识检索失败,转置信度兜底(不入低置信池)", "conversation", convID, "err", err)
		return &TurnSignal{}, n.markKnowledgeError(ctx, "检索服务暂时不可用")
	}

	if !res.Sufficient {
		return &TurnSignal{}, n.markKnowledgeWeak(ctx, res)
	}

	cits := toToolCitations(res.Citations)
	cb := callbacksFromContext(ctx)
	aborted := cb.OnCitations != nil && !cb.OnCitations(cloneCitations(cits))

	err = compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.EvidenceStrong = true
		s.EvidenceConfidence = res.EvidenceConfidence
		s.RetrievedSearched = res.Searched
		s.RetrievedSnapshot = cloneSnapshots(res.RetrievedSnapshot)
		s.Evidence = res.Evidence
		s.Citations = cits
		s.Trace["forced_rag"] = true
		s.Trace["evidence_confidence"] = res.EvidenceConfidence
		s.Trace["confidence_signals"] = res.ConfidenceSignals
		s.Trace["citations"] = len(cits)
		if aborted {
			s.Aborted = true
		}
		return nil
	})
	return &TurnSignal{}, err
}

func (n *nodeRuntime) markKnowledgeError(ctx context.Context, reason string) error {
	return compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.EvidenceStrong = false
		s.RetrievalErrored = true
		s.FallbackSource = store.LowConfSourceRetrieval
		s.FallbackReason = reason
		s.Trace["forced_rag"] = true
		s.Trace["retrieval_error"] = true
		return nil
	})
}

func (n *nodeRuntime) markKnowledgeWeak(ctx context.Context, res kb.FAQPipelineResult) error {
	src := res.Source
	if src == "" {
		src = store.LowConfSourceRetrieval
	}
	reason := res.Reason
	if reason == "" {
		reason = "知识库检索证据不足"
	}
	return compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.EvidenceStrong = false
		s.EvidenceConfidence = res.EvidenceConfidence
		s.RetrievedSearched = res.Searched
		s.RetrievedSnapshot = cloneSnapshots(res.RetrievedSnapshot)
		s.FallbackSource = src
		s.FallbackReason = reason
		s.Trace["forced_rag"] = true
		s.Trace["evidence_confidence"] = res.EvidenceConfidence
		s.Trace["confidence_signals"] = res.ConfidenceSignals
		s.Trace["fallback_source"] = src
		s.Trace["fallback_reason"] = reason
		return nil
	})
}

func cloneSnapshots(items []kb.ChunkSnapshot) []kb.ChunkSnapshot {
	if items == nil {
		return nil
	}
	out := make([]kb.ChunkSnapshot, len(items))
	copy(out, items)
	return out
}

// confidence_check: 生成前置信度闸的实体留痕节点;真正的强/弱分流由其后条件边执行。
func (n *nodeRuntime) confidenceCheck(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		if s.EvidenceStrong {
			s.Trace["confidence"] = "strong"
		} else {
			s.Trace["confidence"] = "weak"
		}
		return nil
	})
	return &TurnSignal{}, err
}

func markAborted(ctx context.Context) error {
	return compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.Aborted = true
		return nil
	})
}

func toToolCitations(items []kb.Citation) []tools.Citation {
	if len(items) == 0 {
		return nil
	}
	out := make([]tools.Citation, len(items))
	for i, c := range items {
		out[i] = tools.Citation{
			N:           c.N,
			ID:          c.ID,
			SectionPath: c.SectionPath,
			Question:    c.Question,
			Answer:      c.Answer,
			ContentType: c.ContentType,
		}
	}
	return out
}

func cloneCitations(items []tools.Citation) []tools.Citation {
	if len(items) == 0 {
		return nil
	}
	out := make([]tools.Citation, len(items))
	copy(out, items)
	return out
}

func mergeCitations(base, extra []tools.Citation) []tools.Citation {
	if len(extra) == 0 {
		return base
	}
	out := cloneCitations(base)
	seen := make(map[int64]bool, len(out))
	for _, c := range out {
		if c.ID > 0 {
			seen[c.ID] = true
		}
	}
	for _, c := range extra {
		if c.ID > 0 && seen[c.ID] {
			continue
		}
		if c.ID > 0 {
			seen[c.ID] = true
		}
		c.N = len(out) + 1
		out = append(out, c)
	}
	return out
}
