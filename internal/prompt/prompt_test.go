package prompt

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func mustLoad(t *testing.T) *Templates {
	t.Helper()
	tpl, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return tpl
}

func TestLoad_ChatTemplateRendersSystemThenHistory(t *testing.T) {
	tpl := mustLoad(t)
	history := []*schema.Message{schema.UserMessage("你们卖猫粮吗?"), schema.AssistantMessage("卖的~", nil), schema.UserMessage("怎么退换货?")}
	msgs, err := tpl.Chat.Format(context.Background(), tpl.ChatVars("喵喵优选", "小喵", history))
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("want system + 3 history, got %d", len(msgs))
	}
	if msgs[0].Role != schema.System {
		t.Errorf("msgs[0].Role = %s, want system", msgs[0].Role)
	}
	if !strings.Contains(msgs[0].Content, "喵喵优选") || !strings.Contains(msgs[0].Content, "小喵") {
		t.Errorf("shop/agent variables not rendered: %q", msgs[0].Content)
	}
	for i, want := range []string{"你们卖猫粮吗?", "卖的~", "怎么退换货?"} {
		if msgs[i+1].Content != want {
			t.Errorf("history order broken at %d: got %q want %q", i, msgs[i+1].Content, want)
		}
	}
	if msgs[3].Role != schema.User {
		t.Errorf("latest message must be the user's, got %s", msgs[3].Role)
	}
}

func TestLoad_ChatSystemCarriesRoleAndConstraints(t *testing.T) {
	tpl := mustLoad(t)
	msgs, err := tpl.Chat.Format(context.Background(), tpl.ChatVars("X", "Y", nil))
	if err != nil {
		t.Fatal(err)
	}
	sys := msgs[0].Content
	for _, kw := range []string{"客服", "不臆造", "订单号", "人工客服", "以平台售后规则为准", "不承诺", "安抚"} {
		if !strings.Contains(sys, kw) {
			t.Errorf("system prompt must mention %q:\n%s", kw, sys)
		}
	}
	if strings.Contains(sys, "{shop_name}") || strings.Contains(sys, "{agent_name}") || strings.Contains(sys, "{{") {
		t.Errorf("unresolved template syntax in rendered system prompt:\n%s", sys)
	}
}

func TestLoad_ChatMissingVariableIsError(t *testing.T) {
	tpl := mustLoad(t)
	if _, err := tpl.Chat.Format(context.Background(), map[string]any{"history": nil}); err == nil {
		t.Fatal("missing shop_name/agent_name must fail loudly instead of rendering an empty persona")
	}
}

func TestLoad_ExtractTemplateRendersSystemAndUserText(t *testing.T) {
	tpl := mustLoad(t)
	msgs, err := tpl.Extract.Format(context.Background(), tpl.ExtractVars("订单 MH1 坏了要退款"))
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Role != schema.System || msgs[1].Role != schema.User {
		t.Fatalf("want [system, user], got %+v", msgs)
	}
	if msgs[1].Content != "订单 MH1 坏了要退款" {
		t.Errorf("user text not rendered verbatim: %q", msgs[1].Content)
	}
	sys := msgs[0].Content
	// DeepSeek 的 json_object 模式硬要求 prompt 里出现 "json" 这个词,否则直接拒绝
	if !strings.Contains(strings.ToLower(sys), "json") {
		t.Errorf("extract prompt must mention json:\n%s", sys)
	}
	for _, kw := range []string{"order_id", "request_type", "expected_solution", "退款", "换货", "维修", "投诉", "其他", "禁止编造"} {
		if !strings.Contains(sys, kw) {
			t.Errorf("extract prompt must mention %q:\n%s", kw, sys)
		}
	}
	// JSON 示例的花括号必须真的渲染成花括号(模板里写成 {{ }} 转义)
	if !strings.Contains(sys, `{"order_id"`) || strings.Contains(sys, "{{") {
		t.Errorf("JSON example braces not unescaped:\n%s", sys)
	}
}

func TestLoad_AgentTemplateCarriesToolPrinciples(t *testing.T) {
	tpl := mustLoad(t)
	msgs, err := tpl.Agent.Format(context.Background(), tpl.ChatVars("喵喵优选", "小喵", []*schema.Message{schema.UserMessage("1001 到哪了")}))
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Role != schema.System || msgs[1].Content != "1001 到哪了" {
		t.Fatalf("want [system, user], got %+v", msgs)
	}
	sys := msgs[0].Content
	for _, kw := range []string{"喵喵优选", "小喵", "工具使用原则", "必须先调用", "query_faq", "create_ticket", "唯一事实来源", "暂时查不到", "以平台售后规则为准", "人工客服", "不臆造"} {
		if !strings.Contains(sys, kw) {
			t.Errorf("agent system prompt must mention %q:\n%s", kw, sys)
		}
	}
	if strings.Contains(sys, "{") {
		t.Errorf("unresolved template syntax:\n%s", sys)
	}
}

func TestLoad_UserTextWithBracesIsNotTreatedAsVariable(t *testing.T) {
	tpl := mustLoad(t)
	// 用户原文里的花括号不能被当成模板变量(用户消息是变量值,不是模板)
	msgs, err := tpl.Extract.Format(context.Background(), tpl.ExtractVars("{我想退} 这单 {order_id}"))
	if err != nil {
		t.Fatal(err)
	}
	if msgs[1].Content != "{我想退} 这单 {order_id}" {
		t.Errorf("user text mangled: %q", msgs[1].Content)
	}
}
