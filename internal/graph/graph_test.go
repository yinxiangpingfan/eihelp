package graph_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

type stubClassifier struct {
	res graph.IntentResult
}

func (s stubClassifier) Classify(_ context.Context, _, _ string) graph.IntentResult {
	return s.res
}

type stubKnowledge struct {
	res    kb.FAQPipelineResult
	err    error
	called int
}

func (s *stubKnowledge) Query(_ context.Context, _, _ string, _ *int64) (kb.FAQPipelineResult, error) {
	s.called++
	return s.res, s.err
}

func newTestExecutor(t *testing.T, repo *store.Repo) *tools.Executor {
	t.Helper()
	reg := tools.NewRegistry()
	if err := tools.RegisterBusiness(reg, &tools.Deps{
		Repo: repo,
		Now:  time.Now,
	}); err != nil {
		t.Fatal(err)
	}
	return tools.NewExecutor(reg, 5*time.Second, 3, 3)
}

func TestGraph_ChitchatSkipsModelAndWritesCheckpoint(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u1")
	fm := fakemodel.New() // 不加任何模型回复,验证零模型调用

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		Classifier:      stubClassifier{res: graph.IntentResult{Intent: graph.IntentChitchat, Confidence: 0.99}},
		Executor:        newTestExecutor(t, repo),
		Recorder:        repo,
		CheckpointStore: repo.CheckpointStore(),
	}, graph.Options{ShopName: "喵喵优选", AgentName: "小易", MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	var streamed strings.Builder
	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u1",
		RawQuery:       "你好呀",
		Messages:       []*schema.Message{schema.UserMessage("你好呀")},
	}, graph.TurnCallbacks{
		OnContent: func(text string) bool { streamed.WriteString(text); return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Route != graph.RouteChitchat || out.Steps != 0 {
		t.Fatalf("want chitchat with 0 model steps, got route=%q steps=%d", out.Route, out.Steps)
	}
	if streamed.String() == "" || !strings.Contains(out.Answer, "智能客服") {
		t.Fatalf("unexpected chitchat answer: %q", out.Answer)
	}
	raw, ok, err := repo.CheckpointStore().Get(ctx, fmt.Sprintf("audit:conv:%d", conv.ID))
	if err != nil || !ok || len(raw) == 0 {
		t.Fatalf("want checkpoint persisted, ok=%v err=%v", ok, err)
	}
}

func TestGraph_ComplaintEmitsTwoButtonsWithoutWritingTickets(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u2")
	fm := fakemodel.New()

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		Classifier:      stubClassifier{res: graph.IntentResult{Intent: graph.IntentComplaint, Confidence: 0.96}},
		Executor:        newTestExecutor(t, repo),
		Recorder:        repo,
		CheckpointStore: repo.CheckpointStore(),
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	var gotActions []graph.SuggestedAction
	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u2",
		RawQuery:       "我要投诉，服务太差了",
		Messages:       []*schema.Message{schema.UserMessage("我要投诉，服务太差了")},
	}, graph.TurnCallbacks{
		OnActions: func(items []graph.SuggestedAction) bool { gotActions = items; return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Route != graph.RouteComplaint || out.Steps != 0 {
		t.Fatalf("want complaint with 0 steps, got route=%q steps=%d", out.Route, out.Steps)
	}
	if len(gotActions) != 2 || gotActions[0].Type != graph.ActionTransferHuman || gotActions[1].Type != graph.ActionCreateTicket {
		t.Fatalf("want transfer_human + create_ticket, got %+v", gotActions)
	}
	if gotActions[1].Draft == nil || gotActions[1].Draft.TicketType != store.TicketTypeComplaint {
		t.Fatalf("want complaint draft, got %+v", gotActions[1].Draft)
	}
	cnt, err := repo.CountTicketsSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || cnt != 0 {
		t.Fatalf("complaint route must NOT auto-write tickets table, count=%d err=%v", cnt, err)
	}
}

func TestGraph_KnowledgeStrongInjectsForcedRAGAndCitations(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u3")
	fm := fakemodel.New()
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "单笔订单满 99 元包邮[1]。",
		Usage:   &schema.TokenUsage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120},
	})
	kn := &stubKnowledge{
		res: kb.FAQPipelineResult{
			Sufficient: true,
			Evidence:   "[1] 运费怎么算: 满 99 元包邮，未满 6 元",
			Citations: []kb.Citation{{
				N: 1, ID: 42, SectionPath: "开票与配送 / 运费说明", Question: "运费怎么算", Answer: "满 99 元包邮",
			}},
		},
	}

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel: fm,
		ToolModel:  fm,
		Classifier: stubClassifier{res: graph.IntentResult{Intent: graph.IntentProduct, Confidence: 0.9}},
		Knowledge:  kn,
		Executor:   newTestExecutor(t, repo),
		Recorder:   repo,
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	var gotCits []tools.Citation
	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u3",
		RawQuery:       "满多少包邮",
		Messages:       []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("满多少包邮")},
	}, graph.TurnCallbacks{
		OnCitations: func(items []tools.Citation) bool { gotCits = items; return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	if kn.called != 1 {
		t.Fatalf("want forced RAG called once, got %d", kn.called)
	}
	if out.Trace["forced_rag"] != true || out.Trace["confidence"] != "strong" {
		t.Fatalf("unexpected trace: %+v", out.Trace)
	}
	if len(gotCits) != 1 || gotCits[0].SectionPath != "开票与配送 / 运费说明" {
		t.Fatalf("citations mismatch: %+v", gotCits)
	}
	if out.Usage.TotalTokens != 120 {
		t.Fatalf("want usage 120, got %+v", out.Usage)
	}
}

func TestGraph_KnowledgeWeakRefusesAndLogsLowConfidence(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u4")
	fm := fakemodel.New() // 不应调用主力模型
	kn := &stubKnowledge{
		res: kb.FAQPipelineResult{
			Sufficient: false,
			Source:     store.LowConfSourceRetrieval,
			Reason:     "检索证据不足(top=0.050 < 0.30)",
		},
	}

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel: fm,
		ToolModel:  fm,
		Classifier: stubClassifier{res: graph.IntentResult{Intent: graph.IntentProduct, Confidence: 0.85}},
		Knowledge:  kn,
		Executor:   newTestExecutor(t, repo),
		Recorder:   repo,
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u4",
		RawQuery:       "跨境保税仓关税怎么算",
		Messages:       []*schema.Message{schema.UserMessage("跨境保税仓关税怎么算")},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Steps != 0 || out.Trace["confidence"] != "weak" {
		t.Fatalf("want weak gate skipping agent, steps=%d trace=%+v", out.Steps, out.Trace)
	}
	if len(out.SuggestedActions) != 1 || out.SuggestedActions[0].Type != graph.ActionTransferHuman {
		t.Fatalf("want transfer_human action on fallback, got %+v", out.SuggestedActions)
	}
	rows, err := repo.ListLowConfidence(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].RawQuestion != "跨境保税仓关税怎么算" {
		t.Fatalf("want low_confidence row persisted, got %+v err=%v", rows, err)
	}
}

func TestGraph_BusinessMultiStepReActOrderThenLogistics(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u5")
	fm := fakemodel.New()
	// Step 1: 调 query_order
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_1",
			Type:     "function",
			Function: schema.FunctionCall{Name: "query_order", Arguments: `{"phone":"13800138000"}`},
		}},
		Usage: &schema.TokenUsage{PromptTokens: 50, CompletionTokens: 15, TotalTokens: 65},
	})
	// Step 2: 拿到订单后再调 query_logistics
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_2",
			Type:     "function",
			Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_id":"1001"}`},
		}},
		Usage: &schema.TokenUsage{PromptTokens: 90, CompletionTokens: 15, TotalTokens: 105},
	})
	// Step 3: 收敛作答
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "已帮您查到订单 1001 的物流正在派送中。",
		Usage:   &schema.TokenUsage{PromptTokens: 130, CompletionTokens: 20, TotalTokens: 150},
	})

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel: fm,
		ToolModel:  fm,
		Classifier: stubClassifier{res: graph.IntentResult{Intent: graph.IntentOrder, Confidence: 0.95}},
		Executor:   newTestExecutor(t, repo),
		Recorder:   repo,
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	var calledTools []string
	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u5",
		RawQuery:       "查一下13800138000的订单并看物流",
		Messages:       []*schema.Message{schema.UserMessage("查一下13800138000的订单并看物流")},
	}, graph.TurnCallbacks{
		OnToolCall: func(_, name, _ string) bool { calledTools = append(calledTools, name); return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Steps != 3 {
		t.Fatalf("want 3 ReAct steps, got %d", out.Steps)
	}
	if len(calledTools) != 2 || calledTools[0] != "query_order" || calledTools[1] != "query_logistics" {
		t.Fatalf("want [query_order query_logistics], got %v", calledTools)
	}
	if out.Usage.TotalTokens != 320 {
		t.Fatalf("want accumulated total tokens 320, got %+v", out.Usage)
	}
}

func TestGraph_StepLimitTriggersFinalAnswerConvergence(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u6")
	toolModel := fakemodel.New()
	plainModel := fakemodel.New()
	// 步数上限=2: 两步都发 tool_calls, 第2步触发 final_answer
	idx0 := 0
	for i := 1; i <= 2; i++ {
		toolModel.AddStreamScript(fakemodel.Chunk{
			ToolCalls: []schema.ToolCall{{
				Index:    &idx0,
				ID:       fmt.Sprintf("call_%d", i),
				Type:     "function",
				Function: schema.FunctionCall{Name: "query_order", Arguments: `{"order_id":"1001"}`},
			}},
		})
	}
	plainModel.AddStreamScript(fakemodel.Chunk{
		Content: "根据已查到的订单 1001 信息，为您汇总结果如下。",
	})

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel: plainModel,
		ToolModel:  toolModel,
		Classifier: stubClassifier{res: graph.IntentResult{Intent: graph.IntentOrder, Confidence: 0.9}},
		Executor:   newTestExecutor(t, repo),
		Recorder:   repo,
	}, graph.Options{MaxAgentSteps: 2})
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u6",
		RawQuery:       "查订单 1001",
		Messages:       []*schema.Message{schema.UserMessage("查订单 1001")},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Steps != 2 || out.Trace["step_limit_reached"] != true {
		t.Fatalf("want step_limit_reached at step 2, got steps=%d trace=%+v", out.Steps, out.Trace)
	}
	if !strings.Contains(out.Answer, "订单 1001") {
		t.Fatalf("want final converged answer, got %q", out.Answer)
	}
}

