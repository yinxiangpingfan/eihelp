package graph

import (
	"context"
	"log/slog"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
)

// CorefResolver 把带指代或口语模糊的用户问句补全成独立完整的标准问句。
// 已完整且指代明确时原样透传;出错兜底返回原句,绝不阻断下游。
type CorefResolver interface {
	Resolve(ctx context.Context, query, history string) string
}

// LLMCorefResolver 使用 coref.md 模板结合最近对话历史完成指代消解与口语归一。
type LLMCorefResolver struct {
	Model     model.BaseChatModel
	Templates *prompt.Templates
}

func (r LLMCorefResolver) Resolve(ctx context.Context, query, history string) string {
	orig := strings.TrimSpace(query)
	if orig == "" || r.Model == nil || r.Templates == nil || r.Templates.Coref == nil {
		return orig
	}
	msgs, err := r.Templates.Coref.Format(ctx, r.Templates.CorefVars(orig, history))
	if err != nil {
		slog.Warn("指代消解模板渲染失败,回落原句", "err", err)
		return orig
	}
	resp, err := r.Model.Generate(ctx, msgs)
	if err != nil || resp == nil {
		if ctx.Err() == nil {
			slog.Warn("指代消解调用失败,回落原句", "err", err)
		}
		return orig
	}
	text := cleanCorefOutput(resp.Content)
	if text == "" {
		return orig
	}
	return text
}

func cleanCorefOutput(raw string) string {
	s := strings.TrimSpace(SanitizeContent(raw))
	// 只剥离成对的外层引号,避免把句末如「什么是「七天无理由」」里的闭合引号误剥掉。
	pairs := [][2]string{{"\"", "\""}, {"'", "'"}, {"“", "”"}, {"「", "」"}}
	for changed := true; changed; {
		changed = false
		for _, p := range pairs {
			if strings.HasPrefix(s, p[0]) && strings.HasSuffix(s, p[1]) && len(s) >= len(p[0])+len(p[1]) {
				s = strings.TrimSpace(s[len(p[0]) : len(s)-len(p[1])])
				changed = true
			}
		}
	}
	return s
}
