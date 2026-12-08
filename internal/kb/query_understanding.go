package kb

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

const queryRewriteSystemPrompt = `你是电商客服检索前的 Query 归一化器。把用户口语、模糊、带情绪的问法改写成简洁标准的问法,并给出同义词/近义扩展词(用于关键词召回)。
要求:
- standard: 一句话标准问法,去掉口语、情绪与废话,保留关键实体(型号、品类、政策词)。
- expanded: 3-6 个与问题相关的同义词/近义词/别称(如「邮费↔运费」「多久到↔时效」),只列词,不含原词。
- 严禁臆造原问题没有的实体或型号。
- 必须严格输出合法 JSON 对象,不要输出 markdown 代码块或额外解释,格式: {"standard":"...","expanded":["..."]}`

// QueryUnderstanding holds the normalized standard query and BM25-only synonym terms.
type QueryUnderstanding struct {
	Standard string   `json:"standard"`
	Expanded []string `json:"expanded"`
}

// QueryUnderstander normalizes colloquial queries before retrieval.
type QueryUnderstander interface {
	Understand(ctx context.Context, rawQuery string) QueryUnderstanding
}

// LLMQueryUnderstander uses a json_object ChatModel to rewrite queries (fail-open).
type LLMQueryUnderstander struct {
	Model model.BaseChatModel
}

// Understand rewrites rawQuery into a standard query + synonym expansions.
// On any model or JSON error it fails open to the original query with no expansions.
func (u LLMQueryUnderstander) Understand(ctx context.Context, rawQuery string) QueryUnderstanding {
	raw := strings.TrimSpace(rawQuery)
	if raw == "" || u.Model == nil {
		return QueryUnderstanding{Standard: raw}
	}
	msgs := []*schema.Message{
		schema.SystemMessage(queryRewriteSystemPrompt),
		schema.UserMessage("用户问法: " + raw),
	}
	resp, err := u.Model.Generate(ctx, msgs)
	if err != nil || resp == nil {
		slog.Warn("query 改写失败,回落原问题", "err", err)
		return QueryUnderstanding{Standard: raw}
	}
	var parsed QueryUnderstanding
	if err := json.Unmarshal([]byte(stripJSONFence(resp.Content)), &parsed); err != nil {
		slog.Warn("query 改写 JSON 解析失败,回落原问题", "err", err)
		return QueryUnderstanding{Standard: raw}
	}
	std := strings.TrimSpace(parsed.Standard)
	if std == "" {
		std = raw
	}
	seen := map[string]bool{std: true}
	expanded := make([]string, 0, len(parsed.Expanded))
	for _, term := range parsed.Expanded {
		t := strings.TrimSpace(term)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		expanded = append(expanded, t)
	}
	return QueryUnderstanding{Standard: std, Expanded: expanded}
}

// BuildBM25Text appends synonym expansions to the standard query for BM25 recall only.
func BuildBM25Text(standard string, expanded []string) string {
	std := strings.TrimSpace(standard)
	if len(expanded) == 0 {
		return std
	}
	parts := make([]string, 0, 1+len(expanded))
	if std != "" {
		parts = append(parts, std)
	}
	for _, t := range expanded {
		if s := strings.TrimSpace(t); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " ")
}

func stripJSONFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "```") {
		if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
			trimmed = trimmed[idx+1:]
		}
		if end := strings.LastIndex(trimmed, "```"); end >= 0 {
			trimmed = trimmed[:end]
		}
	}
	return strings.TrimSpace(trimmed)
}