func TestGraph_AgentCreateTicketIsInterceptedNotAutoWritten(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u7")
	fm := fakemodel.New()
	args, _ := json.Marshal(tools.TicketInput{Description: "订单 1001 少发配件", TicketType: store.TicketTypeAfterSale})
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_tk",
			Type:     "function",
			Function: schema.FunctionCall{Name: "create_ticket", Arguments: string(args)},
		}},
	})
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "您可以点击下方「建工单」按钮提交售后工单。",
	})

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel: fm,
		ToolModel:  fm,
		Classifier: stubClassifier{res: graph.IntentResult{Intent: graph.IntentAfterSale, Confidence: 0.9}},
		Executor:   newTestExecutor(t, repo),
		Recorder:   repo,
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u7",
		RawQuery:       "订单 1001 少发配件帮我建个工单",
		Messages:       []*schema.Message{schema.UserMessage("订单 1001 少发配件帮我建个工单")},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.SuggestedActions) != 1 || out.SuggestedActions[0].Type != graph.ActionCreateTicket {
		t.Fatalf("want create_ticket action, got %+v", out.SuggestedActions)
	}
	cnt, err := repo.CountTicketsSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || cnt != 0 {
		t.Fatalf("agent create_ticket must NOT auto-write tickets table, count=%d err=%v", cnt, err)
	}
}

