package graph_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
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

type stubCoref struct {
	fn func(query, history string) string
}

func (s stubCoref) Resolve(_ context.Context, query, history string) string {
	return s.fn(query, history)
}

type stubExpander struct {
	queries []string
	lastIn  string
}

func (s *stubExpander) Expand(_ context.Context, query string) []string {
	s.lastIn = query
	return s.queries
}

type stubPolicySearcher struct {
	mu      sync.Mutex
	byQuery map[string][]kb.VectorHit
	calls   []string
}

func (s *stubPolicySearcher) SearchHybridRerank(_ context.Context, query string) ([]kb.VectorHit, error) {
	s.mu.Lock()
	s.calls = append(s.calls, query)
	hits := s.byQuery[query]
	s.mu.Unlock()
	return hits, nil
}

func TestGraph_OtherIntentUsesOtherScriptZeroModel(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u_other")
	fm := fakemodel.New() // 零模型调用

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		Classifier:      stubClassifier{res: graph.IntentResult{Intent: graph.IntentOther, Confidence: 0.9}},
		Executor:        newTestExecutor(t, repo),
		Recorder:        repo,
		CheckpointStore: repo.CheckpointStore(),
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u_other",
		RawQuery:       "帮我写一首诗",
		Messages:       []*schema.Message{schema.UserMessage("帮我写一首诗")},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Intent != graph.IntentOther || out.Route != graph.RouteScriptReply || out.Steps != 0 {
		t.Fatalf("unexpected result: intent=%q route=%q steps=%d", out.Intent, out.Route, out.Steps)
	}
	if out.Trace["deterministic_reply"] != "other" || !strings.Contains(out.Answer, "更具体") {
		t.Fatalf("expected other reply copy, got answer=%q trace=%+v", out.Answer, out.Trace)
	}
}

