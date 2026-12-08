package graph

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

const (
	refundJudgeHint = "\n\n## 退款/售后判定任务（仅本轮）\n" +
		"下面给出该订单的真实数据与检索到的退换货/售后政策证据。请只结合这两份依据判断这一单能不能办理退款或售后：\n" +
		"- 若符合退款条件：调用 submit_refund 工具（传入该订单号），并用简洁中文说明这一单可以申请退款及政策依据，引导用户在下方表单选择退款原因提交；\n" +
		"- 若不符合退款条件或属于维修/换新/政策不明确：不要调用 submit_refund，清楚说明原因并告知可联系人工客服进一步确认；\n" +
		"- 严格依据检索证据与订单数据作答，严禁编造政策条款、天数或金额；退款时效统一表述为「以平台售后规则为准」。\n" +
		"## 订单数据\n"
	noPolicyEvidenceHint   = "\n\n## 政策证据说明\n本轮未在知识库中检索到与该订单直接匹配的退换货/售后条款，严禁凭记忆编造政策数字或条件；请结合订单状态如实说明当前无法自动确认条款，并建议联系人工客服核实。\n"
	maxPolicyCitations     = 10
	policySearchTimeout    = 25 * time.Second
	policyEvidenceStrongAt = float32(0.30)
)

// PolicySearcher 抽象退款/售后子流程的多路政策检索(复用 kb.Retriever 的 hybrid_rerank)。
type PolicySearcher interface {
	SearchHybridRerank(ctx context.Context, query string) ([]kb.VectorHit, error)
}

var explicitOrderRe = regexp.MustCompile(`(?:订单号?|单号)\s*[:：#]?\s*(\d{4,})`)

// extractOrderID 从中文或混合问句中提取订单号:
//  1. 优先匹配显式线索「订单/订单号/单号 + 数字」;
//  2. 兜底扫描 4+ 位连续数字时,排除紧邻英文字母/型号/运单号(SF12345/MH-1000)、小数金额(1001.5)、
//     日期年份(2026年/2026-)、11 位手机号(138...)和连字符手机号(138-0013-8000);
//  3. 存在多个候选时优先返回属于当前用户(OwnsOrder)的单号。
func extractOrderID(text, userID string) string {
	if matches := explicitOrderRe.FindAllStringSubmatch(text, -1); len(matches) > 0 {
		for _, m := range matches {
			if len(m) > 1 && tools.OwnsOrder(userID, m[1]) {
				return m[1]
			}
		}
		return matches[0][1]
	}

	runes := []rune(text)
	var cands []string
	for i := 0; i < len(runes); {
		if runes[i] < '0' || runes[i] > '9' {
			i++
			continue
		}
		start := i
		for i < len(runes) && runes[i] >= '0' && runes[i] <= '9' {
			i++
		}
		seg := string(runes[start:i])
		if len(seg) < 4 || (len(seg) == 11 && seg[0] == '1') {
			continue
		}
		if isNonOrderNumericContext(runes, start, i) {
			continue
		}
		cands = append(cands, seg)
	}
	if len(cands) == 0 {
		return ""
	}
	for _, c := range cands {
		if tools.OwnsOrder(userID, c) {
			return c
		}
	}
	return cands[0]
}

func isNonOrderNumericContext(runes []rune, start, end int) bool {
	if start > 0 {
		prev := runes[start-1]
		// 紧邻英文字母、小数点或型号/手机号连字符(如 SF123456、MH-1000、1001.5、138-0013-8000)
		if isASCIILetter(prev) || prev == '.' || prev == '-' || prev == '/' {
			return true
		}
	}
	if end < len(runes) {
		next := runes[end]
		if isASCIILetter(next) || next == '.' || next == '-' || next == '/' || next == '年' || next == '月' || next == '日' || next == '元' || next == '块' {
			return true
		}
	}
	return false
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r > unicode.MaxASCII && false)
}

