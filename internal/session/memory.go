package session

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/cloudwego/eino/schema"
)

const (
	// ExtraKeyDBMsgID 挂在用户消息 Extra 上的 MySQL 主键锚点("db-<id>")。
	// 经核查 eino-ext/libs/acl/openai 不会把自定义 Extra 序列化进请求体,零前缀缓存干扰。
	ExtraKeyDBMsgID = "db_msg_id"
	// ExtraKeyTurnCtx 挂在本轮合成材料消息 Extra 上的哨兵标记(不改 Name,避免扰动请求字节)。
	ExtraKeyTurnCtx = "turn_ctx"

	dbIDPrefix         = "db-"
	truncatedSuffix    = "…[已截短]"
	degradeTargetRatio = 0.7
	minLayer1KeepTurns = 2
)

// Layer2Options 控制层 2(半压形态)的规则裁剪参数。
type Layer2Options struct {
	ReplyMaxChars int // 客服回复保留开头字数,默认 80
	ToolMaxChars  int // 工具结果超过此字数替换为一行标识,默认 200
}

func DefaultLayer2Options() Layer2Options {
	return Layer2Options{ReplyMaxChars: 80, ToolMaxChars: 200}
}

func (o Layer2Options) normalized() Layer2Options {
	if o.ReplyMaxChars <= 0 {
		o.ReplyMaxChars = 80
	}
	if o.ToolMaxChars <= 0 {
		o.ToolMaxChars = 200
	}
	return o
}

// CloneMessage 浅拷贝消息及其 Extra / ToolCalls 切片,保证分层渲染绝不修改 State 原件。
func CloneMessage(m *schema.Message) *schema.Message {
	if m == nil {
		return nil
	}
	cp := *m
	if len(m.ToolCalls) > 0 {
		cp.ToolCalls = slices.Clone(m.ToolCalls)
	}
	if len(m.Extra) > 0 {
		cp.Extra = make(map[string]any, len(m.Extra))
		for k, v := range m.Extra {
			cp.Extra[k] = v
		}
	}
	return &cp
}

// AttachDBMsgID 返回带上 db-<id> 锚点的新消息副本(不修改原消息)。
func AttachDBMsgID(m *schema.Message, msgID int64) *schema.Message {
	if m == nil || msgID <= 0 {
		return CloneMessage(m)
	}
	cp := CloneMessage(m)
	if cp.Extra == nil {
		cp.Extra = make(map[string]any, 1)
	}
	cp.Extra[ExtraKeyDBMsgID] = dbIDPrefix + strconv.FormatInt(msgID, 10)
	return cp
}

// DBMsgID 从消息 Extra 反解 MySQL 主键 id;三层容错(无 Extra / 前缀不对 / 非法整数)一律返回 (0, false)。
func DBMsgID(m *schema.Message) (int64, bool) {
	if m == nil || len(m.Extra) == 0 {
		return 0, false
	}
	raw, ok := m.Extra[ExtraKeyDBMsgID].(string)
	if !ok || !strings.HasPrefix(raw, dbIDPrefix) {
		return 0, false
	}
	id, err := strconv.ParseInt(raw[len(dbIDPrefix):], 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// MarkTurnContext 把本轮合成材料消息打上哨兵标记(仅写 Extra,不改 Name)。
func MarkTurnContext(m *schema.Message) *schema.Message {
	if m == nil {
		return nil
	}
	cp := CloneMessage(m)
	if cp.Extra == nil {
		cp.Extra = make(map[string]any, 1)
	}
	cp.Extra[ExtraKeyTurnCtx] = true
	return cp
}

// IsTurnContext 判断消息是否为本轮注入的合成材料块(便于 model_ctx 日志摘出计数)。
func IsTurnContext(m *schema.Message) bool {
	if m == nil || len(m.Extra) == 0 {
		return false
	}
	v, ok := m.Extra[ExtraKeyTurnCtx].(bool)
	return ok && v
}

// CompressReply 把客服答复截短为开头 maxChars 字;幂等。
func CompressReply(text string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 80
	}
	if strings.HasSuffix(text, truncatedSuffix) {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}
	return string(runes[:maxChars]) + truncatedSuffix
}

// CompressToolResult 按长度分流工具结果:小块(如订单字段)原样留着,大块(如检索证据)换成一行标识;幂等。
func CompressToolResult(toolName, text string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 200
	}
	if strings.HasPrefix(text, "[工具 ") && strings.HasSuffix(text, "字]") {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}
	name := strings.TrimSpace(toolName)
	if name == "" {
		name = "tool"
	}
	return fmt.Sprintf("[工具 %s 结果已省略，原长 %d 字]", name, len(runes))
}