func TestGraph_RetrievalErrorFallbackDoesNotPolluteLowConfidence(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u8")
	fm := fakemodel.New()
	kn := &stubKnowledge{err: fmt.Errorf("milvus timeout")}

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel: fm,
		ToolModel:  fm,
		Classifier: stubClassifier{res: graph.IntentResult{Intent: graph.IntentProduct, Confidence: 0.9}},
		Knowledge:  kn,
		Executor:   newTestExecutor(t, repo),
		Recorder:   repo,
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u8",
		RawQuery:       "满多少钱包邮",
		Messages:       []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("满多少钱包邮")},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Trace["retrieval_error"] != true || out.Trace["confidence"] != "weak" {
		t.Fatalf("unexpected trace: %+v", out.Trace)
	}
	rows, err := repo.ListLowConfidence(ctx, 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("transient retrieval outage must NOT insert low_confidence_questions, got %d err=%v", len(rows), err)
	}
}

func TestGraph_FinalAnswerEmptyFallbackEmitsTransferHumanAndNoOrphanToolCalls(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u9")
	toolModel := fakemodel.New()
	plainModel := fakemodel.New()
	idx0 := 0
	toolModel.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_only",
			Type:     "function",
			Function: schema.FunctionCall{Name: "query_order", Arguments: `{"order_id":"1001"}`},
		}},
	})
	// plainModel 返回空内容 -> 触发兜底文本 + 转人工按钮
	plainModel.AddStreamScript(fakemodel.Chunk{Content: ""})

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel: plainModel,
		ToolModel:  toolModel,
		Classifier: stubClassifier{res: graph.IntentResult{Intent: graph.IntentOrder, Confidence: 0.9}},
		Executor:   newTestExecutor(t, repo),
		Recorder:   repo,
	}, graph.Options{MaxAgentSteps: 1})
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u9",
		RawQuery:       "查订单 1001",
		Messages:       []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("查订单 1001")},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.SuggestedActions) != 1 || out.SuggestedActions[0].Type != graph.ActionTransferHuman {
		t.Fatalf("want transfer_human on empty final_answer fallback, got %+v", out.SuggestedActions)
	}
	// 验证没有孤立的 assistant(tool_calls) 行落库
	msgs, err := repo.ListMessages(ctx, conv.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.ToolCalls != nil {
			t.Fatalf("unexpected orphaned assistant(tool_calls) persisted on step limit: %+v", m)
		}
	}
}
