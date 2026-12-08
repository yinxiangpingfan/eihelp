package chat

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"gorm.io/gorm"

	"github.com/yinxiangpingfan/eihelp/internal/graph"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

// stubRegistry 建一个只含 query_logistics 假工具的注册表;toolErr 非空时工具总是失败。
func stubRegistry(t *testing.T, toolErr error) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry()
	tl, err := utils.InferTool("query_logistics", "查物流", func(ctx context.Context, in struct {
		OrderID string `json:"order_id" jsonschema:"required"`
	}) (stubLogistics, error) {
		if toolErr != nil {
			return stubLogistics{}, toolErr
		}
		return stubLogistics{OrderID: in.OrderID, Status: "运输中", City: "杭州"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(tl, tools.Policy{Retry: 1}); err != nil {
		t.Fatal(err)
	}
	return reg
}

type stubLogistics struct {
	OrderID string `json:"order_id"`
	Status  string `json:"status"`
	City    string `json:"city"`
}

type fixture struct {
	svc  *Service
	fm   *fakemodel.Model
	repo *store.Repo
	db   *gorm.DB
	reg  *tools.Registry
}

func newFixtureWithCap(t *testing.T, toolErr error, budget, maxCalls int) *fixture {
	t.Helper()
	db := storetest.NewDB(t)
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	reg := stubRegistry(t, toolErr)
	svc, err := New(Deps{
		Model:     fm,
		Templates: tpl,
		Repo:      store.NewRepo(db),
		Tools:     reg,
		Executor:  tools.NewExecutor(reg, time.Second, 3, maxCalls),
	}, Options{ShopName: "喵喵优选", AgentName: "小喵", TokenBudget: budget})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{svc: svc, fm: fm, repo: store.NewRepo(db), db: db, reg: reg}
}

func newFixture(t *testing.T, toolErr error, budget int) *fixture {
	t.Helper()
	return newFixtureWithCap(t, toolErr, budget, 3)
}

func collect(t *testing.T, events <-chan Event) []Event {
	t.Helper()
	var out []Event
	for ev := range events {
		out = append(out, ev)
	}
	return out
}

func kinds(evs []Event) string {
	s := ""
	for _, e := range evs {
		switch e.Kind {
		case EventToolStatus:
			s += "ToolStatus(" + e.Status + ") "
		default:
			s += e.Kind.String() + " "
		}
	}
	return strings.TrimSpace(s)
}

func (f *fixture) messages(convID int64) []string {
	ms, _ := f.repo.ListMessages(context.Background(), convID, 100)
	out := make([]string, len(ms))
	for i, m := range ms {
		s := m.Role + ":" + m.Content
		if m.ToolCalls != nil {
			s += " [tool_calls]"
		}
		if m.ToolCallID != "" {
			s += " [tool_call_id=" + m.ToolCallID + "]"
		}
		out[i] = s
	}
	return out
}

func toolCallFragments() []fakemodel.Chunk {
	return []fakemodel.Chunk{
		{ToolCalls: []schema.ToolCall{{Index: ptr(0), ID: "call_1", Type: "function", Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_`}}}},
		{ToolCalls: []schema.ToolCall{{Index: ptr(0), Function: schema.FunctionCall{Arguments: `id":"1001"}`}}}},
	}
}

func usageChunk(p, c int) fakemodel.Chunk {
	return fakemodel.Chunk{Usage: &schema.TokenUsage{PromptTokens: p, CompletionTokens: c, TotalTokens: p + c}, FinishReason: "stop"}
}

func TestStream_DirectAnswerStreamsAndPersists(t *testing.T) {
	f := newFixture(t, nil, 2000)
	f.fm.AddStreamScript(fakemodel.Chunk{Reasoning: "想"}, fakemodel.Chunk{Content: "您"}, fakemodel.Chunk{Content: "好"}, usageChunk(10, 5))

	convID, events, err := f.svc.Stream(context.Background(), "u-1", 0, "你好")
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(t, events)
	if got := kinds(evs); got != "EventReasoning EventContent EventContent EventDone" {
		t.Fatalf("events = %s", got)
	}
	if evs[3].Usage == nil || evs[3].Usage.PromptTokens != 10 || evs[3].ConversationID != convID {
		t.Errorf("done event = %+v", evs[3])
	}
	if msgs := f.messages(convID); strings.Join(msgs, " | ") != "user:你好 | assistant:您好" {
		t.Errorf("db = %v", msgs)
	}
	calls := f.fm.Calls()
	if len(calls) != 1 || len(calls[0].BoundTools) != 1 {
		t.Errorf("round 1 must bind the tools exactly once: %+v", calls)
	}
	if calls[0].Input[0].Role != schema.System || !strings.Contains(calls[0].Input[0].Content, "工具使用原则") {
		t.Errorf("round 1 must start with the agent system prompt: %+v", calls[0].Input[0])
	}
	if c, _ := f.repo.GetConversation(context.Background(), convID); c.UserID != "u-1" || c.Status != store.ConversationStatusOpen {
		t.Errorf("conversation = %+v", c)
	}
}

func TestStream_ToolCallRoundTrip(t *testing.T) {
	f := newFixture(t, nil, 2000)
	f.fm.AddStreamScript(append([]fakemodel.Chunk{{Content: "我帮您查一下"}}, append(toolCallFragments(), usageChunk(100, 20))...)...)
	f.fm.AddStreamScript(fakemodel.Chunk{Content: "订单在"}, fakemodel.Chunk{Content: "杭州"}, usageChunk(200, 30))

	convID, events, _ := f.svc.Stream(context.Background(), "u-1", 0, "订单 1001 到哪了")
	evs := collect(t, events)
	if got := kinds(evs); got != "EventContent EventToolCall ToolStatus(running) ToolStatus(ok) EventContent EventContent EventDone" {
		t.Fatalf("events = %s", got)
	}
	if evs[1].ToolCall.ID != "call_1" || evs[1].ToolCall.Name != "query_logistics" || evs[1].ToolCall.Arguments != `{"order_id":"1001"}` {
		t.Errorf("tool call event = %+v (arguments fragments must be merged)", evs[1])
	}
	if evs[2].ToolCallID != "call_1" || evs[3].ToolCallID != "call_1" || evs[3].Elapsed < 0 {
		t.Errorf("tool status events = %+v %+v", evs[2], evs[3])
	}
	if evs[6].Usage == nil || evs[6].Usage.PromptTokens != 300 || evs[6].Usage.CompletionTokens != 50 {
		t.Errorf("usage must sum both rounds: %+v", evs[6].Usage)
	}
	msgs := f.messages(convID)
	want := []string{"user:订单 1001 到哪了", "assistant:我帮您查一下 [tool_calls]", `tool:{"order_id":"1001","status":"运输中","city":"杭州"} [tool_call_id=call_1]`, "assistant:订单在杭州"}
	if strings.Join(msgs, " | ") != strings.Join(want, " | ") {
		t.Fatalf("db = %v", msgs)
	}
	calls := f.fm.Calls()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	// ch05 升级为多步 ReAct: 在未达 MAX_AGENT_STEPS 前,每步 main_agent 均绑定工具以便按需续查。
	if len(calls[1].BoundTools) != 1 {
		t.Errorf("round 2 in ReAct should stay bound to tools: %+v", calls[1])
	}
	in2 := calls[1].Input
	n := len(in2)
	if n < 3 || in2[n-2].Role != schema.Assistant || len(in2[n-2].ToolCalls) != 1 || in2[n-1].Role != schema.Tool || in2[n-1].ToolCallID != "call_1" || in2[n-1].ToolName != "query_logistics" {
		t.Errorf("round 2 input must end with assistant(tool_calls) + tool message: %+v", in2[n-2:])
	}
}

func TestStream_ToolFailureIsFedBackAndAnswerStillStreams(t *testing.T) {
	f := newFixture(t, errors.New("db down"), 2000)
	f.fm.AddStreamScript(append(toolCallFragments(), usageChunk(10, 5))...)
	f.fm.AddStreamScript(fakemodel.Chunk{Content: "系统暂时查不到"}, usageChunk(10, 5))

	convID, events, _ := f.svc.Stream(context.Background(), "u-1", 0, "1001 到哪了")
	evs := collect(t, events)
	if got := kinds(evs); got != "EventToolCall ToolStatus(running) ToolStatus(error) EventContent EventDone" {
		t.Fatalf("events = %s", got)
	}
	if !strings.Contains(evs[2].Message, "db down") {
		t.Errorf("error status should carry the tool error: %+v", evs[2])
	}
	msgs := f.messages(convID)
	if len(msgs) != 4 || !strings.Contains(msgs[2], "db down") {
		t.Fatalf("tool row must persist the error text: %v", msgs)
	}
	if in2 := f.fm.Calls()[1].Input; in2[len(in2)-1].Role != schema.Tool || !strings.Contains(in2[len(in2)-1].Content, "db down") {
		t.Errorf("round 2 input must feed the error back as the tool message: %+v", in2[len(in2)-1])
	}
}

func TestStream_CallBeyondCapIsSkipped(t *testing.T) {
	f := newFixtureWithCap(t, nil, 2000, 1) // 单步上限 1
	var script []fakemodel.Chunk
	script = append(script,
		fakemodel.Chunk{ToolCalls: []schema.ToolCall{{Index: ptr(0), ID: "c1", Type: "function", Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_id":"1001"}`}}}},
		fakemodel.Chunk{ToolCalls: []schema.ToolCall{{Index: ptr(1), ID: "c2", Type: "function", Function: schema.FunctionCall{Name: "query_logistics", Arguments: `{"order_id":"1002"}`}}}},
		usageChunk(1, 1),
	)
	f.fm.AddStreamScript(script...)
	f.fm.AddStreamScript(fakemodel.Chunk{Content: "ok"}, usageChunk(1, 1))

	_, events, _ := f.svc.Stream(context.Background(), "u-1", 0, "1001 和 1002 到哪了")
	evs := collect(t, events)
	statuses := []string{}
	for _, e := range evs {
		if e.Kind == EventToolStatus {
			statuses = append(statuses, e.Status)
		}
	}
	if strings.Join(statuses, ",") != "running,running,ok,skipped" {
		t.Fatalf("statuses = %v", statuses)
	}
}

func TestStream_ReplayFromDBSkipsToolExchangeAndTrims(t *testing.T) {
	f := newFixture(t, nil, 2000)
	conv, _ := f.repo.CreateConversation(context.Background(), "u-1")
	tc := `[{"id":"x","name":"query_logistics","arguments":"{}"}]`
	_ = f.repo.AppendMessages(context.Background(), []*store.Message{
		{ConversationID: conv.ID, Role: store.RoleUser, Content: "第一问"},
		{ConversationID: conv.ID, Role: store.RoleAssistant, Content: "我帮您查", ToolCalls: &tc},
		{ConversationID: conv.ID, Role: store.RoleTool, Content: `{"x":1}`, ToolCallID: "x"},
		{ConversationID: conv.ID, Role: store.RoleAssistant, Content: "第一答"},
	})
	f.fm.AddStreamScript(fakemodel.Chunk{Content: "第二答"}, usageChunk(1, 1))

	if _, _, err := f.svc.Stream(context.Background(), "u-1", 999999, "第二问"); !errors.Is(err, ErrConversationNotFound) {
		t.Fatalf("missing conversation: err = %v", err)
	}
	id, events, err := f.svc.Stream(context.Background(), "u-1", conv.ID, "第二问")
	if err != nil || id != conv.ID {
		t.Fatalf("err=%v id=%d", err, id)
	}
	collect(t, events)
	in := f.fm.Calls()[0].Input
	joined := ""
	for _, m := range in[1:] { // 跳过 system(system prompt 里举例用了"我帮您查一下")
		joined += string(m.Role) + ":" + m.Content + "\n"
	}
	for _, want := range []string{"user:第一问", "assistant:第一答", "user:第二问"} {
		if !strings.Contains(joined, want) {
			t.Errorf("replay lacks %q:\n%s", want, joined)
		}
	}
	for _, bad := range []string{"我帮您查", `{"x":1}`} {
		if strings.Contains(joined, bad) {
			t.Errorf("tool exchange must not be replayed: %q in\n%s", bad, joined)
		}
	}
}

func TestStream_SecondTurnSeesFirstTurn(t *testing.T) {
	f := newFixture(t, nil, 2000)
	f.fm.AddStreamScript(fakemodel.Chunk{Content: "在的"}, usageChunk(1, 1))
	f.fm.AddStreamScript(fakemodel.Chunk{Content: "MH123"}, usageChunk(1, 1))
	id1, ev, _ := f.svc.Stream(context.Background(), "u-1", 0, "我订单号是 MH123")
	collect(t, ev)
	id2, ev, _ := f.svc.Stream(context.Background(), "u-1", id1, "我刚才说的订单号是多少")
	collect(t, ev)
	if id1 != id2 {
		t.Fatal("same conversation expected")
	}
	joined := ""
	for _, m := range f.fm.Calls()[1].Input {
		joined += string(m.Role) + ":" + m.Content + "\n"
	}
	if !strings.Contains(joined, "user:我订单号是 MH123") || !strings.Contains(joined, "assistant:在的") {
		t.Errorf("second turn lacks first turn:\n%s", joined)
	}
}

func TestStream_Round1UpstreamErrorPersistsUserOnly(t *testing.T) {
	f := newFixture(t, nil, 2000)
	convID, events, _ := f.svc.Stream(context.Background(), "u-1", 0, "你好")
	evs := collect(t, events)
	if len(evs) != 1 || evs[0].Kind != EventFailed || evs[0].Err == nil {
		t.Fatalf("events = %+v", evs)
	}
	if msgs := f.messages(convID); len(msgs) != 1 || msgs[0] != "user:你好" {
		t.Errorf("only the user row must be persisted: %v", msgs)
	}
}

func TestStream_CancelledContextStopsWithoutAssistantRow(t *testing.T) {
	f := newFixture(t, nil, 2000)
	f.fm.AddStreamScript(fakemodel.Chunk{Content: "您"}, fakemodel.Chunk{WaitForCancel: true}, usageChunk(1, 1))
	ctx, cancel := context.WithCancel(context.Background())
	convID, events, _ := f.svc.Stream(ctx, "u-1", 0, "你好")
	if ev := <-events; ev.Kind != EventContent {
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
	if msgs := f.messages(convID); len(msgs) != 1 {
		t.Errorf("cancelled turn must not persist an assistant row: %v", msgs)
	}
}

func TestStream_EmptyMessageIsRejected(t *testing.T) {
	f := newFixture(t, nil, 2000)
	if _, _, err := f.svc.Stream(context.Background(), "u-1", 0, "  "); !errors.Is(err, ErrEmptyMessage) {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := f.svc.Stream(context.Background(), "", 0, "你好"); !errors.Is(err, ErrEmptyUserID) {
		t.Fatalf("err = %v", err)
	}
}

func TestSanitizeContent_StripsLeakedToolMarkup(t *testing.T) {
	raw := "您好。<｜｜DSML｜｜ calls>\n<｜｜DSML｜｜ invoke name=\"query_faq\">\n<｜｜DSML｜｜ parameter name=\"keyword\" string=\"true\">退款</｜｜DSML｜｜ parameter>\n</｜｜DSML｜｜ invoke>\n</｜｜DSML｜｜ calls> 以上。"
	if got := graph.SanitizeContent(raw); got != "您好。 以上。" {
		t.Errorf("got %q", got)
	}
	if got := graph.SanitizeContent("<｜DSML｜ calls><｜DSML｜ invoke name=\"x\">y</｜DSML｜ invoke>"); got != "" {
		t.Errorf("unterminated markup must be stripped too: %q", got)
	}
	if got := graph.SanitizeContent("正常回答 **没问题**"); got != "正常回答 **没问题**" {
		t.Errorf("plain text must be untouched: %q", got)
	}
}

func TestToolCallsJSONRoundTrip(t *testing.T) {
	calls := []schema.ToolCall{{ID: "c1", Type: "function", Function: schema.FunctionCall{Name: "query_faq", Arguments: `{"keyword":"退货"}`}}}
	b, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	var back []schema.ToolCall
	if err := json.Unmarshal(b, &back); err != nil || len(back) != 1 || back[0].Function.Name != "query_faq" {
		t.Fatalf("round trip: %s %v", b, err)
	}
}

func TestStream_QueryFAQEmitsCitationsEvent(t *testing.T) {
	db := storetest.NewDB(t)
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	reg := tools.NewRegistry()
	if err := tools.RegisterBusiness(reg, &tools.Deps{
		Repo: store.NewRepo(db),
		QueryFAQ: func(ctx context.Context, question, category string) (tools.FAQOutput, error) {
			suff := true
			return tools.FAQOutput{
				Found:      true,
				Sufficient: &suff,
				Evidence:   "[1] 运费与包邮: 满99元包邮",
				Citations: []tools.Citation{
					{N: 1, ID: 42, SectionPath: "开票与配送 / 运费与包邮", Question: "运费与包邮", Answer: "满99元包邮", ContentType: "policy"},
				},
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Deps{
		Model:     fm,
		Templates: tpl,
		Repo:      store.NewRepo(db),
		Tools:     reg,
		Executor:  tools.NewExecutor(reg, time.Second, 3, 3),
	}, Options{ShopName: "喵喵优选", AgentName: "小喵"})
	if err != nil {
		t.Fatal(err)
	}
	fm.AddStreamScript(
		fakemodel.Chunk{ToolCalls: []schema.ToolCall{{Index: ptr(0), ID: "faq_1", Type: "function", Function: schema.FunctionCall{Name: "query_faq", Arguments: `{"question":"包邮门槛"}`}}}},
		usageChunk(10, 5),
	)
	fm.AddStreamScript(fakemodel.Chunk{Content: "满99元包邮[1]"}, usageChunk(20, 8))

	_, events, err := svc.Stream(context.Background(), "u-1", 0, "包邮门槛是多少")
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(t, events)
	var gotCits []tools.Citation
	for _, ev := range evs {
		if ev.Kind == EventCitations {
			gotCits = ev.Citations
		}
	}
	if len(gotCits) != 1 || gotCits[0].ID != 42 || gotCits[0].SectionPath != "开票与配送 / 运费与包邮" {
		t.Fatalf("citations event mismatch: %+v", gotCits)
	}
}

func ptr[T any](v T) *T { return &v }