func TestGraph_CorefRewritesAndTriggersRefundSubflowWithDedupMaxScore(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u_ref1")

	fm := fakemodel.New()
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_refund_1",
			Type:     "function",
			Function: schema.FunctionCall{Name: "submit_refund", Arguments: `{"order_id":"1001","reason":"七天无理由"}`},
		}},
	})
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "订单 1001 符合七天无理由退货条件[1]，请在下方表单选择原因提交退款申请。",
	})

	exp := &stubExpander{queries: []string{"蓝牙耳机退货政策", "七天无理由退货条件", "退货运费说明"}}
	policy := &stubPolicySearcher{
		byQuery: map[string][]kb.VectorHit{
			"蓝牙耳机退货政策": {
				{ID: 10, Question: "七天无理由退货", Answer: "签收 7 天内完好可退", RerankScore: 0.72, SectionPath: "退换货/七天无理由"},
				{ID: 20, Question: "拆封限制", Answer: "激活后不支持无理由", RerankScore: 0.60, SectionPath: "退换货/限制"},
			},
			"七天无理由退货条件": {
				// 同一 chunk ID=10 分数更高(0.95),去重应保留 0.95 并排到首位
				{ID: 10, Question: "七天无理由退货", Answer: "签收 7 天内完好可退", RerankScore: 0.95, SectionPath: "退换货/七天无理由"},
			},
			"退货运费说明": {
				{ID: 30, Question: "退货运费", Answer: "非质量问题买家承担", RerankScore: 0.80, SectionPath: "退换货/运费"},
			},
		},
	}

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		Coref:           stubCoref{fn: func(_, _ string) string { return "订单 1001 的蓝牙耳机能申请退货吗" }},
		Classifier:      stubClassifier{res: graph.IntentResult{Intent: graph.IntentRefund, Confidence: 0.97}},
		Expander:        exp,
		Policy:          policy,
		Executor:        newTestExecutor(t, repo),
		Recorder:        repo,
		CheckpointStore: repo.CheckpointStore(),
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	var gotCits []tools.Citation
	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u_ref1",
		RawQuery:       "这个能退吗",
		HistoryText:    "用户: 订单 1001 物流到哪了\n客服: 订单 1001 已签收",
		Messages:       []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("这个能退吗")},
	}, graph.TurnCallbacks{
		OnCitations: func(items []tools.Citation) bool { gotCits = items; return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.ResolvedQuery != "订单 1001 的蓝牙耳机能申请退货吗" || out.Trace["coref"] != "rewrite" {
		t.Fatalf("expected rewritten resolved_query, got %q trace=%+v", out.ResolvedQuery, out.Trace)
	}
	if out.Route != graph.RouteRefundFlow || out.Interrupt != nil {
		t.Fatalf("expected direct refund_flow completion, got route=%q interrupt=%+v", out.Route, out.Interrupt)
	}
	if len(policy.calls) != 3 {
		t.Fatalf("expected 3 expanded policy searches, got %v", policy.calls)
	}
	// 3 条不同 ID(10,30,20)去重后应为 3 条,且最高分 ID=10 排第 1
	if len(gotCits) != 3 || gotCits[0].ID != 10 {
		t.Fatalf("unexpected deduped citations: %+v", gotCits)
	}
	if len(out.SuggestedActions) != 1 || out.SuggestedActions[0].Type != graph.ActionRefundForm {
		t.Fatalf("expected refund_form action, got %+v", out.SuggestedActions)
	}
	if out.SuggestedActions[0].RefundDraft == nil || out.SuggestedActions[0].RefundDraft.OrderID != "1001" || len(out.SuggestedActions[0].RefundDraft.Reasons) != 5 {
		t.Fatalf("unexpected refund draft: %+v", out.SuggestedActions[0].RefundDraft)
	}
	// 确认 submit_refund 拦截未自动写 tickets 表
	cnt, err := repo.CountTicketsSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || cnt != 0 {
		t.Fatalf("submit_refund must NOT write tickets table, count=%d err=%v", cnt, err)
	}
}

func TestGraph_RefundMissingOrderInterruptsReInterruptsAndResumes(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u_int")

	fm := fakemodel.New()
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_refund_resume",
			Type:     "function",
			Function: schema.FunctionCall{Name: "submit_refund", Arguments: `{"order_id":"1001"}`},
		}},
	})
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "订单 1001 满足退货条件[1]，请在下方表单提交退款。",
	})

	exp := &stubExpander{queries: []string{"订单退款政策"}}
	policy := &stubPolicySearcher{
		byQuery: map[string][]kb.VectorHit{
			"订单退款政策": {{ID: 1, Question: "退款政策", Answer: "7天无理由可退", RerankScore: 0.9}},
		},
	}

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		Classifier:      stubClassifier{res: graph.IntentResult{Intent: graph.IntentRefund, Confidence: 0.95}},
		Expander:        exp,
		Policy:          policy,
		Executor:        newTestExecutor(t, repo),
		Recorder:        repo,
		CheckpointStore: repo.CheckpointStore(),
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 不带订单号 → 触发 select_order 中断
	out1, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u_int",
		RawQuery:       "我想退款",
		Messages:       []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("我想退款")},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if out1.Interrupt == nil || out1.Interrupt.Kind != graph.InterruptKindSelectOrder || len(out1.Interrupt.Orders) < 2 {
		t.Fatalf("expected select_order interrupt with user orders, got %+v", out1.Interrupt)
	}

	// 2. 其他用户越权续跑 → 拒绝
	if _, err := eng.Resume(ctx, conv.ID, "other_user", "1001", "", graph.TurnCallbacks{}); !errors.Is(err, graph.ErrInterruptForbidden) {
		t.Fatalf("expected ErrInterruptForbidden, got %v", err)
	}

	// 3. 回填非本人单号 → 重中断
	unowned := "9999"
	if tools.OwnsOrder("u_int", unowned) {
		unowned = "9998"
	}
	out2, err := eng.Resume(ctx, conv.ID, "u_int", unowned, "", graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if out2.Interrupt == nil || out2.Interrupt.Kind != graph.InterruptKindSelectOrder {
		t.Fatalf("expected re-interrupt for unowned order %s, got %+v", unowned, out2)
	}

	// 4. 点选本人演示单 1001 → 续跑完成并产出 refund_form
	var streamed strings.Builder
	out3, err := eng.Resume(ctx, conv.ID, "u_int", "1001", "", graph.TurnCallbacks{
		OnContent: func(text string) bool { streamed.WriteString(text); return true },
	})
	if err != nil {
		t.Fatalf("resume valid order failed: %v", err)
	}
	if out3.Interrupt != nil || out3.Route != graph.RouteRefundFlow {
		t.Fatalf("expected completed refund_flow, got route=%q interrupt=%+v", out3.Route, out3.Interrupt)
	}
	if !strings.Contains(streamed.String(), "1001") {
		t.Fatalf("expected streamed content mentioning 1001, got %q", streamed.String())
	}
	if len(out3.SuggestedActions) != 1 || out3.SuggestedActions[0].Type != graph.ActionRefundForm {
		t.Fatalf("expected refund_form after resume, got %+v", out3.SuggestedActions)
	}

	// 5. 完成后再次续跑应报 ErrNoPendingInterrupt
	if _, err := eng.Resume(ctx, conv.ID, "u_int", "1001", "", graph.TurnCallbacks{}); !errors.Is(err, graph.ErrNoPendingInterrupt) {
		t.Fatalf("expected ErrNoPendingInterrupt after completion, got %v", err)
	}
}

