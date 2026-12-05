package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
)

func strp(s string) *string { return &s }

func TestCheckExtract(t *testing.T) {
	sample := ExtractSample{
		Text: "订单 MH1 坏了要退款",
		Expected: ExtractExpect{
			OrderID:             strp("MH1"),
			RequestType:         "退款",
			ExpectedSolutionAny: []string{"退款"},
		},
	}
	t.Run("all hit", func(t *testing.T) {
		r := CheckExtract(sample, &aftersales.Ticket{OrderID: strp("MH1"), RequestType: "退款", ExpectedSolution: "要求退款到原账户"})
		if !r.Pass || len(r.Problems) != 0 {
			t.Errorf("r = %+v", r)
		}
	})
	t.Run("wrong order id", func(t *testing.T) {
		r := CheckExtract(sample, &aftersales.Ticket{OrderID: strp("MH2"), RequestType: "退款", ExpectedSolution: "退款"})
		if r.Pass || !containsProblem(r, "order_id") {
			t.Errorf("r = %+v", r)
		}
	})
	t.Run("nil ticket is a failure", func(t *testing.T) {
		if r := CheckExtract(sample, nil); r.Pass {
			t.Errorf("nil ticket must fail: %+v", r)
		}
	})
	t.Run("order id expected null", func(t *testing.T) {
		s := sample
		s.Expected.OrderID = nil
		s.Expected.ExpectedSolutionAny = nil
		if r := CheckExtract(s, &aftersales.Ticket{RequestType: "退款", ExpectedSolution: "x"}); !r.Pass {
			t.Errorf("r = %+v", r)
		}
		if r := CheckExtract(s, &aftersales.Ticket{OrderID: strp("MH9"), RequestType: "退款", ExpectedSolution: "x"}); r.Pass {
			t.Errorf("invented order id must fail: %+v", r)
		}
	})
	t.Run("solution must contain one of the expected words", func(t *testing.T) {
		r := CheckExtract(sample, &aftersales.Ticket{OrderID: strp("MH1"), RequestType: "退款", ExpectedSolution: "换新"})
		if r.Pass || !containsProblem(r, "expected_solution") {
			t.Errorf("r = %+v", r)
		}
	})
}

func containsProblem(r Result, substr string) bool {
	for _, p := range r.Problems {
		if contains(p, substr) {
			return true
		}
	}
	return false
}

func TestCheckChat(t *testing.T) {
	sc := ChatScenario{
		Name:  "两轮接上下文",
		Turns: []string{"a", "b"},
		ExpectLast: ChatRule{
			ContainsAny: []string{"MH1", "订单号"},
			NotContains: []string{"抱歉,我没有查询到"},
		},
	}
	t.Run("pass", func(t *testing.T) {
		if r := CheckChat(sc, []string{"好的", "您的订单号是 MH1"}); !r.Pass {
			t.Errorf("r = %+v", r)
		}
	})
	t.Run("forbidden phrase", func(t *testing.T) {
		if r := CheckChat(sc, []string{"好的", "抱歉,我没有查询到订单号 MH1"}); r.Pass {
			t.Errorf("r = %+v", r)
		}
	})
	t.Run("missing all expected", func(t *testing.T) {
		if r := CheckChat(sc, []string{"好的", "请问是哪一单?"}); r.Pass {
			t.Errorf("r = %+v", r)
		}
	})
	t.Run("fewer replies than turns is a failure", func(t *testing.T) {
		if r := CheckChat(sc, []string{"好的"}); r.Pass {
			t.Errorf("r = %+v", r)
		}
	})
}

