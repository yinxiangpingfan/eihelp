package graph

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func TestRouteForIntent_AllEightIntentsAndFallback(t *testing.T) {
	cases := []struct {
		intent string
		want   string
	}{
		{IntentProduct, RouteKnowledge},
		{IntentRefund, RouteRefundFlow},
		{IntentAfterSale, RouteRefundFlow},
		{IntentLogistics, RouteBusiness},
		{IntentOrder, RouteBusiness},
		{IntentHuman, RouteBusiness},
		{IntentComplaint, RouteComplaint},
		{IntentChitchat, RouteScriptReply},
		{IntentOther, RouteScriptReply},
		{"", RouteBusiness},
		{"未知分类", RouteBusiness},
	}
	for _, tc := range cases {
		if got := RouteForIntent(tc.intent); got != tc.want {
			t.Errorf("RouteForIntent(%q) = %q, want %q", tc.intent, got, tc.want)
		}
	}
}

func TestParseIntentJSON(t *testing.T) {
	t.Run("plain two-field json", func(t *testing.T) {
		r := ParseIntentJSON(`{"intent":"投诉","confidence":0.98}`)
		if r.Fallback || r.Intent != IntentComplaint || r.Confidence != 0.98 {
			t.Fatalf("unexpected result: %+v", r)
		}
	})
	t.Run("fenced json clamps confidence", func(t *testing.T) {
		r := ParseIntentJSON("```json\n{\"intent\":\"退款退货\",\"confidence\":1.2}\n```")
		if r.Fallback || r.Intent != IntentRefund || r.Confidence != 1.0 {
			t.Fatalf("unexpected result: %+v", r)
		}
	})
	t.Run("other intent is valid", func(t *testing.T) {
		r := ParseIntentJSON(`{"intent":"其他","confidence":0.85}`)
		if r.Fallback || r.Intent != IntentOther || r.Confidence != 0.85 || RouteForIntent(r.Intent) != RouteScriptReply {
			t.Fatalf("unexpected other result: %+v", r)
		}
	})
	t.Run("invalid intent falls back to other", func(t *testing.T) {
		r := ParseIntentJSON(`{"intent":"随便聊聊","confidence":0.8}`)
		if !r.Fallback || r.Intent != IntentOther || r.Confidence != 0 || RouteForIntent(r.Intent) != RouteScriptReply {
			t.Fatalf("want fallback to IntentOther, got %+v", r)
		}
	})
	t.Run("malformed json falls back to other", func(t *testing.T) {
		r := ParseIntentJSON(`not json`)
		if !r.Fallback || r.Intent != IntentOther || r.Confidence != 0 {
			t.Fatalf("want fallback to IntentOther, got %+v", r)
		}
	})
}

func TestLLMIntentClassifier_SuccessAndErrorFallback(t *testing.T) {
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	fm.AddGenerateContent(`{"intent":"物流","confidence":0.92}`)
	fm.AddGenerateError(errors.New("upstream down"))

	clf := LLMIntentClassifier{Model: fm, Templates: tpl}

	r1 := clf.Classify(context.Background(), "订单 1001 的物流到哪了", "")
	if r1.Fallback || r1.Intent != IntentLogistics || RouteForIntent(r1.Intent) != RouteBusiness {
		t.Fatalf("r1 mismatch: %+v", r1)
	}
	r2 := clf.Classify(context.Background(), "再问一句", "用户:查订单1001")
	if !r2.Fallback || r2.Intent != IntentOther || RouteForIntent(r2.Intent) != RouteScriptReply {
		t.Fatalf("r2 want fallback to IntentOther, got %+v", r2)
	}
}

// TestIntentPrompt_LiveSamples 用 18 条标注样例实测 ch06 四件套 Prompt(含边界 few-shot 与「其他」兜底)。
func TestIntentPrompt_LiveSamples(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_PROMPT") != "1" && os.Getenv("EIHELP_LIVE_INTENT") != "1" {
		t.Skip("set EIHELP_LIVE_PROMPT=1 to run live intent prompt validation")
	}
	cfg, err := config.Load("../../.env")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	m, err := llm.NewFactory(cfg).Extract(context.Background())
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	clf := LLMIntentClassifier{Model: m, Templates: tpl}

	samples := []struct {
		query      string
		wantIntent string
		wantRoute  string
	}{
		{"满多少钱包邮，不满怎么收运费", IntentProduct, RouteKnowledge},
		{"MH-LP100 智能猫砂盆适用多重的猫", IntentProduct, RouteKnowledge},
		{"七天无理由退货的运费谁出", IntentProduct, RouteKnowledge},
		{"你们退换货政策是什么", IntentProduct, RouteKnowledge},
		{"订单 1001 的智能猫砂盆能退吗", IntentRefund, RouteRefundFlow},
		{"这个还能退吗", IntentRefund, RouteRefundFlow},
		{"我买的耳机想申请退款", IntentRefund, RouteRefundFlow},
		{"订单 1001 收到的东西坏了，怎么安排保修维修", IntentAfterSale, RouteRefundFlow},
		{"我的猫爬架坏了能保修吗", IntentAfterSale, RouteRefundFlow},
		{"订单 1001 的物流到哪了", IntentLogistics, RouteBusiness},
		{"帮我查一下订单 2002 的快递进度", IntentLogistics, RouteBusiness},
		{"查一下手机号 13800138000 下的订单", IntentOrder, RouteBusiness},
		{"帮我查一下手机号 13800138000 下的订单，顺便看看第一单的物流到哪了", IntentOrder, RouteBusiness},
		{"我要投诉，你们服务太差了", IntentComplaint, RouteComplaint},
		{"太离谱了，我要投诉你们客服并找领导处理", IntentComplaint, RouteComplaint},
		{"帮我建个工单", IntentHuman, RouteBusiness},
		{"我的智能猫砂盆漏电了，帮我建个工单跟进", IntentHuman, RouteBusiness},
		{"我想转人工客服处理一下这个问题", IntentHuman, RouteBusiness},
		{"你好呀", IntentChitchat, RouteScriptReply},
		{"帮我写一首关于春天的七言绝句", IntentOther, RouteScriptReply},
		{"用 Go 语言帮我写一个快速排序算法", IntentOther, RouteScriptReply},
	}

	routeOK, intentOK := 0, 0
	for _, s := range samples {
		res := clf.Classify(context.Background(), s.query, "")
		gotRoute := RouteForIntent(res.Intent)
		if res.Fallback {
			t.Errorf("query=%q unexpectedly fell back (reason=%q)", s.query, res.Reason)
		}
		if res.Intent == s.wantIntent {
			intentOK++
		}
		if gotRoute == s.wantRoute {
			routeOK++
		} else {
			t.Errorf("query=%q got intent=%q (conf=%.2f) route=%q, want intent=%q route=%q",
				s.query, res.Intent, res.Confidence, gotRoute, s.wantIntent, s.wantRoute)
		}
		t.Logf("query=%q -> intent=%q conf=%.2f route=%q", s.query, res.Intent, res.Confidence, gotRoute)
	}
	t.Logf("live intent accuracy: intent=%d/%d route=%d/%d", intentOK, len(samples), routeOK, len(samples))
}
