package graph

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
)

// 九类封闭意图集合(ch08 正式版:在 ch06 八类基础上新增「人工」→ business 直通主力 Agent 建工单确认流)。
const (
	IntentLogistics = "物流"
	IntentOrder     = "订单"
	IntentProduct   = "商品咨询"
	IntentRefund    = "退款退货"
	IntentAfterSale = "售后"
	IntentComplaint = "投诉"
	IntentHuman     = "人工"
	IntentChitchat  = "闲聊"
	IntentOther     = "其他"
)

// 五个确定性出口(写死在代码里,与 Graph 条件边一一对应)。
const (
	RouteKnowledge   = "knowledge"
	RouteRefundFlow  = "refund_flow"
	RouteBusiness    = "business"
	RouteComplaint   = "complaint"
	RouteScriptReply = "script_reply"
	// RouteChitchat 保留为 RouteScriptReply 别名,兼容既有测试引用。
	RouteChitchat = RouteScriptReply
)

// IntentToRoute 是九类意图到五出口的单一来源映射表。
// 任何未登记的空/未知值通过 RouteForIntent 保守回落到 RouteBusiness(例如未配置分类器时)。
var IntentToRoute = map[string]string{
	IntentProduct:   RouteKnowledge,
	IntentRefund:    RouteRefundFlow,
	IntentAfterSale: RouteRefundFlow,
	IntentLogistics: RouteBusiness,
	IntentOrder:     RouteBusiness,
	IntentHuman:     RouteBusiness,
	IntentComplaint: RouteComplaint,
	IntentChitchat:  RouteScriptReply,
	IntentOther:     RouteScriptReply,
}

// RouteForIntent 把意图映射到五出口之一;未登记值保守归 RouteBusiness。
func RouteForIntent(intent string) string {
	if route, ok := IntentToRoute[strings.TrimSpace(intent)]; ok {
		return route
	}
	return RouteBusiness
}

// IsValidIntent 判断是否为九类封闭意图之一。
func IsValidIntent(intent string) bool {
	_, ok := IntentToRoute[strings.TrimSpace(intent)]
	return ok
}

// IntentResult 是意图分类节点的输出(强制 JSON 仅含 intent 与 confidence 两字段)。
type IntentResult struct {
	Intent     string  `json:"intent"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"-"`
	Fallback   bool    `json:"-"`
}

// IntentClassifier 抽象意图分类器,便于单测注入 stub。
type IntentClassifier interface {
	Classify(ctx context.Context, query, history string) IntentResult
}

// LLMIntentClassifier 用 ch08 九类意图 Prompt 调用模型判意图。
// 解析失败、越界标签或上游异常一律归「其他」(confidence=0.0, Fallback=true),不硬塞进业务意图。
type LLMIntentClassifier struct {
	Model     model.BaseChatModel
	Templates *prompt.Templates
}

func (c LLMIntentClassifier) Classify(ctx context.Context, query, history string) IntentResult {
	q := strings.TrimSpace(query)
	if q == "" || c.Model == nil || c.Templates == nil || c.Templates.Intent == nil {
		return IntentResult{Intent: IntentOther, Confidence: 0, Fallback: true, Reason: "classifier_unavailable"}
	}
	msgs, err := c.Templates.Intent.Format(ctx, c.Templates.IntentVars(q, history))
	if err != nil {
		slog.Warn("意图模板渲染失败,归入其他", "err", err)
		return IntentResult{Intent: IntentOther, Confidence: 0, Fallback: true, Reason: "template_error"}
	}
	resp, err := c.Model.Generate(ctx, msgs)
	if err != nil || resp == nil {
		if ctx.Err() == nil {
			slog.Warn("意图识别调用失败,归入其他", "err", err)
		}
		return IntentResult{Intent: IntentOther, Confidence: 0, Fallback: true, Reason: "model_error"}
	}
	return ParseIntentJSON(resp.Content)
}

// ParseIntentJSON 解析模型返回的意图 JSON({"intent":"...","confidence":0.95},兼容代码块围栏),
// 非法 JSON 或未知标签一律兜底归「其他」(confidence=0.0)。
func ParseIntentJSON(raw string) IntentResult {
	clean := stripCodeFence(raw)
	if clean == "" {
		return IntentResult{Intent: IntentOther, Confidence: 0, Fallback: true, Reason: "empty_response"}
	}
	var parsed struct {
		Intent     string  `json:"intent"`
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal([]byte(clean), &parsed); err != nil {
		return IntentResult{Intent: IntentOther, Confidence: 0, Fallback: true, Reason: "invalid_json"}
	}
	intent := strings.TrimSpace(parsed.Intent)
	if !IsValidIntent(intent) {
		return IntentResult{Intent: IntentOther, Confidence: 0, Fallback: true, Reason: "unknown_intent"}
	}
	conf := parsed.Confidence
	if conf < 0 {
		conf = 0
	} else if conf > 1 {
		conf = 1
	}
	return IntentResult{
		Intent:     intent,
		Confidence: conf,
	}
}

func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if idx := strings.LastIndex(s, "```"); idx >= 0 {
			s = s[:idx]
		}
		s = strings.TrimSpace(s)
	}
	// 兜底提取最外层 JSON 对象
	if start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}'); start >= 0 && end > start {
		return strings.TrimSpace(s[start : end+1])
	}
	return s
}