func TestCheckTool(t *testing.T) {
	t.Run("right tool", func(t *testing.T) {
		r := CheckTool(ToolSample{Message: "q", ExpectTool: "query_logistics"}, ToolTrace{Calls: []string{"query_logistics"}})
		if !r.Pass {
			t.Errorf("r = %+v", r)
		}
	})
	t.Run("wrong tool", func(t *testing.T) {
		r := CheckTool(ToolSample{Message: "q", ExpectTool: "query_order"}, ToolTrace{Calls: []string{"query_logistics"}})
		if r.Pass || !containsProblem(r, "query_order") {
			t.Errorf("r = %+v", r)
		}
	})
	t.Run("none expected", func(t *testing.T) {
		if CheckTool(ToolSample{Message: "q", ExpectTool: "none"}, ToolTrace{}).Pass != true {
			t.Error("no tools must pass")
		}
		if CheckTool(ToolSample{Message: "q", ExpectTool: "none"}, ToolTrace{Calls: []string{"query_faq"}}).Pass {
			t.Error("unexpected tool must fail")
		}
	})
	t.Run("faq miss is recorded but not a selection error", func(t *testing.T) {
		r := CheckTool(ToolSample{Message: "邮费", ExpectTool: "query_faq"}, ToolTrace{
			Calls:   []string{"query_faq"},
			Results: []ToolRun{{Name: "query_faq", Status: "ok", Output: `{"found":false,"message":"未找到相关问题"}`}},
		})
		if !r.Pass || !strings.Contains(r.Detail, "未命中") {
			t.Errorf("r = %+v", r)
		}
	})
}

func TestLoadToolSamples(t *testing.T) {
	samples, err := LoadToolSamples("../../testdata/eval/tool_samples.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) < 10 {
		t.Errorf("tool samples must be ≥ 10, got %d", len(samples))
	}
	for _, s := range samples {
		if s.Message == "" || s.ExpectTool == "" {
			t.Errorf("sample needs message and expect_tool: %+v", s)
		}
		switch s.ExpectTool {
		case "none", "query_order", "query_product", "query_logistics", "query_faq", "create_ticket":
		default:
			t.Errorf("unknown expect_tool %q", s.ExpectTool)
		}
	}
}

func TestLoadSamples(t *testing.T) {
	dir := t.TempDir()
	extract := `[{"text":"a","expected":{"order_id":null,"request_type":"退款"}},{"text":"b","expected":{"order_id":"X","request_type":"换货","expected_solution_contains_any":["换"]}}]`
	chat := `[{"name":"n","turns":["t1","t2"],"expect_last":{"contains_any":["x"]}}]`
	mustWrite(t, filepath.Join(dir, "extract_samples.json"), extract)
	mustWrite(t, filepath.Join(dir, "chat_scenarios.json"), chat)

	es, err := LoadExtractSamples(filepath.Join(dir, "extract_samples.json"))
	if err != nil || len(es) != 2 || es[0].Expected.OrderID != nil || *es[1].Expected.OrderID != "X" || es[1].Expected.ExpectedSolutionAny[0] != "换" {
		t.Errorf("extract samples = %+v, err = %v", es, err)
	}
	cs, err := LoadChatScenarios(filepath.Join(dir, "chat_scenarios.json"))
	if err != nil || len(cs) != 1 || len(cs[0].Turns) != 2 || cs[0].ExpectLast.ContainsAny[0] != "x" {
		t.Errorf("chat scenarios = %+v, err = %v", cs, err)
	}
	if _, err := LoadExtractSamples(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file must be an error")
	}
}

func TestLoadRealSampleFiles(t *testing.T) {
	es, err := LoadExtractSamples("../../testdata/eval/extract_samples.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(es) < 10 {
		t.Errorf("extract samples must be ≥ 10, got %d", len(es))
	}
	for _, s := range es {
		if s.Text == "" || s.Expected.RequestType == "" {
			t.Errorf("sample needs text and request_type: %+v", s)
		}
		if s.Expected.OrderID != nil && !contains(s.Text, *s.Expected.OrderID) {
			t.Errorf("expected order id must appear in the text (否则交叉核对会把它置空): %+v", s)
		}
	}
	cs, err := LoadChatScenarios("../../testdata/eval/chat_scenarios.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) < 5 {
		t.Errorf("chat scenarios must be ≥ 5, got %d", len(cs))
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