// fetchOrder 是退款/售后确定性子流程第一步:
// 抽取或接收 resume 回填的订单号并校验 OwnsOrder;若缺单号或报的不是本人单,
// 触发 Eino StatefulInterrupt 暂停并把用户订单列表发给前端点选。
// 纪律: StatefulInterrupt 之前只执行纯只读操作(resume 时本节点从头重跑,必须幂等安全)。
func (n *nodeRuntime) fetchOrder(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var convID int64
	var userID, stateOrderID, resolvedQuery, rawQuery string
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		convID, userID, stateOrderID, resolvedQuery, rawQuery = s.ConversationID, s.UserID, s.OrderID, s.ResolvedQuery, s.RawQuery
		return nil
	}); err != nil {
		return nil, err
	}

	oid := strings.TrimSpace(stateOrderID)
	isResume, hasData, resumedOID := compose.GetResumeContext[string](ctx)
	if isResume && hasData {
		oid = strings.TrimSpace(resumedOID)
	} else if oid == "" {
		oid = extractOrderID(resolvedQuery, userID)
		if oid == "" {
			oid = extractOrderID(rawQuery, userID)
		}
	}

	if !tools.OwnsOrder(userID, oid) {
		orders := tools.ListUserOrders(userID)
		_, hasLocal, prev := compose.GetInterruptState[*fetchOrderInterruptState](ctx)
		attempt := 1
		if hasLocal && prev != nil {
			attempt = prev.Attempt + 1
		}
		return nil, compose.StatefulInterrupt(ctx,
			&InterruptPayload{
				Kind:           InterruptKindSelectOrder,
				ConversationID: convID,
				Orders:         orders,
			},
			&fetchOrderInterruptState{UserID: userID, Attempt: attempt},
		)
	}

	snap := tools.OrderSnapshot(oid)
	err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.OrderID = oid
		s.OrderData = &snap
		if s.Trace == nil {
			s.Trace = map[string]any{}
		}
		s.Trace["fetch_order"] = map[string]any{
			"order_id": oid,
			"status":   snap.Status,
		}
		return nil
	})
	return &TurnSignal{}, err
}

// retrievePolicy 是退款/售后子流程第二步:
// 1. 拼入订单状态构造种子问句,经 QueryExpander 泛化成 3 条查询(检索侧现查现用,库里只留一份);
// 2. 并发执行各条 hybrid_rerank 检索(带节点超时),按 chunk ID(零 ID 按 QA 内容)保留最高 RerankScore 去重合并;
// 3. 头尾排布后拼编号证据与引用,与订单数据一起注入 main_agent(不过 confidence_check 闸)。
func (n *nodeRuntime) retrievePolicy(ctx context.Context, _ *TurnSignal) (*TurnSignal, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var resolvedQuery, rawQuery string
	var orderData *tools.OrderOutput
	if err := compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		resolvedQuery, rawQuery = s.ResolvedQuery, s.RawQuery
		if s.OrderData != nil {
			cp := *s.OrderData
			orderData = &cp
		}
		return nil
	}); err != nil {
		return nil, err
	}

	base := strings.TrimSpace(resolvedQuery)
	if base == "" {
		base = strings.TrimSpace(rawQuery)
	}
	seed := base
	if orderData != nil && strings.TrimSpace(orderData.Status) != "" {
		seed = strings.TrimSpace(base + " " + orderData.Status)
	}

	queries := []string{seed}
	if n.expander != nil && seed != "" {
		if expanded := n.expander.Expand(ctx, seed); len(expanded) > 0 {
			queries = expanded
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	ranked, searchErrs, err := n.searchPolicyQueries(ctx, queries)
	if err != nil {
		return nil, err
	}
	citations, evidence := formatPolicyEvidence(ranked)

	cb := callbacksFromContext(ctx)
	aborted := len(citations) > 0 && cb.OnCitations != nil && !cb.OnCitations(cloneCitations(citations))

	strongEnough := len(ranked) > 0 && ranked[0].RerankScore >= policyEvidenceStrongAt

	err = compose.ProcessState[*ConversationState](ctx, func(_ context.Context, s *ConversationState) error {
		s.Evidence = evidence
		s.Citations = citations
		s.EvidenceStrong = strongEnough
		s.RetrievedSearched = true
		s.RetrievedSnapshot = kb.SnapshotFromHits(ranked, kb.DefaultSnapshotTopN)
		if s.Trace == nil {
			s.Trace = map[string]any{}
		}
		traceEntry := map[string]any{
			"queries": slices.Clone(queries),
			"hits":    len(citations),
		}
		if searchErrs > 0 {
			traceEntry["search_errors"] = searchErrs
		}
		s.Trace["retrieve_policy"] = traceEntry
		if aborted {
			s.Aborted = true
		}
		return nil
	})
	return &TurnSignal{}, err
}

func (n *nodeRuntime) searchPolicyQueries(ctx context.Context, queries []string) ([]kb.VectorHit, int, error) {
	if n.policy == nil || len(queries) == 0 {
		return nil, 0, nil
	}
	searchCtx, cancel := context.WithTimeout(ctx, policySearchTimeout)
	defer cancel()

	type queryOut struct {
		hits []kb.VectorHit
		err  error
	}
	results := make([]queryOut, len(queries))
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Add(1)
		go func(idx int, text string) {
			defer wg.Done()
			hits, err := n.policy.SearchHybridRerank(searchCtx, text)
			results[idx] = queryOut{hits: hits, err: err}
		}(i, q)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}

	merged := make(map[string]kb.VectorHit)
	searchErrs := 0
	for i, r := range results {
		if r.err != nil {
			searchErrs++
			slog.Warn("退款子流程政策检索单条失败,继续其余查询", "query", queries[i], "err", r.err)
			continue
		}
		for _, h := range r.hits {
			key := policyHitKey(h)
			cur, ok := merged[key]
			if !ok || h.RerankScore > cur.RerankScore {
				merged[key] = h
			}
		}
	}

	ranked := make([]kb.VectorHit, 0, len(merged))
	for _, h := range merged {
		ranked = append(ranked, h)
	}
	slices.SortStableFunc(ranked, func(a, b kb.VectorHit) int {
		if c := cmp.Compare(b.RerankScore, a.RerankScore); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.Question, b.Question)
	})
	if len(ranked) > maxPolicyCitations {
		ranked = ranked[:maxPolicyCitations]
	}
	return ranked, searchErrs, nil
}