func TestGraph_SubmitRefundRejectsUnownedOrderAndOffersSelectOrder(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u_guard")

	unowned := "9999"
	if tools.OwnsOrder("u_guard", unowned) {
		unowned = "9998"
	}
	args, _ := json.Marshal(tools.SubmitRefundInput{OrderID: unowned})

	fm := fakemodel.New()
	idx0 := 0
	fm.AddStreamScript(fakemodel.Chunk{
		ToolCalls: []schema.ToolCall{{
			Index:    &idx0,
			ID:       "call_bad_refund",
			Type:     "function",
			Function: schema.FunctionCall{Name: "submit_refund", Arguments: string(args)},
		}},
	})
	fm.AddStreamScript(fakemodel.Chunk{
		Content: "没有查到您的这笔订单，请从下方您的订单中选择。",
	})

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		Classifier:      stubClassifier{res: graph.IntentResult{Intent: graph.IntentOrder, Confidence: 0.9}},
		Executor:        newTestExecutor(t, repo),
		Recorder:        repo,
		CheckpointStore: repo.CheckpointStore(),
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u_guard",
		RawQuery:       "查一下订单 " + unowned,
		Messages:       []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("查一下订单 " + unowned)},
	}, graph.TurnCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.SuggestedActions) != 1 || out.SuggestedActions[0].Type != graph.ActionSelectOrder || len(out.SuggestedActions[0].Orders) < 2 {
		t.Fatalf("expected select_order action when submit_refund rejects unowned order, got %+v", out.SuggestedActions)
	}
}

func TestGraph_NewTurnAbandonsPendingInterrupt(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	ctx := context.Background()
	conv, _ := repo.CreateConversation(ctx, "u_abandon")
	fm := fakemodel.New()

	callIdx := 0
	clf := &seqClassifier{results: []graph.IntentResult{
		{Intent: graph.IntentRefund, Confidence: 0.95},
		{Intent: graph.IntentChitchat, Confidence: 0.99},
	}}
	_ = callIdx

	eng, err := graph.Build(ctx, graph.Deps{
		PlainModel:      fm,
		ToolModel:       fm,
		Classifier:      clf,
		Executor:        newTestExecutor(t, repo),
		Recorder:        repo,
		CheckpointStore: repo.CheckpointStore(),
	}, graph.Options{MaxAgentSteps: 6})
	if err != nil {
		t.Fatal(err)
	}

	// 第 1 轮中断
	out1, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u_abandon",
		RawQuery:       "我要退款",
		Messages:       []*schema.Message{schema.UserMessage("我要退款")},
	}, graph.TurnCallbacks{})
	if err != nil || out1.Interrupt == nil {
		t.Fatalf("want interrupt, got out=%+v err=%v", out1, err)
	}

	// 第 2 轮用户不点选卡片、直接发闲聊 → 应忽略旧中断正常走完
	out2, err := eng.Run(ctx, &graph.TurnInput{
		ConversationID: conv.ID,
		UserID:         "u_abandon",
		RawQuery:       "算了你好呀",
		Messages:       []*schema.Message{schema.UserMessage("算了你好呀")},
	}, graph.TurnCallbacks{})
	if err != nil || out2.Interrupt != nil || out2.Route != graph.RouteScriptReply {
		t.Fatalf("expected fresh chitchat turn after abandoning interrupt, got out=%+v err=%v", out2, err)
	}
	if _, err := eng.Resume(ctx, conv.ID, "u_abandon", "1001", "", graph.TurnCallbacks{}); !errors.Is(err, graph.ErrNoPendingInterrupt) {
		t.Fatalf("expected stale interrupt cleared, got %v", err)
	}
}

type seqClassifier struct {
	results []graph.IntentResult
	idx     int
}

func (s *seqClassifier) Classify(_ context.Context, _, _ string) graph.IntentResult {
	if s.idx >= len(s.results) {
		return graph.IntentResult{Intent: graph.IntentOther, Confidence: 0}
	}
	r := s.results[s.idx]
	s.idx++
	return r
}
