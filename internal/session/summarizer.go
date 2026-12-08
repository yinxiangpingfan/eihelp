package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const summaryRunTimeout = 60 * time.Second

// SummaryStore 是分段摘要管理器对持久化层的最小接口(*store.Repo 天然满足)。
type SummaryStore interface {
	GetConversation(ctx context.Context, id int64) (*store.Conversation, error)
	ListDialogMessages(ctx context.Context, conversationID int64) ([]*store.Message, error)
	ListRecentSummaries(ctx context.Context, conversationID int64, limit int) ([]*store.ConversationSummary, error)
	AppendSummarySegment(ctx context.Context, conversationID, fromMsgID, uptoMsgID int64, content string, injectSegments int) (*store.ConversationSummary, error)
	UpdateLayer1Anchor(ctx context.Context, conversationID, layer1FromMsgID int64) error
}

// DialogSummarizer 抽象「把一段对话压成简洁梗概」的模型调用,便于单测注入 stub。
type DialogSummarizer interface {
	Summarize(ctx context.Context, background, dialog string) (string, error)
}

// LLMSummarizer 用 Eino BaseChatModel + Summary 模板执行分段摘要(严格 JSON 输出)。
type LLMSummarizer struct {
	model model.BaseChatModel
	tpl   *prompt.Templates
}

func NewLLMSummarizer(m model.BaseChatModel, tpl *prompt.Templates) *LLMSummarizer {
	return &LLMSummarizer{model: m, tpl: tpl}
}

func (l *LLMSummarizer) Summarize(ctx context.Context, background, dialog string) (string, error) {
	if l == nil || l.model == nil || l.tpl == nil {
		return "", errors.New("摘要模型未初始化")
	}
	msgs, err := l.tpl.Summary.Format(ctx, l.tpl.SummaryVars(background, dialog))
	if err != nil {
		return "", fmt.Errorf("渲染摘要模板: %w", err)
	}
	resp, err := l.model.Generate(ctx, msgs)
	if err != nil {
		return "", fmt.Errorf("调用摘要模型: %w", err)
	}
	if resp == nil {
		return "", errors.New("摘要模型返回空响应")
	}
	return ParseSummaryJSON(resp.Content)
}

// ParseSummaryJSON 严格解析 {"summary": "..."} JSON;空摘要返回错误,绝不推进边界。
func ParseSummaryJSON(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
		s = strings.TrimSpace(s)
	}
	if start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}'); start >= 0 && end > start {
		s = s[start : end+1]
	}
	var payload struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(s), &payload); err != nil {
		return "", fmt.Errorf("解析摘要 JSON 失败: %w", err)
	}
	summary := strings.TrimSpace(payload.Summary)
	if summary == "" {
		return "", errors.New("摘要为空,放弃更新")
	}
	return summary, nil
}

// ContextManager 负责轮末分层结算(层 1 降级)与后台异步分段摘要调度。
type ContextManager struct {
	store          SummaryStore
	summarizer     DialogSummarizer
	budget         Budget
	layer2Opts     Layer2Options
	injectSegments int

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu       sync.Mutex
	running  map[int64]uint64
	seqToken atomic.Uint64
	wg       sync.WaitGroup
}

type ContextManagerOptions struct {
	Budget         Budget
	Layer2         Layer2Options
	InjectSegments int
}