// ToLayer2 把一批消息渲染成层 2 半压形态:用户原话不动、客服正文截短(ToolCalls 原样保留防 400)、
// 大块工具结果换一行标识、清除历史思考链 ReasoningContent。纯函数、幂等、不修改入参。
func ToLayer2(msgs []*schema.Message, opts Layer2Options) []*schema.Message {
	opts = opts.normalized()
	out := make([]*schema.Message, 0, len(msgs))
	for _, m := range msgs {
		if m == nil {
			continue
		}
		cp := CloneMessage(m)
		cp.ReasoningContent = ""
		switch cp.Role {
		case schema.Assistant:
			if cp.Content != "" {
				cp.Content = CompressReply(cp.Content, opts.ReplyMaxChars)
			}
		case schema.Tool:
			if cp.Content != "" {
				cp.Content = CompressToolResult(cp.ToolName, cp.Content, opts.ToolMaxChars)
			}
		}
		out = append(out, cp)
	}
	return out
}

// StripDanglingToolCalls 清理历史消息里未匹配到对应 Tool 回复的悬空 Assistant(ToolCalls) 消息,
// 防止因异常中断或步数上限残留导致的 400(tool_call_id not found)。
func StripDanglingToolCalls(msgs []*schema.Message) []*schema.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]*schema.Message, 0, len(msgs))
	for i := 0; i < len(msgs); {
		m := msgs[i]
		if m == nil {
			i++
			continue
		}
		if m.Role == schema.Assistant && len(m.ToolCalls) > 0 {
			needed := make(map[string]bool, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				if tc.ID != "" {
					needed[tc.ID] = true
				}
			}
			j := i + 1
			matched := 0
			for j < len(msgs) && msgs[j] != nil && msgs[j].Role == schema.Tool {
				if needed[msgs[j].ToolCallID] {
					matched++
				}
				j++
			}
			if len(needed) > 0 && matched < len(needed) {
				// 跳过这组未闭环的悬空 tool_calls 及其不完整的 tool 碎片
				i = j
				continue
			}
			out = append(out, msgs[i:j]...)
			i = j
			continue
		}
		if m.Role == schema.Tool {
			// 孤立无主的 Tool 消息直接丢弃
			i++
			continue
		}
		out = append(out, m)
		i++
	}
	return out
}

// indexAfterAnchor 返回第一条 db_msg_id > boundary 的 User 消息下标。
// 若 boundary <= 0 返回 0;若整个列表里没有任何带锚点的老会话消息,也退化返回 0(兼容旧会话);
// 若存在带锚点消息但全都 <= boundary,返回 len(msgs)。
func indexAfterAnchor(msgs []*schema.Message, boundary int64) int {
	if boundary <= 0 || len(msgs) == 0 {
		return 0
	}
	seenAnchor := false
	for i, m := range msgs {
		if m == nil || m.Role != schema.User {
			continue
		}
		id, ok := DBMsgID(m)
		if !ok {
			continue
		}
		seenAnchor = true
		if id > boundary {
			return i
		}
	}
	if !seenAnchor {
		return 0
	}
	return len(msgs)
}

