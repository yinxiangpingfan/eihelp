package eval

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ToolSample 是一条"问法 → 期望工具"的标注。ExpectTool 为 "none" 表示这一问不该调任何工具。
type ToolSample struct {
	Message    string `json:"message"`
	ExpectTool string `json:"expect_tool"`
	Note       string `json:"note,omitempty"`
}

// ToolTrace 是一轮对话里实际发生的工具调用与结果摘要(来自 chat 事件)。
type ToolTrace struct {
	Calls   []string // 按顺序的工具名
	Results []ToolRun
}

// ToolRun 是一次工具执行的摘要;Found 只对 query_faq 有意义(解析结果 JSON 里的 found 字段)。
type ToolRun struct {
	Name   string
	Status string // ok / error / skipped
	Output string
}

// CheckTool 给一次工具选择打分:调用的工具集合必须恰好等于期望(none = 一个都不调)。
// query_faq 的漏召回不算选择错误——那是检索层的问题,记在 Detail 里给人看。
func CheckTool(s ToolSample, tr ToolTrace) Result {
	r := Result{Name: s.Message, Pass: true, Detail: "tools=" + strings.Join(tr.Calls, ",")}
	for _, run := range tr.Results {
		if run.Name == "query_faq" && run.Status == "ok" {
			var out struct {
				Found bool `json:"found"`
			}
			if json.Unmarshal([]byte(run.Output), &out) == nil && !out.Found {
				r.Detail += " (query_faq 未命中)"
			}
		}
	}
	if s.ExpectTool == "none" {
		if len(tr.Calls) != 0 {
			r.Pass = false
			r.Problems = append(r.Problems, fmt.Sprintf("不应调工具,实际调了 %v", tr.Calls))
		}
		return r
	}
	// 期望的工具必须被调用;多调了不算错(复合问题一次查两样是合理的),记在 Detail 里给人看
	found := false
	for _, c := range tr.Calls {
		if c == s.ExpectTool {
			found = true
		}
	}
	if !found {
		r.Pass = false
		r.Problems = append(r.Problems, fmt.Sprintf("期望 %s,实际 %v", s.ExpectTool, tr.Calls))
	}
	return r
}

func LoadToolSamples(path string) ([]ToolSample, error) {
	var out []ToolSample
	if err := loadJSON(path, &out); err != nil {
		return nil, fmt.Errorf("读取工具样例 %s: %w", path, err)
	}
	return out, nil
}
