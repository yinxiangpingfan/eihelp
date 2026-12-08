package session

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestDBMsgIDAnchor_RoundTripAndFaultTolerance(t *testing.T) {
	orig := schema.UserMessage("订单 1001 到了吗")
	anchored := AttachDBMsgID(orig, 42)
	if orig.Extra != nil {
		t.Fatal("AttachDBMsgID must not mutate original message")
	}
	got, ok := DBMsgID(anchored)
	if !ok || got != 42 {
		t.Fatalf("want (42, true), got (%d, %v)", got, ok)
	}

	// 三层容错：nil / 无 Extra / 前缀不对 / 非法数字一律返回 (0, false)
	for _, m := range []*schema.Message{
		nil,
		schema.UserMessage("legacy"),
		{Role: schema.User, Extra: map[string]any{ExtraKeyDBMsgID: "bad-12"}},
		{Role: schema.User, Extra: map[string]any{ExtraKeyDBMsgID: "db-notnum"}},
		{Role: schema.User, Extra: map[string]any{ExtraKeyDBMsgID: 123}},
	} {
		if id, ok := DBMsgID(m); ok || id != 0 {
			t.Fatalf("expected (0, false) for %+v, got (%d, %v)", m, id, ok)
		}
	}
}

func TestToLayer2_PreservesUserAndToolCallsCompressesReplyAndLargeTool(t *testing.T) {
	longReply := strings.Repeat("退货规则说明", 30) // 180 runes > 80
	smallTool := `{"order_id":"1001","status":"已签收"}`
	largeTool := strings.Repeat("检索证据原文内容", 50) // 400 runes > 200

	msgs := []*schema.Message{
		AttachDBMsgID(schema.UserMessage("我买的猫爬架订单 1001 什么时候能到？"), 10),
		{
			Role:    schema.Assistant,
			Content: "先帮您查一下订单 1001 的状态。",
			ToolCalls: []schema.ToolCall{
				{ID: "call_1", Function: schema.FunctionCall{Name: "query_order", Arguments: `{"order_id":"1001"}`}},
			},
		},
		schema.ToolMessage(smallTool, "call_1", schema.WithToolName("query_order")),
		{
			Role:    schema.Assistant,
			Content: "",
			ToolCalls: []schema.ToolCall{
				{ID: "call_2", Function: schema.FunctionCall{Name: "query_faq", Arguments: `{"query":"退货"}`}},
			},
		},
		schema.ToolMessage(largeTool, "call_2", schema.WithToolName("query_faq")),
		schema.AssistantMessage(longReply, nil),
	}

	opts := Layer2Options{ReplyMaxChars: 80, ToolMaxChars: 200}
	out := ToLayer2(msgs, opts)

	// 用户原话一字不动且保留锚点
	if out[0].Content != msgs[0].Content {
		t.Fatalf("user message must stay verbatim, got %q", out[0].Content)
	}
	if id, ok := DBMsgID(out[0]); !ok || id != 10 {
		t.Fatalf("user anchor lost in layer2: (%d, %v)", id, ok)
	}
	// 带 ToolCalls 的助手消息必须保留 ToolCalls（防止上游 400 tool_call_id not found）
	if len(out[1].ToolCalls) != 1 || out[1].ToolCalls[0].ID != "call_1" {
		t.Fatalf("assistant ToolCalls must be preserved, got %+v", out[1].ToolCalls)
	}
	// 小工具结果保留原样
	if out[2].Content != smallTool {
		t.Fatalf("small tool result should stay intact, got %q", out[2].Content)
	}
	// 大工具结果压成一行标识
	if !strings.Contains(out[4].Content, "query_faq") || len([]rune(out[4].Content)) > 40 {
		t.Fatalf("large tool result should be replaced with one-line marker, got %q", out[4].Content)
	}
	// 客服长回复截短到 ~80 字
	if len([]rune(out[5].Content)) > 90 || !strings.HasSuffix(out[5].Content, "…[已截短]") {
		t.Fatalf("long assistant reply should be truncated, got %q", out[5].Content)
	}
	// 幂等性：再次渲染结果完全一致
	out2 := ToLayer2(out, opts)
	for i := range out {
		if out2[i].Content != out[i].Content {
			t.Fatalf("ToLayer2 not idempotent at %d: %q vs %q", i, out[i].Content, out2[i].Content)
		}
	}
	// 不可变性：原切片未被修改
	if msgs[5].Content != longReply || msgs[4].Content != largeTool {
		t.Fatal("ToLayer2 mutated original messages")
	}
}

