package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/tools"
)

// 外部测试包里把工具的输出类型拉近,用例正文保持干净。
type (
	OrderListOutput   = tools.OrderListOutput
	ProductListOutput = tools.ProductListOutput
	TicketOutput      = tools.TicketOutput
)

// flaky 是一个会先失败 failFirst 次再成功的工具,用来测重试 / 超时策略。
func flaky(t *testing.T, failFirst int32, sleep time.Duration) (tool.InvokableTool, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	tl, err := utils.InferTool("flaky", "测试用", func(ctx context.Context, in struct {
		X string `json:"x" jsonschema:"required"`
	}) (string, error) {
		if n.Add(1) <= failFirst {
			return "", errors.New("boom")
		}
		if sleep > 0 {
			select {
			case <-time.After(sleep):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return "ok", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tl, &n
}

func TestRegistry_RegisterAndGet(t *testing.T) {
	reg := tools.NewRegistry()
	tl, _ := flaky(t, 0, 0)
	if err := reg.Register(tl, tools.Policy{Retry: 1}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(tl, tools.Policy{}); err == nil {
		t.Fatal("duplicate tool name must be rejected")
	}
	if _, _, ok := reg.Get("nope"); ok {
		t.Fatal("unknown tool must not be found")
	}
	got, policy, ok := reg.Get("flaky")
	if !ok || got == nil || policy.Retry != 1 {
		t.Fatalf("get: ok=%v policy=%+v", ok, policy)
	}
	infos, err := reg.Infos(context.Background())
	if err != nil || len(infos) != 1 || infos[0].Name != "flaky" {
		t.Fatalf("infos: %+v %v", infos, err)
	}
	if names := reg.Names(); len(names) != 1 || names[0] != "flaky" {
		t.Fatalf("names: %v", names)
	}
}

func TestExecutor_RetriesReadToolsOnce(t *testing.T) {
	reg := tools.NewRegistry()
	tl, calls := flaky(t, 1, 0)
	_ = reg.Register(tl, tools.Policy{Retry: 1})
	ex := tools.NewExecutor(reg, time.Second, 3, 3)
	res := ex.Run(context.Background(), []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "flaky", Arguments: `{"x":"a"}`}}})
	if len(res) != 1 || !res[0].OK || res[0].Output != "ok" || res[0].Attempts != 2 || calls.Load() != 2 {
		t.Fatalf("result = %+v, calls = %d", res, calls.Load())
	}
}

func TestExecutor_GivesUpAfterRetries(t *testing.T) {
	reg := tools.NewRegistry()
	tl, _ := flaky(t, 5, 0)
	_ = reg.Register(tl, tools.Policy{Retry: 1})
	ex := tools.NewExecutor(reg, time.Second, 3, 3)
	res := ex.Run(context.Background(), []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "flaky", Arguments: `{"x":"a"}`}}})
	if res[0].OK || res[0].Attempts != 2 || !strings.Contains(res[0].Err, "boom") {
		t.Fatalf("result = %+v", res)
	}
}

func TestExecutor_WriteToolsAreNotRetried(t *testing.T) {
	reg := tools.NewRegistry()
	tl, calls := flaky(t, 1, 0)
	_ = reg.Register(tl, tools.Policy{Write: true})
	ex := tools.NewExecutor(reg, time.Second, 3, 3)
	res := ex.Run(context.Background(), []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "flaky", Arguments: `{"x":"a"}`}}})
	if res[0].OK || res[0].Attempts != 1 || calls.Load() != 1 {
		t.Fatalf("write tool must run exactly once: %+v calls=%d", res, calls.Load())
	}
}

func TestExecutor_TimeoutIsAnErrorAndConsumesRetry(t *testing.T) {
	reg := tools.NewRegistry()
	tl, _ := flaky(t, 0, 300*time.Millisecond)
	_ = reg.Register(tl, tools.Policy{Retry: 1})
	ex := tools.NewExecutor(reg, 50*time.Millisecond, 3, 3)
	start := time.Now()
	res := ex.Run(context.Background(), []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "flaky", Arguments: `{"x":"a"}`}}})
	if res[0].OK || res[0].Attempts != 2 || !strings.Contains(res[0].Err, "超时") {
		t.Fatalf("result = %+v", res)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatalf("timeout did not apply: %v", time.Since(start))
	}
}

