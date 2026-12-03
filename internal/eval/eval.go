// Package eval 用标注样例给 Prompt 产出打分——这是"纯 Prompt 产出不写单测,改跑评估集"的落地。
//
// 提取样例看三个字段是否命中(order_id / request_type 严格相等,expected_solution 只要求包含关键词,
// 剩下交给人目检);对话场景看最后一句回复是否满足包含/不包含规则,并把原文打出来给人看。
package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
)

// ExtractSample 是一条售后描述及其标注。
type ExtractSample struct {
	Text     string        `json:"text"`
	Expected ExtractExpect `json:"expected"`
	Note     string        `json:"note,omitempty"`
}

// ExtractExpect 是标注:order_id 为 null 表示原文没有订单号;ExpectedSolutionAny 为空表示不检查方案措辞。
type ExtractExpect struct {
	OrderID             *string  `json:"order_id"`
	RequestType         string   `json:"request_type"`
	ExpectedSolutionAny []string `json:"expected_solution_contains_any,omitempty"`
}

// ChatScenario 是一段多轮对话及其对最后一句回复的规则。
type ChatScenario struct {
	Name       string   `json:"name"`
	Turns      []string `json:"turns"`
	ExpectLast ChatRule `json:"expect_last"`
	Note       string   `json:"note,omitempty"`
}

// ChatRule 是对回复的规则:ContainsAny 至少命中一个,NotContains 一个都不能出现。
type ChatRule struct {
	ContainsAny []string `json:"contains_any"`
	NotContains []string `json:"not_contains"`
}

// Result 是一条样例的打分结果。
type Result struct {
	Name     string
	Pass     bool
	Problems []string
	Detail   string
}

// CheckExtract 给一次提取结果打分;ticket 为 nil 表示这次调用失败。
func CheckExtract(s ExtractSample, ticket *aftersales.Ticket) Result {
	r := Result{Name: s.Text, Pass: true}
	if ticket == nil {
		r.Pass = false
		r.Problems = append(r.Problems, "调用失败,没有结果")
		return r
	}
	r.Detail = fmt.Sprintf("order_id=%s request_type=%q expected_solution=%q",
		nilString(ticket.OrderID), ticket.RequestType, ticket.ExpectedSolution)
	if !sameOptional(s.Expected.OrderID, ticket.OrderID) {
		r.Pass = false
		r.Problems = append(r.Problems, fmt.Sprintf("order_id 期望 %s,实际 %s", nilString(s.Expected.OrderID), nilString(ticket.OrderID)))
	}
	if s.Expected.RequestType != ticket.RequestType {
		r.Pass = false
		r.Problems = append(r.Problems, fmt.Sprintf("request_type 期望 %q,实际 %q", s.Expected.RequestType, ticket.RequestType))
	}
	if len(s.Expected.ExpectedSolutionAny) > 0 && !containsAny(ticket.ExpectedSolution, s.Expected.ExpectedSolutionAny) {
		r.Pass = false
		r.Problems = append(r.Problems, fmt.Sprintf("expected_solution 应包含 %v 之一,实际 %q", s.Expected.ExpectedSolutionAny, ticket.ExpectedSolution))
	}
	return r
}

// CheckChat 给一段对话的最后一句回复打分;replies 比 turns 少说明中途失败。
func CheckChat(sc ChatScenario, replies []string) Result {
	r := Result{Name: sc.Name, Pass: true}
	if len(replies) < len(sc.Turns) {
		r.Pass = false
		r.Problems = append(r.Problems, fmt.Sprintf("只有 %d/%d 轮回复,中途失败", len(replies), len(sc.Turns)))
	}
	if len(replies) == 0 {
		return r
	}
	last := replies[len(replies)-1]
	r.Detail = last
	if len(sc.ExpectLast.ContainsAny) > 0 && !containsAny(last, sc.ExpectLast.ContainsAny) {
		r.Pass = false
		r.Problems = append(r.Problems, fmt.Sprintf("最后一句应包含 %v 之一", sc.ExpectLast.ContainsAny))
	}
	for _, bad := range sc.ExpectLast.NotContains {
		if strings.Contains(last, bad) {
			r.Pass = false
			r.Problems = append(r.Problems, fmt.Sprintf("最后一句不应出现 %q", bad))
		}
	}
	return r
}

func LoadExtractSamples(path string) ([]ExtractSample, error) {
	var out []ExtractSample
	if err := loadJSON(path, &out); err != nil {
		return nil, fmt.Errorf("读取提取样例 %s: %w", path, err)
	}
	return out, nil
}

func LoadChatScenarios(path string) ([]ChatScenario, error) {
	var out []ChatScenario
	if err := loadJSON(path, &out); err != nil {
		return nil, fmt.Errorf("读取对话场景 %s: %w", path, err)
	}
	return out, nil
}

func loadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func containsAny(s string, any []string) bool {
	for _, a := range any {
		if strings.Contains(s, a) {
			return true
		}
	}
	return false
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func sameOptional(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func nilString(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}
