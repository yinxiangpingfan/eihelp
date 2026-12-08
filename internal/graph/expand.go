package graph

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
)

const maxExpandedQueries = 3

// QueryExpander 把退款退货/售后核心场景的问题泛化成多条检索友好的查询(仅在检索侧现查现用)。
type QueryExpander interface {
	Expand(ctx context.Context, query string) []string
}

// LLMQueryExpander 使用 expand_queries.md 模板强制输出 {"queries": [...]},
// 严格取前 3 条非空去重查询;异常或全空时回落 [query],保证下游至少有一条可检索。
type LLMQueryExpander struct {
	Model     model.BaseChatModel
	Templates *prompt.Templates
}

func (e LLMQueryExpander) Expand(ctx context.Context, query string) []string {
	seed := strings.TrimSpace(query)
	if seed == "" {
		return nil
	}
	if e.Model == nil || e.Templates == nil || e.Templates.ExpandQueries == nil {
		return []string{seed}
	}
	msgs, err := e.Templates.ExpandQueries.Format(ctx, e.Templates.ExpandQueriesVars(seed))
	if err != nil {
		slog.Warn("Query 扩写模板渲染失败,回落原查询", "err", err)
		return []string{seed}
	}
	resp, err := e.Model.Generate(ctx, msgs)
	if err != nil || resp == nil {
		if ctx.Err() == nil {
			slog.Warn("Query 扩写调用失败,回落原查询", "err", err)
		}
		return []string{seed}
	}
	qs := ParseExpandedQueriesJSON(resp.Content)
	if len(qs) == 0 {
		return []string{seed}
	}
	return qs
}

// ParseExpandedQueriesJSON 解析 {"queries": [...]} 单字段 JSON(兼容代码块围栏),
// 去空去重并最多返回 3 条。
func ParseExpandedQueriesJSON(raw string) []string {
	clean := stripCodeFence(raw)
	if clean == "" {
		return nil
	}
	var parsed struct {
		Queries []string `json:"queries"`
	}
	if err := json.Unmarshal([]byte(clean), &parsed); err != nil {
		return nil
	}
	seen := make(map[string]bool, maxExpandedQueries)
	out := make([]string, 0, maxExpandedQueries)
	for _, q := range parsed.Queries {
		q = strings.TrimSpace(q)
		if q == "" || seen[q] {
			continue
		}
		seen[q] = true
		out = append(out, q)
		if len(out) == maxExpandedQueries {
			break
		}
	}
	return out
}
