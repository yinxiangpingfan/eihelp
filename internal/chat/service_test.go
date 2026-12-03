package chat

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/session"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func usageChunk(p, c int) fakemodel.Chunk {
	return fakemodel.Chunk{Usage: &schema.TokenUsage{PromptTokens: p, CompletionTokens: c, TotalTokens: p + c}, FinishReason: "stop"}
}

func newService(t *testing.T, budget int) (*Service, *fakemodel.Model, *session.Store) {
	t.Helper()
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	store := session.NewStore(100, time.Hour)
	return New(fm, tpl, store, Options{ShopName: "喵喵优选", AgentName: "小喵", TokenBudget: budget}), fm, store
}

func collect(t *testing.T, events <-chan Event) []Event {
	t.Helper()
	var out []Event
	for ev := range events {
		out = append(out, ev)
	}
	return out
}

func TestStream_EventsInOrderAndStoresHistory(t *testing.T) {
	svc, fm, store := newService(t, 2000)
	fm.AddStreamScript(
		fakemodel.Chunk{Reasoning: "先想"},
		fakemodel.Chunk{Content: "您"},
		fakemodel.Chunk{Content: "好"},
		usageChunk(132, 48),
	)
	id, events, err := svc.Stream(context.Background(), "sess-1", "你们卖猫粮吗?")
	if err != nil {
		t.Fatal(err)
	}
	if id != "sess-1" {
		t.Errorf("id = %q, want sess-1", id)
	}
	got := collect(t, events)
	want := []Event{
		{Kind: EventReasoning, Text: "先想"},
		{Kind: EventContent, Text: "您"},
		{Kind: EventContent, Text: "好"},
		{Kind: EventDone, Usage: &Usage{PromptTokens: 132, CompletionTokens: 48, TotalTokens: 180}},
	}
	if len(got) != len(want) {
		t.Fatalf("events = %+v", got)
	}
	for i := range want {
		if got[i].Kind != want[i].Kind || got[i].Text != want[i].Text {
			t.Errorf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if got[3].Usage == nil || *got[3].Usage != *want[3].Usage {
		t.Errorf("done usage = %+v", got[3].Usage)
	}

	msgs := store.GetOrCreate("sess-1").Messages()
	if len(msgs) != 2 || msgs[0].Role != schema.User || msgs[0].Content != "你们卖猫粮吗?" || msgs[1].Role != schema.Assistant || msgs[1].Content != "您好" {
		t.Errorf("history not stored as [user, assistant]: %+v", msgs)
	}

	input := fm.Inputs()[0]
	if input[0].Role != schema.System || !strings.Contains(input[0].Content, "喵喵优选") {
		t.Errorf("first input message must be the rendered system prompt: %+v", input[0])
	}
	if last := input[len(input)-1]; last.Role != schema.User || last.Content != "你们卖猫粮吗?" {
		t.Errorf("last input message must be the current user message: %+v", last)
	}
}

func TestStream_GeneratesSessionIDWhenEmpty(t *testing.T) {
	svc, _, _ := newService(t, 2000)
	id, events, err := svc.Stream(context.Background(), "", "在吗")
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 32 {
		t.Errorf("generated id = %q", id)
	}
	// 没脚本 → 失败事件,但 id 已经定了
	evs := collect(t, events)
	if len(evs) != 1 || evs[0].Kind != EventFailed {
		t.Errorf("events = %+v", evs)
	}
}

func TestStream_UpstreamErrorBeforeFirstTokenIsFailureAndNotStored(t *testing.T) {
	svc, _, store := newService(t, 2000)
	_, events, _ := svc.Stream(context.Background(), "s", "你好")
	evs := collect(t, events)
	if len(evs) != 1 || evs[0].Kind != EventFailed || evs[0].Err == nil {
		t.Fatalf("events = %+v", evs)
	}
	if n := len(store.GetOrCreate("s").Messages()); n != 0 {
		t.Errorf("failed turn must not be stored, got %d messages", n)
	}
}

func TestStream_MidStreamErrorEmitsFailureAndStoresNothing(t *testing.T) {
	svc, fm, store := newService(t, 2000)
	fm.AddStreamScript(fakemodel.Chunk{Content: "您"}, fakemodel.Chunk{Err: io.ErrUnexpectedEOF})
	_, events, _ := svc.Stream(context.Background(), "s", "你好")
	evs := collect(t, events)
	if len(evs) != 2 || evs[0].Kind != EventContent || evs[1].Kind != EventFailed || !errors.Is(evs[1].Err, io.ErrUnexpectedEOF) {
		t.Fatalf("events = %+v", evs)
	}
	if n := len(store.GetOrCreate("s").Messages()); n != 0 {
		t.Errorf("partial reply must not be stored, got %d messages", n)
	}
}

func TestStream_OnlyReasoningIsFailure(t *testing.T) {
	svc, fm, store := newService(t, 2000)
	fm.AddStreamScript(fakemodel.Chunk{Reasoning: "想了很久"}, usageChunk(10, 20))
	_, events, _ := svc.Stream(context.Background(), "s", "你好")
	evs := collect(t, events)
	if len(evs) != 2 || evs[1].Kind != EventFailed {
		t.Fatalf("events = %+v", evs)
	}
	if n := len(store.GetOrCreate("s").Messages()); n != 0 {
		t.Errorf("empty reply must not be stored, got %d messages", n)
	}
}

func TestStream_SecondTurnCarriesFirstTurnContext(t *testing.T) {
	svc, fm, _ := newService(t, 2000)
	fm.AddStreamScript(fakemodel.Chunk{Content: "在的"}, usageChunk(1, 1))
	fm.AddStreamScript(fakemodel.Chunk{Content: "MH123"}, usageChunk(1, 1))
	_, events, _ := svc.Stream(context.Background(), "s", "我的订单号是 MH123")
	collect(t, events)
	_, events, _ = svc.Stream(context.Background(), "s", "我刚才说的订单号是多少?")
	collect(t, events)

	second := fm.Inputs()[1]
	joined := ""
	for _, m := range second {
		joined += string(m.Role) + ":" + m.Content + "\n"
	}
	for _, want := range []string{"user:我的订单号是 MH123", "assistant:在的", "user:我刚才说的订单号是多少?"} {
		if !strings.Contains(joined, want) {
			t.Errorf("second turn input lacks %q:\n%s", want, joined)
		}
	}
}

func TestStream_HistoryIsTrimmedToBudgetAndStartsWithUser(t *testing.T) {
	svc, fm, _ := newService(t, 60) // 约 6 条短消息的预算
	for i := 0; i < 8; i++ {
		fm.AddStreamScript(fakemodel.Chunk{Content: "回答"}, usageChunk(1, 1))
		_, events, _ := svc.Stream(context.Background(), "s", "问题"+strings.Repeat("呀", i))
		collect(t, events)
	}
	last := fm.Inputs()[7]
	if last[0].Role != schema.System {
		t.Fatalf("first message must be system: %+v", last[0])
	}
	if last[1].Role != schema.User {
		t.Errorf("window must start with a user message, got %s: %q", last[1].Role, last[1].Content)
	}
	if len(last) >= 8 {
		t.Errorf("history should have been trimmed, got %d messages", len(last))
	}
	// 预算 60:system 不计,其余消息估算之和不应超过 60 + 最新一条(最新一条必留)
	total := 0
	for _, m := range last[1:] {
		total += session.EstimateMessageTokens(m)
	}
	if total > 60+session.EstimateMessageTokens(last[len(last)-1]) {
		t.Errorf("window exceeds budget: %d tokens", total)
	}
}

func TestStream_CancelledContextStopsWithoutStoring(t *testing.T) {
	svc, fm, store := newService(t, 2000)
	// 第二块会一直等到 ctx 被取消,模拟客户端在收到第一段正文后断开
	fm.AddStreamScript(fakemodel.Chunk{Content: "您"}, fakemodel.Chunk{WaitForCancel: true}, fakemodel.Chunk{Content: "好"}, usageChunk(1, 1))
	ctx, cancel := context.WithCancel(context.Background())
	_, events, _ := svc.Stream(ctx, "s", "你好")
	ev := <-events
	if ev.Kind != EventContent {
		t.Fatalf("first event = %+v", ev)
	}
	cancel()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-events:
			if !ok {
				goto done
			}
		case <-deadline:
			t.Fatal("events channel did not close after cancel")
		}
	}
done:
	if n := len(store.GetOrCreate("s").Messages()); n != 0 {
		t.Errorf("cancelled turn must not be stored, got %d messages", n)
	}
}

func TestStream_EmptyMessageIsRejected(t *testing.T) {
	svc, _, _ := newService(t, 2000)
	if _, _, err := svc.Stream(context.Background(), "s", "   "); !errors.Is(err, ErrEmptyMessage) {
		t.Fatalf("err = %v, want ErrEmptyMessage", err)
	}
}
