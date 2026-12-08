package kb

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

func TestLoadDocumentsPublishedCorpus(t *testing.T) {
	root := filepath.Join("..", "..", "data", "kb")
	docs, err := LoadDocuments(root)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadDocuments(root + string(filepath.Separator) + ".")
	if err != nil || !reflect.DeepEqual(docs, again) {
		t.Fatalf("loading the same corpus twice changed its chunks: %v", err)
	}
	if len(docs) != 6 || len(docs[0]) != 13 {
		t.Fatalf("expected six sources with thirteen published FAQ chunks, got %#v", docs)
	}
	keys := make(map[string]bool)
	var shipping, membership, keyClause bool
	for _, doc := range docs {
		if len(doc) == 0 {
			t.Fatal("published document has no chunks")
		}
		for _, c := range doc {
			if c.SourceKey == "" || keys[c.SourceKey] || c.SectionPath == nil || c.ContentType == nil || c.Category == "" {
				t.Fatalf("missing metadata or duplicate source key: %#v", c)
			}
			keys[c.SourceKey] = true
			if c.ID != 0 || c.PrevChunkID != nil || c.NextChunkID != nil || c.VectorID != nil || c.VectorizeStatus != store.VectorPending {
				t.Fatalf("unexpected persistence state: %#v", c)
			}
			if strings.Contains(c.Questions, "运费怎么算") || strings.Contains(c.Questions, "会员运费权益") || strings.Contains(c.Answer, "10 元运费") {
				t.Fatalf("published legacy shipping rule: %#v", c)
			}
			switch *c.SectionPath {
			case "开票与配送 / 运费与包邮":
				shipping = *c.ContentType == "policy" && c.IsKeyClause && strings.Contains(c.Answer, "满 99 元包邮") && strings.Contains(c.Answer, "6 元基础运费") && strings.Contains(c.Answer, "12 元附加运费") && strings.Contains(c.Answer, "不参与包邮")
			case "会员权益 / 会员等级":
				membership = strings.Contains(c.Answer, "每月享 3 次免运费,银卡会员每月 1 次")
			case "退货退款政策 / 无理由退货 / 适用范围":
				keyClause = c.IsKeyClause && c.Questions == "适用范围" && c.Category == "退货退款政策 / 无理由退货"
			}
		}
	}
	if !shipping || !membership || !keyClause {
		t.Fatalf("missing published rules or key clauses: shipping=%t membership=%t key=%t", shipping, membership, keyClause)
	}
	first, last := docs[0][0], docs[0][12]
	if first.Questions != "退货政策是什么" || *first.ContentType != "faq" || *first.SectionPath != "商品与购物 FAQ / 退货政策是什么" || last.Questions != "猫窝是否可以机洗" || !strings.Contains(last.Answer, "内部垫芯不可机洗") {
		t.Fatalf("FAQ headings or answers changed: first=%#v last=%#v", first, last)
	}
}