func TestExecutor_InvalidArgumentsAreNotRetried(t *testing.T) {
	reg := tools.NewRegistry()
	tl, calls := flaky(t, 0, 0)
	_ = reg.Register(tl, tools.Policy{Retry: 1})
	ex := tools.NewExecutor(reg, time.Second, 3, 3)
	res := ex.Run(context.Background(), []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "flaky", Arguments: `{bad json`}}})
	if res[0].OK || res[0].Attempts != 1 || calls.Load() != 0 {
		t.Fatalf("result = %+v calls=%d", res, calls.Load())
	}
	if !strings.Contains(res[0].Err, "参数") {
		t.Fatalf("error should say the arguments are invalid: %+v", res)
	}
}

func TestExecutor_UnknownToolAndCap(t *testing.T) {
	reg := tools.NewRegistry()
	ex := tools.NewExecutor(reg, time.Second, 3, 2)
	calls := []schema.ToolCall{
		{ID: "c1", Function: schema.FunctionCall{Name: "ghost", Arguments: `{}`}},
		{ID: "c2", Function: schema.FunctionCall{Name: "ghost", Arguments: `{}`}},
		{ID: "c3", Function: schema.FunctionCall{Name: "ghost", Arguments: `{}`}},
	}
	res := ex.Run(context.Background(), calls)
	if len(res) != 3 {
		t.Fatalf("len = %d", len(res))
	}
	if res[0].OK || !strings.Contains(res[0].Err, "未知工具") {
		t.Fatalf("unknown tool: %+v", res[0])
	}
	if res[2].Skipped == "" || !strings.Contains(res[2].Skipped, "上限") {
		t.Fatalf("call beyond the per-turn cap must be skipped: %+v", res[2])
	}
	for i := range res {
		if res[i].ToolCallID != calls[i].ID {
			t.Fatalf("results must keep the calls' order: %+v", res)
		}
	}
}

func TestExecutor_ParallelExecution(t *testing.T) {
	reg := tools.NewRegistry()
	slow, _ := flaky(t, 0, 150*time.Millisecond)
	_ = reg.Register(slow, tools.Policy{})
	ex := tools.NewExecutor(reg, time.Second, 3, 3)
	var calls []schema.ToolCall
	for i := 0; i < 3; i++ {
		calls = append(calls, schema.ToolCall{ID: string(rune('a' + i)), Function: schema.FunctionCall{Name: "flaky", Arguments: `{"x":"a"}`}})
	}
	start := time.Now()
	res := ex.Run(context.Background(), calls)
	if time.Since(start) >= 400*time.Millisecond {
		t.Fatalf("3 × 150ms tools should run in parallel, took %v", time.Since(start))
	}
	for _, r := range res {
		if !r.OK {
			t.Fatalf("result = %+v", r)
		}
	}
}

// ---- 业务工具 ----

func newBusinessRegistry(t *testing.T) (*tools.Registry, *store.Repo) {
	t.Helper()
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	reg := tools.NewRegistry()
	search := func(_ context.Context, question string, limit int) ([]tools.FAQItem, error) {
		if limit != 3 {
			t.Fatalf("unexpected limit: %d", limit)
		}
		switch question {
		case "邮费是多少":
			return []tools.FAQItem{{Question: "运费与包邮", Answer: "未满 99 元收 6 元", Category: "配送"}}, nil
		case "后端失败":
			return nil, fmt.Errorf("index unavailable")
		default:
			return nil, nil
		}
	}
	if err := tools.RegisterBusiness(reg, &tools.Deps{Repo: repo, Now: time.Now, SearchFAQ: search}); err != nil {
		t.Fatal(err)
	}
	return reg, repo
}

func run(t *testing.T, reg *tools.Registry, ctx context.Context, name, args string) (string, error) {
	t.Helper()
	tl, _, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %s not registered", name)
	}
	return tl.InvokableRun(ctx, args)
}