func policyHitKey(h kb.VectorHit) string {
	if h.ID > 0 {
		return "id:" + strconv.FormatInt(h.ID, 10)
	}
	return "qa:" + h.Question + "\x00" + h.Answer
}

func formatPolicyEvidence(ranked []kb.VectorHit) ([]tools.Citation, string) {
	if len(ranked) == 0 {
		return nil, ""
	}
	arranged := kb.ArrangeHeadTail(ranked)
	citations := make([]tools.Citation, len(arranged))
	var evBuf strings.Builder
	for i, h := range arranged {
		sp := h.SectionPath
		if sp == "" {
			sp = h.Category
		}
		citations[i] = tools.Citation{
			N:           i + 1,
			ID:          h.ID,
			SectionPath: sp,
			Question:    h.Question,
			Answer:      h.Answer,
			ContentType: h.ContentType,
		}
		if i > 0 {
			evBuf.WriteByte('\n')
		}
		fmt.Fprintf(&evBuf, "[%d] %s: %s", i+1, h.Question, h.Answer)
	}
	return citations, evBuf.String()
}

// interceptSubmitRefund 在 agent_tools 节点拦截 submit_refund:
// 1. 校验 OwnsOrder(防越权后门),非本人单拒绝并给出订单选择器;
// 2. 若退款子流程已锁定单号(lockedOrderID),拒绝模型幻觉替用户提交另一笔未核验订单;
// 3. 通过校验后不直接写库,转为前端 refund_form 卡片(预填单号 + 固定 5 类原因枚举)。
func interceptSubmitRefund(tc schema.ToolCall, userID, lockedOrderID string) (content string, action *SuggestedAction, notOwned bool, status ToolStatusEvent) {
	var in tools.SubmitRefundInput
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &in); err != nil {
		msg := "参数解析失败，请确认要申请退款的订单号后再发起"
		return msg, nil, false, ToolStatusEvent{ToolCallID: tc.ID, Name: tc.Function.Name, Status: "error", Message: msg}
	}
	oid := strings.TrimSpace(in.OrderID)
	if !tools.OwnsOrder(userID, oid) {
		msg := "没有找到当前用户的这笔订单，本次不发起退款。请如实告知用户未查到该订单，并让用户从下方列出的订单里选一笔，不要再调用任何工具。"
		return msg, nil, true, ToolStatusEvent{ToolCallID: tc.ID, Name: tc.Function.Name, Status: "error", Message: "订单不属于当前用户"}
	}
	if locked := strings.TrimSpace(lockedOrderID); locked != "" && oid != locked {
		msg := fmt.Sprintf("本轮已核验并锁定订单 %s，不能替用户提交未核验的订单 %s。请仅针对订单 %s 判定并调用 submit_refund。", locked, oid, locked)
		return msg, nil, false, ToolStatusEvent{ToolCallID: tc.ID, Name: tc.Function.Name, Status: "error", Message: "与已锁定订单不一致"}
	}
	action = &SuggestedAction{
		Type: ActionRefundForm,
		RefundDraft: &RefundActionDraft{
			OrderID: oid,
			Reason:  strings.TrimSpace(in.Reason),
			Reasons: slices.Clone(tools.RefundReasons),
		},
	}
	content = "已将「提交退款申请」表单交给用户确认并选择退款原因（后端尚未直接退款或写库）。请用简洁中文一句话告知用户这一单符合退款条件并简述依据，引导用户在下方表单提交，不要再调用任何工具。"
	return content, action, false, ToolStatusEvent{
		ToolCallID: tc.ID, Name: tc.Function.Name, Status: "ok", Output: content,
	}
}
