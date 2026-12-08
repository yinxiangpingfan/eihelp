package graph

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

type memCheckpointStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memCheckpointStore) Get(_ context.Context, id string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[id]
	return b, ok, nil
}

func (m *memCheckpointStore) Set(_ context.Context, id string, val []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	m.data[id] = cp
	return nil
}

func (m *memCheckpointStore) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, id)
	return nil
}

type seqReplyModel struct {
	mu      sync.Mutex
	replies []*schema.Message
	idx     int
}

func (s *seqReplyModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	s.mu.Lock()
	msg := schema.AssistantMessage("ok", nil)
	if s.idx < len(s.replies) {
		msg = s.replies[s.idx]
		s.idx++
	}
	s.mu.Unlock()
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}

type fixedIntentClassifier struct {
	res IntentResult
}

func (f fixedIntentClassifier) Classify(_ context.Context, _, _ string) IntentResult { return f.res }

func TestAssembleAgentMessages_FixedOrderAndPrefixCacheStability(t *testing.T) {
	baseMsgs := []*schema.Message{
		session.AttachDBMsgID(schema.UserMessage("第1轮：买了个猫爬架订单1001"), 10),
		schema.AssistantMessage(strings.Repeat("已为您查询订单1001的详细状态说明", 10), nil),
		session.AttachDBMsgID(schema.UserMessage("第2轮：这个猫爬架能退吗？"), 20),
	}
	s := &ConversationState{
		ConversationID:   99,
		SystemPrompt:     "你是静态系统提示词（永不改变）",
		Summary:          "用户之前查过订单1001猫爬架。",
		SummaryUptoMsgID: 0,
		Layer1FromMsgID:  19, // 第1轮在层2，第2轮在层1
		Route:            RouteRefundFlow,
		Evidence:         "[1] 退货政策: 签收7天内可退。",
		OrderData:        &tools.OrderOutput{OrderID: "1001", Status: "已签收"},
		Messages:         baseMsgs,
	}

	step1 := assembleAgentMessages(s, 5650, session.DefaultLayer2Options(), false, "")
	if len(step1) != 5 {
		t.Fatalf("want [Sys, L2User, L2Assistant, L1User, TurnCtx] (5 msgs), got %d", len(step1))
	}
	// 1. 只有一条 SystemMessage，且内容一字未改
	sysCount := 0
	for _, m := range step1 {
		if m.Role == schema.System {
			sysCount++
		}
	}
	if sysCount != 1 || step1[0].Role != schema.System || step1[0].Content != s.SystemPrompt {
		t.Fatalf("must have exactly 1 untouched SystemMessage at [0], got count=%d first=%+v", sysCount, step1[0])
	}
	// 2. 层 2 回复被半压，层 1 原文保真
	if !strings.HasSuffix(step1[2].Content, "…[已截短]") {
		t.Fatalf("expected layer2 reply compressed, got %q", step1[2].Content)
	}
	// 3. 合成材料块挂在最后一条用户消息之后、带 turn_ctx 哨兵且 Name 为空（不破坏缓存字节）
	turnCtx := step1[4]
	if turnCtx.Role != schema.User || !session.IsTurnContext(turnCtx) || turnCtx.Name != "" {
		t.Fatalf("unexpected turn_ctx message: %+v", turnCtx)
	}
	for _, want := range []string{"早前对话摘要", "订单1001猫爬架", "退货政策", "退款/售后判定任务"} {
		if !strings.Contains(turnCtx.Content, want) {
			t.Fatalf("turn_ctx missing %q: %s", want, turnCtx.Content)
		}
	}

	// 4. ReAct 第 2 步追加 AI tool_call + Tool 结果后，step2 前 5 条必须与 step1 逐条一致（轮内前缀缓存命中）
	s.Messages = AddMessages(s.Messages, []*schema.Message{
		schema.AssistantMessage("", []schema.ToolCall{
			{ID: "c1", Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_id":"1001"}`}},
		}),
		schema.ToolMessage(`{"status":"已签收"}`, "c1", schema.WithToolName("query_logistics")),
	})
	step2 := assembleAgentMessages(s, 5650, session.DefaultLayer2Options(), false, "")
	if len(step2) != 7 {
		t.Fatalf("want 7 messages in step2, got %d", len(step2))
	}
	for i := 0; i < len(step1); i++ {
		if step2[i].Role != step1[i].Role || step2[i].Content != step1[i].Content {
			t.Fatalf("prefix cache broken at idx %d: step1=(%s,%q) step2=(%s,%q)",
				i, step1[i].Role, step1[i].Content, step2[i].Role, step2[i].Content)
		}
	}
}

func TestAddMessages_FiltersSystemAndTurnCtxAndPreservesState(t *testing.T) {
	orig := []*schema.Message{session.AttachDBMsgID(schema.UserMessage("hello"), 1)}
	next := AddMessages(orig, []*schema.Message{
		schema.SystemMessage("should be filtered"),
		session.MarkTurnContext(schema.UserMessage("synthetic ctx")),
		schema.AssistantMessage("world", nil),
	})
	if len(orig) != 1 {
		t.Fatal("AddMessages mutated existing slice")
	}
	if len(next) != 2 || next[1].Content != "world" {
		t.Fatalf("unexpected AddMessages output: %+v", next)
	}
}

func TestEngine_CrossTurnCheckpointPreservesFullHistoryAndPostHandlerReduces(t *testing.T) {
	cp := &memCheckpointStore{}
	m := &seqReplyModel{
		replies: []*schema.Message{
			schema.AssistantMessage("第1轮回答：已记下订单1001。", nil),
			schema.AssistantMessage("第2轮回答：订单1001在途。", nil),
		},
	}
	eng, err := Build(context.Background(), Deps{
		PlainModel:      m,
		ToolModel:       m,
		Classifier:      fixedIntentClassifier{res: IntentResult{Intent: IntentLogistics, Confidence: 0.9}},
		CheckpointStore: cp,
	}, Options{ShopName: "喵喵优选", AgentName: "小喵", WindowBudget: 5650})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	out1, err := eng.Run(context.Background(), &TurnInput{
		ConversationID: 77,
		UserID:         "u-cp",
		RawQuery:       "查订单1001",
		UserMsgID:      101,
		SystemPrompt:   "静态人设",
	}, TurnCallbacks{})
	if err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	if len(out1.FullMessages) != 2 {
		t.Fatalf("want 2 full messages after turn 1, got %d", len(out1.FullMessages))
	}

	// 第 2 轮不传 FullHistory，Engine 自动从 graph_checkpoints(state:conv:77) 载入第 1 轮完整历史
	out2, err := eng.Run(context.Background(), &TurnInput{
		ConversationID: 77,
		UserID:         "u-cp",
		RawQuery:       "那物流呢",
		UserMsgID:      103,
		SystemPrompt:   "静态人设",
	}, TurnCallbacks{})
	if err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if len(out2.FullMessages) != 4 {
		t.Fatalf("want 4 full messages accumulated across turns via checkpoint, got %d", len(out2.FullMessages))
	}
	if id, ok := session.DBMsgID(out2.FullMessages[0]); !ok || id != 101 {
		t.Fatalf("turn 1 db_msg_id anchor lost across checkpoint: (%d, %v)", id, ok)
	}
	if id, ok := session.DBMsgID(out2.FullMessages[2]); !ok || id != 103 {
		t.Fatalf("turn 2 db_msg_id anchor lost: (%d, %v)", id, ok)
	}
}

func TestAssembleAgentMessages_CurrentTurnToolOutputDoesNotEvictPriorHistory(t *testing.T) {
	// 回归 M4：历史约 60 tokens，WindowBudget=80；Step 1 保留历史轮；
	// Step 2 工具返回 400 tokens 属于 TurnPeakTokens，不能挤掉历史轮，保证 Step 2 以 Step 1 为精确前缀！
	s := &ConversationState{
		SystemPrompt: "静态人设",
		Messages: []*schema.Message{
			session.AttachDBMsgID(schema.UserMessage("第1轮：买了个猫爬架订单1001"), 10),
			schema.AssistantMessage("第1轮回答：已查询订单1001。", nil),
			session.AttachDBMsgID(schema.UserMessage("第2轮：那物流呢"), 20),
		},
	}
	step1 := assembleAgentMessages(s, 80, session.DefaultLayer2Options(), false, "")
	s.Messages = AddMessages(s.Messages, []*schema.Message{
		schema.AssistantMessage("", []schema.ToolCall{
			{ID: "c1", Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_id":"1001"}`}},
		}),
		schema.ToolMessage(strings.Repeat("超长物流轨迹详情", 50), "c1", schema.WithToolName("query_logistics")),
	})
	step2 := assembleAgentMessages(s, 80, session.DefaultLayer2Options(), false, "")
	if len(step2) != len(step1)+2 {
		t.Fatalf("step2 evicted prior history! step1=%d step2=%d", len(step1), len(step2))
	}
	for i := range step1 {
		if step2[i].Role != step1[i].Role || step2[i].Content != step1[i].Content {
			t.Fatalf("intra-turn prefix broken at %d", i)
		}
	}
}

func TestFinalAnswer_RemovesDanglingToolCallsFromPersistedState(t *testing.T) {
	// 回归 H1：达到 MaxAgentSteps 走 final_answer 时，尾部悬空 Assistant(ToolCalls) 必须从 State 与 checkpoint 弹出
	cp := &memCheckpointStore{}
	m := &seqReplyModel{
		replies: []*schema.Message{
			// step 1（达到上限 1）：仍想调工具
			schema.AssistantMessage("", []schema.ToolCall{
				{ID: "call_dangling", Function: schema.FunctionCall{Name: "query_order", Arguments: `{"order_id":"1001"}`}},
			}),
			// final_answer 收敛回答
			schema.AssistantMessage("已达到步数上限，为您总结当前结果。", nil),
		},
	}
	eng, err := Build(context.Background(), Deps{
		PlainModel:      m,
		ToolModel:       m,
		Classifier:      fixedIntentClassifier{res: IntentResult{Intent: IntentOrder, Confidence: 0.9}},
		CheckpointStore: cp,
	}, Options{ShopName: "喵喵优选", AgentName: "小喵", MaxAgentSteps: 1, WindowBudget: 5650})
	if err != nil {
		t.Fatal(err)
	}
	out, err := eng.Run(context.Background(), &TurnInput{
		ConversationID: 88,
		UserID:         "u-h1",
		RawQuery:       "查订单",
		UserMsgID:      201,
		SystemPrompt:   "静态人设",
	}, TurnCallbacks{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, msg := range out.FullMessages {
		if msg.Role == schema.Assistant && len(msg.ToolCalls) > 0 {
			t.Fatalf("dangling Assistant(ToolCalls) leaked into FullMessages: %+v", out.FullMessages)
		}
	}
	if len(out.FullMessages) != 2 || out.FullMessages[1].Content != "已达到步数上限，为您总结当前结果。" {
		t.Fatalf("unexpected FullMessages after final_answer: %+v", out.FullMessages)
	}
}