func TestBusinessTools_AreRegisteredWithSchemas(t *testing.T) {
	reg, _ := newBusinessRegistry(t)
	want := []string{"create_ticket", "query_faq", "query_order", "query_product", "submit_refund"} // Names() 按字母序;ch08 起 query_logistics 迁出至物流 MCP Server
	if got := reg.Names(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("names = %v, want %v", got, want)
	}
	infos, _ := reg.Infos(context.Background())
	for _, info := range infos {
		js, err := info.ParamsOneOf.ToJSONSchema()
		if err != nil || js == nil || js.Properties.Len() == 0 {
			t.Fatalf("%s: schema must expose parameters: %v", info.Name, err)
		}
		if len(info.Desc) == 0 {
			t.Errorf("%s: description must tell the model when to use it", info.Name)
		}
	}
	// 入参契约:订单号 / 手机号都可选;商品名 / 分类都可选;FAQ 收用户问题原话
	schemas := map[string]string{}
	for _, info := range infos {
		js, _ := info.ParamsOneOf.ToJSONSchema()
		b, _ := json.Marshal(js)
		schemas[info.Name] = string(b)
	}
	for _, k := range []string{`"order_id"`, `"phone"`} {
		if !strings.Contains(schemas["query_order"], k) {
			t.Errorf("query_order schema must expose %s: %s", k, schemas["query_order"])
		}
	}
	if strings.Contains(schemas["query_order"], `"required"`) {
		t.Errorf("query_order: order_id and phone are both optional (at least one): %s", schemas["query_order"])
	}
	for _, k := range []string{`"name"`, `"category"`} {
		if !strings.Contains(schemas["query_product"], k) {
			t.Errorf("query_product schema must expose %s: %s", k, schemas["query_product"])
		}
	}
	if !strings.Contains(schemas["query_faq"], `"question"`) || strings.Contains(schemas["query_faq"], `"keyword"`) {
		t.Errorf("query_faq must take the user's question: %s", schemas["query_faq"])
	}
	// create_ticket 的 ticket_type 枚举要进 schema,模型才知道只有三个值
	tl, _, _ := reg.Get("create_ticket")
	info, _ := tl.Info(context.Background())
	js, _ := info.ParamsOneOf.ToJSONSchema()
	b, _ := json.Marshal(js)
	if !strings.Contains(string(b), "售后") || !strings.Contains(string(b), "咨询") {
		t.Fatalf("ticket_type enum missing in schema: %s", b)
	}
	if strings.Contains(string(b), "conversation_id") {
		t.Fatalf("conversation_id must be injected by the backend, not exposed to the model: %s", b)
	}
}

func decode[Out any](t *testing.T, out string) Out {
	t.Helper()
	var v Out
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("tool output is not JSON: %v\n%s", err, out)
	}
	return v
}

func TestMockTools_AreDeterministicPerInput(t *testing.T) {
	reg, _ := newBusinessRegistry(t)
	ctx := context.Background()
	o1, err := run(t, reg, ctx, "query_order", `{"order_id":"1001"}`)
	if err != nil {
		t.Fatal(err)
	}
	o1b, _ := run(t, reg, ctx, "query_order", `{"order_id":"1001"}`)
	o2, _ := run(t, reg, ctx, "query_order", `{"order_id":"1002"}`)
	if o1 != o1b || o1 == o2 {
		t.Fatal("query_order must be seeded by its input")
	}
	p1, _ := run(t, reg, ctx, "query_product", `{"name":"降噪耳机"}`)
	p1b, _ := run(t, reg, ctx, "query_product", `{"name":"降噪耳机"}`)
	p2, _ := run(t, reg, ctx, "query_product", `{"name":"咖啡机"}`)
	if p1 != p1b || p1 == p2 {
		t.Fatal("query_product must be seeded by its input")
	}
	// 内置 mock 工具:空参数都要报错
	for name, args := range map[string]string{
		"query_order": `{}`, "query_product": `{}`,
	} {
		if _, err := run(t, reg, ctx, name, args); err == nil {
			t.Errorf("%s: empty lookup key must be an error", name)
		}
	}
}