func TestDocumentFAQAtomicAndAliases(t *testing.T) {
	doc := documentSource{path: "faq.md", contentType: "faq", sections: map[string]documentSectionRule{
		"购物 / 如何退款？": {aliases: []string{"怎么退款？", "如何退款？", "怎么退款？"}},
		"购物 / 旧运费":   {exclude: true},
	}}
	long := strings.Repeat("保留完整答案。", 100)
	answer := long + "\n\n```md\n## 不是问题\n```\n\n### 注意事项\n\n- **保留列表**"
	source := "# 购物\n\nFAQ 简介\n\n## **如何退款？**\n\n" + answer + "\n\n## 旧运费\n\n排除。\n\n### 旧运费附录\n\n也排除。\n\n下一个问题？\n----------\n另一个答案。\n"
	chunks, err := chunkDocument(doc, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 2 || chunks[0].Questions != "如何退款？\n怎么退款？" || chunks[0].Answer != answer || chunks[1].Questions != "下一个问题？" || chunks[1].Answer != "另一个答案。" {
		t.Fatalf("unexpected FAQ chunks: %#v", chunks)
	}
}

func TestDocumentPolicyBoundariesAndOverlap(t *testing.T) {
	first := "选择 1.5 公斤的商品，须按 A; B 办理。" + strings.Repeat("甲", 190) + "。"
	lastInParagraph := "“完整的规则。”"
	second := strings.Repeat("乙", 190) + "。"
	third := strings.Repeat("丙", 190) + "！"
	fragment := "未完片段" + strings.Repeat("丁", 190)
	next := strings.Repeat("戊", 190) + "。"
	plain := first + lastInParagraph + second + third + fragment
	code := "```md\n## 不是章节\n| 不是表格 |\n```"
	clause := strings.Repeat("特别约定。", 120) + "\n\n以上条款整体适用。"
	doc := documentSource{path: "rules.md", contentType: "policy", sections: map[string]documentSectionRule{
		"政策 / 重要条款": {keyClause: true},
	}}
	source := "# 政策\n\n## 范围\n\n" + plain + "\n\n" + next + "\n\n" + code + "\n\n## 重要条款\n\n" + clause
	chunks, err := chunkDocument(doc, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{first + lastInParagraph, lastInParagraph + second, third, fragment, next + "\n\n" + code, clause}
	if len(chunks) != len(want) {
		t.Fatalf("got %d chunks, want %d", len(chunks), len(want))
	}
	for i, c := range chunks {
		if c.Answer != want[i] || c.IsKeyClause != (i == len(want)-1) {
			t.Errorf("chunk %d: unexpected answer %q, key clause=%t", i, c.Answer, c.IsKeyClause)
		}
	}
}

func TestDocumentConservativeSentenceBoundaries(t *testing.T) {
	first := strings.Repeat("甲", 350) + "（补充。仍适用。）和后缀不可分开。"
	second := "**" + strings.Repeat("乙", 190) + "。还在强调。** 不要分开。"
	third := strings.Repeat("丙", 190) + "。"
	source := "# 政策\n\n## 范围\n\n" + first + second + third
	chunks, err := chunkDocument(documentSource{path: "rules.md", contentType: "policy"}, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 3 || chunks[0].Answer != first || chunks[1].Answer != second || chunks[2].Answer != third {
		t.Fatalf("split a parenthetical clause or inline Markdown: %#v", chunks)
	}
}

func TestDocumentMissingExclusionFailsClosed(t *testing.T) {
	doc := documentSource{path: "faq.md", contentType: "faq", sections: map[string]documentSectionRule{
		"购物 / 旧运费": {exclude: true},
	}}
	chunks, err := chunkDocument(doc, []byte("# 购物\n\n## 旧运费已改名\n\n未满收取 10 元运费。"))
	if chunks != nil || err == nil || !strings.Contains(err.Error(), "购物 / 旧运费") {
		t.Fatalf("a missing exclusion must fail closed: got %d chunks, %v", len(chunks), err)
	}
}

func TestDocumentLargeGFMTable(t *testing.T) {
	const header = "| 型号 | 备注 |\r\n| :--- | ---: |"
	var rows []string
	for i := range 8 {
		rows = append(rows, fmt.Sprintf("| SKU-%d | `%s\\|。` |", i, strings.Repeat("表", 150)))
	}
	source := "# 手册\r\n\r\n## 参数\r\n\r\n上文。\r\n" + header + "\r\n" + strings.Join(rows, "\r\n") + "\r\n\r\n下文。\r\n"
	chunks, err := chunkDocument(documentSource{path: "manual.md", contentType: "manual"}, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 6 || chunks[0].Answer != "上文。" || chunks[5].Answer != "下文。" {
		t.Fatalf("expected four table chunks between prose, got %#v", chunks)
	}
	for i, c := range chunks[1:5] {
		want := header + "\r\n" + rows[2*i] + "\r\n" + rows[2*i+1]
		if c.Answer != want || *c.ContentType != "manual" || *c.SectionPath != "手册 / 参数" {
			t.Errorf("table chunk %d: %#v", i, c)
		}
	}
}

func TestDocumentHardLimitNoTruncation(t *testing.T) {
	long := strings.Repeat("长", 3000)
	for _, tc := range []struct {
		name, kind, answer string
		key                bool
	}{
		{name: "FAQ", kind: "faq", answer: strings.Repeat("完整问答。", 600)},
		{name: "sentence", kind: "policy", answer: long + "。"},
		{name: "key clause", kind: "policy", answer: strings.Repeat("条款。\n\n", 1000), key: true},
		{name: "table row", kind: "manual", answer: "| 规则 |\n| --- |\n| " + long + " |"},
		{name: "markup", kind: "manual", answer: "```text\n" + long + "\n```"},
		{name: "heading budget", kind: "faq", answer: strings.Repeat("x", 7995)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := documentSource{path: "oversize.md", contentType: tc.kind, sections: map[string]documentSectionRule{"标题 / 章节": {keyClause: tc.key}}}
			chunks, err := chunkDocument(doc, []byte("# 标题\n\n## 章节\n\n"+tc.answer))
			if chunks != nil || err == nil || !strings.Contains(err.Error(), "oversize.md") || !strings.Contains(err.Error(), "标题 / 章节") {
				t.Fatalf("expected contextual hard limit error, got %d chunks, %v", len(chunks), err)
			}
		})
	}
}

func TestDocumentSourceKeyAndManifest(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "unlisted.md"), []byte("# Unlisted\n\nUnpublished."), 0600); err != nil {
		t.Fatal(err)
	}
	if docs, err := LoadDocuments(root); docs != nil || err == nil || !strings.Contains(err.Error(), "product-faq.md") {
		t.Fatalf("missing manifest file: got %d docs, %v", len(docs), err)
	}
	parse := func(path, text string) []store.KnowledgeChunk {
		t.Helper()
		chunks, err := chunkDocument(documentSource{path: path, contentType: "policy"}, []byte(text))
		if err != nil || len(chunks) != 2 {
			t.Fatalf("got %d chunks, %v", len(chunks), err)
		}
		return chunks
	}
	a := parse("a/sub/../规则.md", "# A\n\nOne.\n\n## B\n\nTwo.")
	b := parse("./a/规则.md", "# X\n\nThree.\n\n## Y\n\nFour.")
	c := parse("b/规则.md", "# A\n\nOne.\n\n## B\n\nTwo.")
	if a[0].SourceKey != b[0].SourceKey || a[1].SourceKey != b[1].SourceKey || a[0].SourceKey == a[1].SourceKey || a[0].SourceKey == c[0].SourceKey {
		t.Fatal("source key not determined by normalized manifest path and ordinal")
	}
}