func NewContextManager(st SummaryStore, sum DialogSummarizer, opts ContextManagerOptions) *ContextManager {
	if opts.InjectSegments <= 0 {
		opts.InjectSegments = 3
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &ContextManager{
		store:          st,
		summarizer:     sum,
		budget:         opts.Budget,
		layer2Opts:     opts.Layer2.normalized(),
		injectSegments: opts.InjectSegments,
		baseCtx:        baseCtx,
		baseCancel:     baseCancel,
		running:        make(map[int64]uint64),
	}
}

// Budget 返回当前生效的预算快照。
func (m *ContextManager) Budget() Budget { return m.budget }

// Layer2Options 返回层 2 压缩参数。
func (m *ContextManager) Layer2Options() Layer2Options { return m.layer2Opts }

// SettleTurn 在一轮回复完成后调用(全函数兜底不外抛异常,绝不阻塞或带崩当轮用户回复):
//  1. 检查层 1 实际 token 用量,超 layer1_budget 则推进 layer1_from_msg_id(只挪数字不搬数据)并打「层1 降级 X→Y」;
//  2. 检查层 2 实际 token 用量(半压后),超 layer2_budget 且同会话无在跑任务则后台起 goroutine 压缩层 2。
func (m *ContextManager) SettleTurn(ctx context.Context, conversationID int64, fullMsgs []*schema.Message) {
	if m == nil || m.store == nil || conversationID <= 0 || len(fullMsgs) == 0 {
		return
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	conv, err := m.store.GetConversation(settleCtx, conversationID)
	if err != nil || conv == nil {
		if err != nil {
			slog.Warn("轮末上下文结算读取会话失败", "conv", conversationID, "err", err)
		}
		return
	}

	var oldUpto, curLayer1 int64
	if conv.SummaryUptoMsgID != nil {
		oldUpto = *conv.SummaryUptoMsgID
	}
	if conv.Layer1FromMsgID != nil {
		curLayer1 = *conv.Layer1FromMsgID
	}

	// 第一步：层 1 超预算 → 降级一批到层 2（只挪锚点，不搬数据）
	if newLayer1, l1Tokens, degraded := ComputeLayer1Degrade(fullMsgs, curLayer1, m.budget.Layer1Budget); degraded {
		if err := m.store.UpdateLayer1Anchor(settleCtx, conversationID, newLayer1); err != nil {
			slog.Warn("更新层1锚点失败", "conv", conversationID, "from", curLayer1, "to", newLayer1, "err", err)
		} else {
			slog.Info(fmt.Sprintf("层1 降级 %d→%d", curLayer1, newLayer1),
				"conv", conversationID,
				"from", curLayer1,
				"to", newLayer1,
				"layer1_tokens", l1Tokens,
				"layer1_budget", m.budget.Layer1Budget,
			)
			curLayer1 = newLayer1
		}
	}

	// 第二步：层 2 攒到超预算 → 后台异步触发分段摘要（不阻塞当轮回复）
	if m.summarizer == nil || curLayer1 <= oldUpto || m.budget.Layer2Budget <= 0 {
		return
	}
	l2Tokens := EstimateLayer2Tokens(fullMsgs, oldUpto, curLayer1, m.layer2Opts)
	if l2Tokens <= m.budget.Layer2Budget {
		return
	}

	// 并发防抖（带唯一 token，结束回调只清自己不误清后来者）
	m.mu.Lock()
	if _, busy := m.running[conversationID]; busy {
		m.mu.Unlock()
		return
	}
	token := m.seqToken.Add(1)
	m.running[conversationID] = token
	m.wg.Add(1)
	m.mu.Unlock()

	slog.Info(fmt.Sprintf("summary trigger 层2 约 %d token > 预算 %d", l2Tokens, m.budget.Layer2Budget),
		"conv", conversationID,
		"layer2_tokens", l2Tokens,
		"layer2_budget", m.budget.Layer2Budget,
		"old_upto", oldUpto,
		"boundary", curLayer1,
	)

	go m.runSummary(conversationID, token)
}

func (m *ContextManager) runSummary(conversationID int64, token uint64) {
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		if m.running[conversationID] == token {
			delete(m.running, conversationID)
		}
		m.mu.Unlock()
	}()

	t0 := time.Now()
	ctx, cancel := context.WithTimeout(m.baseCtx, summaryRunTimeout)
	defer cancel()

	conv, err := m.store.GetConversation(ctx, conversationID)
	if err != nil || conv == nil {
		slog.Error("summary failed 读取会话失败", "conv", conversationID, "err", err)
		return
	}
	var oldUpto, boundary int64
	if conv.SummaryUptoMsgID != nil {
		oldUpto = *conv.SummaryUptoMsgID
	}
	if conv.Layer1FromMsgID != nil {
		boundary = *conv.Layer1FromMsgID
	}
	if boundary <= oldUpto {
		slog.Info("summary skip 边界无需推进", "conv", conversationID, "old_upto", oldUpto, "boundary", boundary)
		return
	}

	msgs, err := m.store.ListDialogMessages(ctx, conversationID)
	if err != nil {
		slog.Error("summary failed 读取对话失败", "conv", conversationID, "err", err)
		return
	}
	var lines []string
	var firstMsgID int64
	for _, msg := range msgs {
		if msg == nil || msg.ID <= oldUpto || msg.ID > boundary {
			continue
		}
		text := strings.TrimSpace(msg.Content)
		if text == "" {
			continue
		}
		if firstMsgID == 0 {
			firstMsgID = msg.ID
		}
		roleLabel := "用户"
		if msg.Role == store.RoleAssistant {
			roleLabel = "客服"
		}
		lines = append(lines, roleLabel+": "+text)
	}
	if len(lines) == 0 {
		slog.Info("summary skip 区间无有效对话", "conv", conversationID, "old_upto", oldUpto, "boundary", boundary)
		return
	}

	recentSegs, err := m.store.ListRecentSummaries(ctx, conversationID, m.injectSegments)
	if err != nil {
		slog.Error("summary failed 读取旧段落背景失败", "conv", conversationID, "err", err)
		return
	}
	var bgParts []string
	for _, seg := range recentSegs {
		if s := strings.TrimSpace(seg.Content); s != "" {
			bgParts = append(bgParts, s)
		}
	}
	background := strings.Join(bgParts, "\n")

	fromMsgID := firstMsgID
	if fromMsgID <= 0 {
		fromMsgID = oldUpto + 1
	}
	slog.Info("summary start",
		"conv", conversationID,
		"from_msg_id", fromMsgID,
		"upto_msg_id", boundary,
		"msgs", len(lines),
	)

	summary, err := m.summarizer.Summarize(ctx, background, strings.Join(lines, "\n"))
	if err != nil || strings.TrimSpace(summary) == "" {
		slog.Error("summary failed",
			"conv", conversationID,
			"from_msg_id", fromMsgID,
			"upto_msg_id", boundary,
			"cost_ms", time.Since(t0).Milliseconds(),
			"err", err,
		)
		return
	}

	seg, err := m.store.AppendSummarySegment(ctx, conversationID, fromMsgID, boundary, summary, m.injectSegments)
	if err != nil {
		slog.Error("summary failed 写库失败",
			"conv", conversationID,
			"from_msg_id", fromMsgID,
			"upto_msg_id", boundary,
			"cost_ms", time.Since(t0).Milliseconds(),
			"err", err,
		)
		return
	}

	slog.Info(fmt.Sprintf("summary done 第%d段", seg.Seq),
		"conv", conversationID,
		"seq", seg.Seq,
		"from_msg_id", fromMsgID,
		"upto_msg_id", boundary,
		"len", len([]rune(seg.Content)),
		"cost_ms", time.Since(t0).Milliseconds(),
	)
}

// Wait 等待所有后台摘要任务完成(供单测使用)。
func (m *ContextManager) Wait() {
	if m == nil {
		return
	}
	m.wg.Wait()
}

// WaitContext 在 ctx 截止前等待所有后台摘要任务排空;若 ctx 超时/取消则主动取消在跑任务并尽快返回。
func (m *ContextManager) WaitContext(ctx context.Context) error {
	if m == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		if m.baseCancel != nil {
			m.baseCancel()
		}
		return ctx.Err()
	}
}