// ---- query_order:订单号或手机号,至少一个;返回订单列表;查无此单返回空列表 + 明确说明 ----

func TestQueryOrder_TwoEntryPointsAndListOutput(t *testing.T) {
	reg, _ := newBusinessRegistry(t)
	ctx := context.Background()

	byID, err := run(t, reg, ctx, "query_order", `{"order_id":"1001"}`)
	if err != nil {
		t.Fatal(err)
	}
	l := decode[OrderListOutput](t, byID)
	if len(l.Orders) != 1 || l.Orders[0].OrderID != "1001" || l.Orders[0].Status == "" || len(l.Orders[0].Items) == 0 || l.Orders[0].Amount <= 0 {
		t.Fatalf("by order_id: %+v", l)
	}

	byPhone, err := run(t, reg, ctx, "query_order", `{"phone":"13800138000"}`)
	if err != nil {
		t.Fatal(err)
	}
	pl := decode[OrderListOutput](t, byPhone)
	if len(pl.Orders) < 1 || len(pl.Orders) > 3 {
		t.Fatalf("a phone should map to 1~3 orders: %+v", pl)
	}
	for _, o := range pl.Orders {
		if !strings.HasPrefix(o.BuyerPhone, "138") || strings.Contains(o.BuyerPhone, "13800138000") {
			t.Errorf("buyer phone must be masked in output: %q", o.BuyerPhone)
		}
	}

	out, err := run(t, reg, ctx, "query_order", `{"phone":"123"}`)
	if err != nil {
		t.Fatal(err)
	}
	if l := decode[OrderListOutput](t, out); len(l.Orders) != 0 || !strings.Contains(l.Message, "未查询到") {
		t.Fatalf("malformed phone must yield an empty list with an explicit message: %s", out)
	}
	if _, err := run(t, reg, ctx, "query_order", `{}`); err == nil || !strings.Contains(err.Error(), "至少") {
		t.Fatalf("neither order_id nor phone: %v", err)
	}
}

// ---- query_product:名称关键词或分类,至少一个;最多 10 条,超出截断并注明 ----

func TestQueryProduct_TruncatesAtTenWithNote(t *testing.T) {
	reg, _ := newBusinessRegistry(t)
	ctx := context.Background()
	out, err := run(t, reg, ctx, "query_product", `{"category":"运动鞋"}`)
	if err != nil {
		t.Fatal(err)
	}
	l := decode[ProductListOutput](t, out)
	if len(l.Products) == 0 || len(l.Products) > 10 {
		t.Fatalf("1~10 products expected: %d", len(l.Products))
	}
	if l.HasMore && !strings.Contains(l.Message, "缩小") {
		t.Fatalf("truncated result must tell the model to narrow down: %s", out)
	}
	if !l.HasMore && l.Message != "" {
		t.Fatalf("no note when nothing was truncated: %s", out)
	}
	byName, _ := run(t, reg, ctx, "query_product", `{"name":"降噪耳机"}`)
	if n := decode[ProductListOutput](t, byName); len(n.Products) == 0 || n.Products[0].Price <= 0 || n.Products[0].Name == "" {
		t.Fatalf("by name: %s", byName)
	}
	if _, err := run(t, reg, ctx, "query_product", `{}`); err == nil || !strings.Contains(err.Error(), "至少") {
		t.Fatalf("neither name nor category: %v", err)
	}
}

