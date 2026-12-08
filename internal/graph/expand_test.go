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

func TestParseExpandedQueriesJSON(t *testing.T) {
	got := ParseExpandedQueriesJSON("```json\n{\"queries\":[\"蓝牙耳机退货政策\",\"蓝牙耳机退货政策\",\"退货运费\",\"拆封退货条件\",\"第四条截断\"]}\n```")
	if len(got) != 3 || got[0] != "蓝牙耳机退货政策" || got[1] != "退货运费" || got[2] != "拆封退货条件" {
		t.Fatalf("unexpected parsed queries: %#v", got)
	}
	if bad := ParseExpandedQueriesJSON("not json"); len(bad) != 0 {
		t.Fatalf("expected empty on malformed json, got %#v", bad)
	}
}

func TestLLMQueryExpander_SuccessAndFallback(t *testing.T) {
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	fm.AddGenerateContent(`{"queries":["猫砂盆退货条件","已签收商品七天无理由退货","猫砂盆拆封能否退货"]}`)
	fm.AddGenerateContent(`{"queries":[]}`)
	fm.AddGenerateError(errors.New("upstream 502"))

	exp := LLMQueryExpander{Model: fm, Templates: tpl}

	q1 := exp.Expand(context.Background(), "订单 1001 的智能猫砂盆能退吗 已签收")
	if len(q1) != 3 {
		t.Fatalf("want 3 queries, got %#v", q1)
	}
	q2 := exp.Expand(context.Background(), "空结果回落")
	if len(q2) != 1 || q2[0] != "空结果回落" {
		t.Fatalf("want fallback to seed on empty array, got %#v", q2)
	}
	q3 := exp.Expand(context.Background(), "报错回落")
	if len(q3) != 1 || q3[0] != "报错回落" {
		t.Fatalf("want fallback to seed on model error, got %#v", q3)
	}
}

func TestExpandQueriesPrompt_LiveSamples(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_PROMPT") != "1" {
		t.Skip("set EIHELP_LIVE_PROMPT=1 to run live expand_queries prompt validation")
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
	exp := LLMQueryExpander{Model: m, Templates: tpl}

	for _, seed := range []string{
		"订单 1001 的智能猫砂盆能申请退货吗 已签收",
		"猫爬架坏了能申请保修吗 已完成",
	} {
		qs := exp.Expand(context.Background(), seed)
		t.Logf("expand %q -> %#v", seed, qs)
		if len(qs) != 3 {
			t.Errorf("seed=%q expected 3 expanded queries, got %d: %#v", seed, len(qs), qs)
		}
	}
}