func TestBuildWindow_ThreeLayersWithDoubleAnchors(t *testing.T) {
	longReply := strings.Repeat("详细客服回复内容", 25) // 200 runes
	msgs := []*schema.Message{
		AttachDBMsgID(schema.UserMessage("第1轮：订单1001物流"), 10),
		schema.AssistantMessage(longReply, nil), // id=11 -> 已进摘要
		AttachDBMsgID(schema.UserMessage("第2轮：运费怎么算"), 20),
		schema.AssistantMessage(longReply, nil), // id=21 -> 层2
		AttachDBMsgID(schema.UserMessage("第3轮：现在能退吗"), 30),
		schema.AssistantMessage(longReply, nil), // id=31 -> 层1
	}

	opts := Layer2Options{ReplyMaxChars: 40, ToolMaxChars: 100}
	// summary_upto=19（第1轮已进摘要），layer1_from=29（第2轮在层2，第3轮在层1）
	win := BuildWindow(msgs, 19, 29, 100000, opts)
	if len(win) != 4 {
		t.Fatalf("want 4 messages (turn 2 + turn 3), got %d", len(win))
	}
	// 第2轮客服回复应被半压
	if !strings.HasSuffix(win[1].Content, "…[已截短]") {
		t.Fatalf("expected turn 2 assistant reply compressed in layer2, got %q", win[1].Content)
	}
	// 第3轮客服回复应原样保真
	if win[3].Content != longReply {
		t.Fatalf("expected turn 3 assistant reply verbatim in layer1, got %q", win[3].Content)
	}
}

func TestBuildWindow_LegacySessionWithoutAnchorsAndSingleHugeMessageFallback(t *testing.T) {
	legacy := []*schema.Message{
		schema.UserMessage("旧会话问题1"),
		schema.AssistantMessage("旧会话回答1", nil),
		schema.UserMessage("旧会话问题2"),
	}
	// 老会话没有锚点，即便 summaryUpto>0 也退化为纯 token 裁剪而不丢空
	win := BuildWindow(legacy, 50, 80, 100000, DefaultLayer2Options())
	if len(win) != 3 {
		t.Fatalf("legacy session should degrade to full slice under ample budget, got %d", len(win))
	}

	// 单条超大消息超预算时仍保留最新消息，绝不返空
	huge := []*schema.Message{AttachDBMsgID(schema.UserMessage(strings.Repeat("日志", 500)), 100)}
	win2 := BuildWindow(huge, 0, 0, 10, DefaultLayer2Options())
	if len(win2) != 1 {
		t.Fatalf("single huge message must not return empty window, got %d", len(win2))
	}
}

func TestComputeLayer1Degrade_MovesAnchorByBatchAndPreservesAssistantOfDegradedTurns(t *testing.T) {
	reply := strings.Repeat("很长的客服答复", 30) // ~210 tokens
	var msgs []*schema.Message
	for turn := 1; turn <= 6; turn++ {
		uid := int64(turn * 10)
		msgs = append(msgs,
			AttachDBMsgID(schema.UserMessage("第"+string(rune('0'+turn))+"轮提问"), uid),
			schema.AssistantMessage(reply, nil),
		)
	}
	// 6 轮合计约 1300 tokens；设 layer1Budget=700，应降级最老一批并至少留最近 2 轮
	newAnchor, l1Tokens, degraded := ComputeLayer1Degrade(msgs, 0, 700)
	if !degraded {
		t.Fatalf("expected degrade when l1Tokens=%d > 700", l1Tokens)
	}
	// 新锚点应等于保留起点的 userMsgID - 1（如保留从 id=40 起则锚点为 39），
	// 确保第 3 轮的 assistant（DB id=31）落在 id <= 39 内，摘要不漏回复！
	if newAnchor != 39 && newAnchor != 49 {
		t.Fatalf("unexpected new layer1 anchor %d (want 39 or 49 = keepStartUserID - 1)", newAnchor)
	}
	// 层 2 token 计算应对降级后的那段有效
	l2Tokens := EstimateLayer2Tokens(msgs, 0, newAnchor, DefaultLayer2Options())
	if l2Tokens <= 0 {
		t.Fatalf("expected positive layer2 tokens after degrade, got %d", l2Tokens)
	}
}

func TestTrimHistory_PreservesAtomicReActTurnNeverOrphansTool(t *testing.T) {
	msgs := []*schema.Message{
		schema.UserMessage("第1轮问题"),
		schema.AssistantMessage("第1轮回答", nil),
		schema.UserMessage("第2轮查订单"),
		{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{
				{ID: "c1", Function: schema.FunctionCall{Name: "query_order", Arguments: `{"order_id":"1001"}`}},
				{ID: "c2", Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_id":"1001"}`}},
			},
		},
		schema.ToolMessage(strings.Repeat("大块工具返回", 30), "c1", schema.WithToolName("query_order")),
		schema.ToolMessage(strings.Repeat("大块物流返回", 30), "c2", schema.WithToolName("query_logistics")),
	}
	// 极小预算下，必须完整保留最新整轮 [User, Assistant(ToolCalls), Tool(c1), Tool(c2)]，绝不能只剩孤立 Tool！
	trimmed := TrimHistory(msgs, 50)
	if len(trimmed) != 4 || trimmed[0].Role != schema.User || trimmed[1].Role != schema.Assistant || trimmed[2].Role != schema.Tool || trimmed[3].Role != schema.Tool {
		t.Fatalf("TrimHistory broke atomic ReAct turn: len=%d roles=%v", len(trimmed), trimmed)
	}
}

func TestCompressToolResult_IdempotentAtMinConfigBound(t *testing.T) {
	raw := strings.Repeat("政策条文", 100)
	once := CompressToolResult("query_logistics", raw, 20)
	twice := CompressToolResult("query_logistics", once, 20)
	if once != twice {
		t.Fatalf("CompressToolResult not idempotent at ToolMaxChars=20: %q vs %q", once, twice)
	}
}