func TestQueryFAQPreservesItsContract(t *testing.T) {
	reg, _ := newBusinessRegistry(t)
	ctx := context.Background()
	hit, err := run(t, reg, ctx, "query_faq", `{"question":"邮费是多少"}`)
	if err != nil {
		t.Fatal(err)
	}
	answer := decode[tools.FAQOutput](t, hit)
	if !answer.Found || len(answer.Results) != 1 || answer.Results[0].Question != "运费与包邮" || answer.Results[0].Answer != "未满 99 元收 6 元" || answer.Results[0].Category != "配送" {
		t.Fatalf("unexpected response: %s", hit)
	}
	miss, err := run(t, reg, ctx, "query_faq", `{"question":"没有相关内容"}`)
	if err != nil || miss != `{"found":false,"message":"未找到相关问题"}` {
		t.Fatalf("unexpected miss: %s %v", miss, err)
	}
	if _, err := run(t, reg, ctx, "query_faq", `{"question":"后端失败"}`); err == nil || !strings.Contains(err.Error(), "index unavailable") {
		t.Fatalf("expected lookup failure, got %v", err)
	}
	if _, err := run(t, reg, ctx, "query_faq", `{"keyword":"退货"}`); err == nil {
		t.Fatal("old `keyword` param must be rejected: question is required")
	}
	if _, err := run(t, reg, ctx, "query_faq", `{"question":"  "}`); err == nil {
		t.Fatal("blank question must be an error")
	}
}

func TestPolicyTimeoutOverridesExecutorDefault(t *testing.T) {
	reg := tools.NewRegistry()
	slow, err := utils.InferTool("slow_faq", "slow tool", func(ctx context.Context, _ struct{}) (string, error) {
		select {
		case <-time.After(80 * time.Millisecond):
			return "ok", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(slow, tools.Policy{Retry: 0, Timeout: 300 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	exec := tools.NewExecutor(reg, 20*time.Millisecond, 1, 1)
	res := exec.Run(context.Background(), []schema.ToolCall{{ID: "1", Function: schema.FunctionCall{Name: "slow_faq", Arguments: "{}"}}})
	if len(res) != 1 || !res[0].OK {
		t.Fatalf("expected tool-level timeout to override executor default, got %+v", res)
	}
}

// ---- create_ticket:写库 + 会话转人工 + 一句能直接念给用户听的确认话术 ----

func TestCreateTicket_WritesAndHandsOff(t *testing.T) {
	reg, repo := newBusinessRegistry(t)
	conv, _ := repo.CreateConversation(context.Background(), "u-1")
	ctx := tools.WithConversationID(context.Background(), conv.ID)

	out, err := run(t, reg, ctx, "create_ticket", `{"description":"耳机单只无声,要求退款","ticket_type":"售后"}`)
	if err != nil {
		t.Fatal(err)
	}
	tk := decode[TicketOutput](t, out)
	if !regexp.MustCompile(`^TK\d{11}$`).MatchString(tk.TicketNo) {
		t.Fatalf("ticket_no format: %+v", tk)
	}
	if !strings.Contains(tk.Message, tk.TicketNo) || !strings.Contains(tk.Message, "人工客服") {
		t.Fatalf("output must carry a confirmation the model can read aloud: %+v", tk)
	}
	got, err := repo.GetTicket(ctx, tk.TicketNo)
	if err != nil || got.ConversationID != conv.ID || got.Status != store.TicketStatusPending || got.TicketType != store.TicketTypeAfterSale {
		t.Fatalf("ticket in db: %+v %v", got, err)
	}
	c, _ := repo.GetConversation(ctx, conv.ID)
	if c.Status != store.ConversationStatusHandedOff {
		t.Fatalf("conversation must be handed off after a ticket: %q", c.Status)
	}
	second := decode[TicketOutput](t, func() string {
		s, _ := run(t, reg, ctx, "create_ticket", `{"description":"再开一张","ticket_type":"咨询"}`)
		return s
	}())
	if !strings.HasSuffix(second.TicketNo, "002") {
		t.Fatalf("second ticket of the day should be seq 002: %+v", second)
	}

	if _, err := run(t, reg, ctx, "create_ticket", `{"description":"x","ticket_type":"乱填"}`); err == nil || !strings.Contains(err.Error(), "ticket_type") {
		t.Fatalf("invalid ticket_type: %v", err)
	}
	if _, err := run(t, reg, ctx, "create_ticket", `{"description":"  ","ticket_type":"售后"}`); err == nil {
		t.Fatal("blank description must be an error")
	}
	if _, err := run(t, reg, context.Background(), "create_ticket", `{"description":"x","ticket_type":"售后"}`); err == nil {
		t.Fatal("create_ticket without a conversation in ctx must be an error")
	}
}