// BuildWindow 按双锚点从全量历史现拼滑窗(层 2 半压 + 层 1 原文)并用 token 上限兜底:
//   - id <= summaryUpto: 已进摘要,不进入窗口
//   - summaryUpto < id <= layer1From: 层 2 半压渲染
//   - id > layer1From: 层 1 原样保留
//
// 纯函数,只在调模型前调用,绝不修改 State 里的全量历史。
func BuildWindow(msgs []*schema.Message, summaryUpto, layer1From int64, maxTokens int, opts Layer2Options) []*schema.Message {
	if len(msgs) == 0 {
		return nil
	}
	start := indexAfterAnchor(msgs, summaryUpto)
	if start >= len(msgs) {
		return nil
	}
	active := msgs[start:]

	var rendered []*schema.Message
	if layer1From > summaryUpto {
		split := indexAfterAnchor(active, layer1From)
		if split > 0 {
			rendered = append(rendered, ToLayer2(active[:split], opts)...)
		}
		for _, m := range active[split:] {
			if m != nil {
				rendered = append(rendered, CloneMessage(m))
			}
		}
	} else {
		rendered = make([]*schema.Message, 0, len(active))
		for _, m := range active {
			if m != nil {
				rendered = append(rendered, CloneMessage(m))
			}
		}
	}

	rendered = StripDanglingToolCalls(rendered)
	if maxTokens <= 0 || len(rendered) == 0 {
		return rendered
	}
	trimmed := TrimHistory(rendered, maxTokens)
	if len(trimmed) == 0 {
		return rendered
	}
	return trimmed
}

// ComputeLayer1Degrade 检查层 1(id > currentLayer1From)实际 token 用量。
// 若超过 layer1Budget,按完整轮次从最老处降级一批(下压至 ~70% 水位,至少保留最近 2 轮原文),
// 返回新的 layer1_from_msg_id(= 保留起点用户消息 id - 1,确保被降级轮次的助手回复也被归入 <= layer1_from)。
func ComputeLayer1Degrade(msgs []*schema.Message, currentLayer1From int64, layer1Budget int) (newAnchor int64, layer1Tokens int, degraded bool) {
	start := indexAfterAnchor(msgs, currentLayer1From)
	if start >= len(msgs) {
		return currentLayer1From, 0, false
	}
	l1 := msgs[start:]
	layer1Tokens = EstimateMessagesTokens(l1)
	if layer1Budget <= 0 || layer1Tokens <= layer1Budget {
		return currentLayer1From, layer1Tokens, false
	}

	type turnPos struct {
		idx   int
		msgID int64
	}
	var turns []turnPos
	for i, m := range l1 {
		if m != nil && m.Role == schema.User {
			if id, ok := DBMsgID(m); ok {
				turns = append(turns, turnPos{idx: i, msgID: id})
			}
		}
	}
	if len(turns) <= minLayer1KeepTurns {
		return currentLayer1From, layer1Tokens, false
	}

	target := int(float64(layer1Budget) * degradeTargetRatio)
	if target < 1 {
		target = 1
	}
	maxDropTurns := len(turns) - minLayer1KeepTurns
	chosenKeepTurn := 0
	for drop := 1; drop <= maxDropTurns; drop++ {
		chosenKeepTurn = drop
		rem := l1[turns[drop].idx:]
		if EstimateMessagesTokens(rem) <= target {
			break
		}
	}
	candidate := turns[chosenKeepTurn].msgID - 1
	if candidate <= currentLayer1From {
		return currentLayer1From, layer1Tokens, false
	}
	return candidate, layer1Tokens, true
}

// EstimateLayer2Tokens 计算当前层 2(summaryUpto < id <= layer1From)半压渲染后的实际 token 占用。
func EstimateLayer2Tokens(msgs []*schema.Message, summaryUpto, layer1From int64, opts Layer2Options) int {
	if layer1From <= summaryUpto || len(msgs) == 0 {
		return 0
	}
	start := indexAfterAnchor(msgs, summaryUpto)
	if start >= len(msgs) {
		return 0
	}
	active := msgs[start:]
	split := indexAfterAnchor(active, layer1From)
	if split <= 0 {
		return 0
	}
	return EstimateMessagesTokens(ToLayer2(active[:split], opts))
}

// SummaryLine 返回供 coref / 意图识别历史文本使用的单行摘要前缀;无摘要返回空串。
func SummaryLine(summary string) string {
	s := strings.TrimSpace(summary)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	return "(早前对话摘要: " + strings.Join(cleaned, "；") + ")"
}

// SummaryBlock 返回供主力 Agent 合成材料消息使用的摘要块文本(绝不单独占 SystemMessage);无摘要返回空串。
func SummaryBlock(summary string) string {
	s := strings.TrimSpace(summary)
	if s == "" {
		return ""
	}
	return "## 早前对话摘要（更早轮次已压缩，其中事实可信）\n" + s
}
