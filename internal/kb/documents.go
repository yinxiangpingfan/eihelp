package kb

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	tableast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

const (
	documentTargetBytes  = 1150
	documentOverlapBytes = 120
	// BGE-M3 accepts 8192 tokens. Counting UTF-8 bytes and leaving headroom is
	// intentionally conservative, including for CJK, markup and unusual text.
	documentHardBytes = 8000
	documentFraming   = 32 // separators, field labels and special tokens
	sectionSeparator  = " / "
)

type documentSource struct {
	path        string // slash-separated, relative to the corpus directory
	contentType string
	sections    map[string]documentSectionRule // exact, full title paths
}

type documentSectionRule struct {
	exclude   bool // excludes this heading and its descendants
	keyClause bool // keep the section's own body together, even above target size
	aliases   []string
}

var publishedDocuments = []documentSource{
	{path: "product-faq.md", contentType: "faq", sections: map[string]documentSectionRule{
		"商品与购物 FAQ / 运费怎么算":  {exclude: true},
		"商品与购物 FAQ / 会员运费权益": {exclude: true},
	}},
	{path: "returns-policy.md", contentType: "policy", sections: map[string]documentSectionRule{
		"退货退款政策 / 无理由退货 / 适用范围": {keyClause: true},
		"退货退款政策 / 无理由退货 / 退款时效": {keyClause: true},
	}},
	{path: "after-sales-manual.md", contentType: "manual"},
	{path: "product-specs.md", contentType: "spec"},
	{path: "member-benefits.md", contentType: "policy"},
	{path: "billing-shipping.md", contentType: "policy", sections: map[string]documentSectionRule{
		"开票与配送 / 运费与包邮": {keyClause: true},
	}},
}

// LoadDocuments loads the publication manifest from root (normally data/kb).
// Each slice is one source in reading order, ready for one DB transaction.
// The caller assigns IDs and neighbor links after persistence; on any error no
// documents are returned.
func LoadDocuments(root string) ([][]store.KnowledgeChunk, error) {
	docs := make([][]store.KnowledgeChunk, 0, len(publishedDocuments))
	for _, doc := range publishedDocuments {
		source, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(doc.path)))
		if err != nil {
			return nil, fmt.Errorf("read knowledge document %s: %w", doc.path, err)
		}
		chunks, err := chunkDocument(doc, source)
		if err != nil {
			return nil, err
		}
		docs = append(docs, chunks)
	}
	return docs, nil
}

type documentBlock struct {
	node       ast.Node
	start, end int
}

type documentHeading struct {
	level int
	title string
	documentSectionRule
}

func chunkDocument(doc documentSource, source []byte) ([]store.KnowledgeChunk, error) {
	if !utf8.Valid(source) {
		return nil, fmt.Errorf("%s: invalid UTF-8", doc.path)
	}
	md := goldmark.New(goldmark.WithExtensions(extension.GFM))
	root := md.Parser().Parse(text.NewReader(source))
	// Use AST positions to slice the original Markdown (list markers, code
	// fences, escapes, table delimiter lines, etc. are not plain AST text).
	var blocks []documentBlock
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		pos := node.Pos()
		if table, ok := node.(*tableast.Table); ok {
			// Table.Pos can be the start of a preceding paragraph.
			pos = table.FirstChild().Pos()
		}
		if pos < 0 {
			continue
		}
		start := sourceLineStart(source, pos)
		if len(blocks) > 0 {
			blocks[len(blocks)-1].end = start
		}
		blocks = append(blocks, documentBlock{node: node, start: start, end: len(source)})
	}

	category := path.Base(doc.path)
	for _, block := range blocks {
		if h, ok := block.node.(*ast.Heading); ok && h.Level == 1 {
			category = headingTitle(h, source)
			break
		}
	}
	if category == "" || utf8.RuneCountInString(category) > 255 {
		return nil, fmt.Errorf("%s: empty or oversized document title", doc.path)
	}

	sourceID := fmt.Sprintf("doc:%x", sha256.Sum256([]byte(path.Clean(doc.path))))
	var chunks []store.KnowledgeChunk
	var headings []documentHeading
	matched := make(map[string]bool)
	sectionPath := category
	faq := doc.contentType == "faq"
	var section []documentBlock
	flush := func() error {
		if len(headings) > 0 && headings[len(headings)-1].exclude {
			return nil
		}
		questions, chunkCategory := category, category
		var rule documentSectionRule
		if len(headings) > 0 {
			current := headings[len(headings)-1]
			questions, rule = current.title, current.documentSectionRule
			if len(headings) > 1 && !faq {
				parents := make([]string, 0, len(headings)-1)
				for _, parent := range headings[:len(headings)-1] {
					parents = append(parents, parent.title)
				}
				chunkCategory = strings.Join(parents, sectionSeparator)
			}
		}
		if faq {
			// The H1 and any preamble describe the FAQ, not a question.
			if len(headings) == 0 || headings[len(headings)-1].level == 1 {
				return nil
			}
			questions = faqQuestions(headings[len(headings)-1].title, rule.aliases)
		}
		if len(section) == 0 {
			if faq {
				return fmt.Errorf("%s [%s]: FAQ question has no answer", doc.path, sectionPath)
			}
			return nil
		}
		if utf8.RuneCountInString(sectionPath) > 512 {
			return fmt.Errorf("%s [%s]: section path exceeds 512 characters", doc.path, sectionPath)
		}
		if utf8.RuneCountInString(chunkCategory) > 255 {
			return fmt.Errorf("%s [%s]: category exceeds 255 characters", doc.path, sectionPath)
		}
		overhead := len(chunkCategory) + len(questions) + documentFraming
		var answers []string
		if faq || rule.keyClause {
			answers = []string{sourceMarkdown(source, section[0].start, section[len(section)-1].end)}
		} else {
			answers = splitSection(source, section, documentTargetBytes-overhead)
		}
		contentType, titlePath := doc.contentType, sectionPath
		for _, answer := range answers {
			if len(answer)+overhead > documentHardBytes {
				return fmt.Errorf("%s [%s]: indivisible chunk exceeds embedding input limit (%d > %d bytes)", doc.path, sectionPath, len(answer)+overhead, documentHardBytes)
			}
			chunks = append(chunks, store.KnowledgeChunk{
				SourceKey:       fmt.Sprintf("%s:%d", sourceID, len(chunks)),
				Category:        chunkCategory,
				Questions:       questions,
				Answer:          answer,
				SectionPath:     &titlePath,
				ContentType:     &contentType,
				IsKeyClause:     rule.keyClause,
				VectorizeStatus: store.VectorPending,
			})
		}
		return nil
	}

	for _, block := range blocks {
		h, ok := block.node.(*ast.Heading)
		// The FAQ uses H2 for questions; deeper headings are part of the answer.
		if !ok || (faq && h.Level > 2) {
			section = append(section, block)
			continue
		}
		if err := flush(); err != nil {
			return nil, err
		}
		section = section[:0]
		for len(headings) != 0 && headings[len(headings)-1].level >= h.Level {
			headings = headings[:len(headings)-1]
		}
		title := headingTitle(h, source)
		if title == "" {
			return nil, fmt.Errorf("%s: empty heading at byte %d", doc.path, block.start)
		}
		titles := make([]string, 0, len(headings)+1)
		for _, parent := range headings {
			titles = append(titles, parent.title)
		}
		sectionPath = strings.Join(append(titles, title), sectionSeparator)
		rule, listed := doc.sections[sectionPath]
		if listed {
			matched[sectionPath] = true
		}
		if len(headings) != 0 && headings[len(headings)-1].exclude {
			rule.exclude = true
		}
		headings = append(headings, documentHeading{h.Level, title, rule})
	}
	if err := flush(); err != nil {
		return nil, err
	}
	for title := range doc.sections {
		if !matched[title] {
			return nil, fmt.Errorf("%s: manifest section not found: %s", doc.path, title)
		}
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%s: no published knowledge chunks", doc.path)
	}
	return chunks, nil
}

func headingTitle(h *ast.Heading, source []byte) string {
	return strings.Join(strings.Fields(string(h.Text(source))), " ")
}

func faqQuestions(title string, aliases []string) string {
	lines := []string{title}
	seen := map[string]bool{title: true}
	for _, alias := range aliases {
		line := strings.Join(strings.Fields(alias), " ")
		if line != "" && !seen[line] {
			lines = append(lines, line)
			seen[line] = true
		}
	}
	return strings.Join(lines, "\n")
}

// Drop boundary blank lines without stripping Markdown indentation or hard breaks.
func sourceMarkdown(source []byte, start, stop int) string {
	s := string(source[start:stop])
	for {
		s = strings.TrimRight(s, "\r\n")
		last := strings.LastIndexByte(s, '\n') + 1
		if last == 0 || strings.TrimSpace(s[last:]) != "" {
			return s
		}
		s = s[:last]
	}
}

func splitSection(source []byte, blocks []documentBlock, target int) []string {
	var result []string
	start, end := -1, 0
	flush := func() {
		if start >= 0 {
			result = append(result, string(source[start:end]))
			start = -1
		}
	}
	for _, block := range blocks {
		raw := sourceMarkdown(source, block.start, block.end)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if len(raw) > target {
			flush()
			switch n := block.node.(type) {
			case *tableast.Table:
				result = append(result, splitTable(source, n, target)...)
			case *ast.Paragraph:
				result = append(result, splitParagraph(raw, block.start, n, target)...)
			default:
				// Lists, block quotes, code and other markup stay intact.
				result = append(result, raw)
			}
			continue
		}
		blockEnd := block.start + len(raw)
		if start >= 0 && blockEnd-start > target {
			flush()
		}
		if start < 0 {
			start = block.start
		}
		end = blockEnd
	}
	flush()
	return result
}

func splitTable(source []byte, table *tableast.Table, target int) []string {
	header := table.FirstChild()
	start := sourceLineStart(source, header.Pos())
	delimiter := sourceLineEnd(source, start)
	prefix := string(source[start:sourceLineEnd(source, delimiter)])
	group := prefix
	var chunks []string
	for row := header.NextSibling(); row != nil; row = row.NextSibling() {
		start := sourceLineStart(source, row.Pos())
		raw := string(source[start:sourceLineEnd(source, start)])
		if len(group) > len(prefix) && len(group)+len(strings.TrimRight(raw, "\r\n")) > target {
			chunks = append(chunks, strings.TrimRight(group, "\r\n"))
			group = prefix
		}
		group += raw
	}
	return append(chunks, strings.TrimRight(group, "\r\n"))
}

func sourceLineStart(source []byte, pos int) int {
	return bytes.LastIndexByte(source[:pos], '\n') + 1
}

func sourceLineEnd(source []byte, pos int) int {
	if n := bytes.IndexByte(source[pos:], '\n'); n >= 0 {
		return pos + n + 1
	}
	return len(source)
}

type sentenceSpan struct {
	start, end int
	complete   bool
}

func splitParagraph(raw string, offset int, p *ast.Paragraph, target int) []string {
	spans := paragraphSentences(raw, offset, p)
	if len(spans) <= 1 {
		return []string{raw}
	}
	var chunks []string
	for start, next := 0, 0; next < len(spans); start = next {
		if start > 0 {
			prev := spans[start-1]
			if prev.complete && prev.end-prev.start <= documentOverlapBytes && spans[next].end-prev.start <= target {
				start--
			}
		}
		next++ // Always advance, even when a single sentence exceeds the target.
		for next < len(spans) && spans[next].end-spans[start].start <= target {
			next++
		}
		chunks = append(chunks, raw[spans[start].start:spans[next-1].end])
	}
	return chunks
}

func paragraphSentences(raw string, offset int, p *ast.Paragraph) []sentenceSpan {
	// Sentence breaks may occur only in plain inline text, not inside links,
	// code spans, emphasis, or other inline markup. Keep paired delimiters.
	plain := make([]bool, len(raw))
	for child := p.FirstChild(); child != nil; child = child.NextSibling() {
		if t, ok := child.(*ast.Text); ok && !t.IsRaw() {
			for i := max(0, t.Segment.Start-offset); i < min(len(raw), t.Segment.Stop-offset); i++ {
				plain[i] = true
			}
		}
	}
	var spans []sentenceSpan
	var closers []rune
	start := 0
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		at := i
		i += size
		if !plain[at] {
			continue
		}
		if len(closers) > 0 && r == closers[len(closers)-1] {
			closers = closers[:len(closers)-1]
			continue
		}
		if closer := pairedCloser(r); closer != 0 {
			closers = append(closers, closer)
			continue
		}
		if !strings.ContainsRune("。！？.!?", r) || (at > 0 && raw[at-1] == '\\') {
			continue
		}
		end, depth := i, len(closers)
		for end < len(raw) && plain[end] {
			tail, width := utf8.DecodeRuneInString(raw[end:])
			if depth > 0 && tail == closers[depth-1] {
				depth--
			} else if !strings.ContainsRune("！？!?", tail) {
				break
			}
			end += width
		}
		if depth != 0 || !sentenceEnd(raw, at, end, r) {
			continue
		}
		if len(closers) != 0 && end < len(raw) {
			// A parenthetical or embedded quote need not finish the surrounding sentence.
			opening, _ := utf8.DecodeRuneInString(strings.TrimLeftFunc(raw[start:at], unicode.IsSpace))
			if len(closers) != 1 || !strings.ContainsRune("“‘\"「『", opening) || pairedCloser(opening) != closers[0] {
				continue
			}
		}
		spans = append(spans, sentenceSpan{start, end, true})
		i = end
		closers = closers[:0]
		for i < len(raw) {
			r, size := utf8.DecodeRuneInString(raw[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
		start = i
	}
	if start < len(raw) {
		spans = append(spans, sentenceSpan{start, len(raw), false})
	}
	return spans
}

func pairedCloser(r rune) rune {
	switch r {
	case '(':
		return ')'
	case '（':
		return '）'
	case '[':
		return ']'
	case '【':
		return '】'
	case '《':
		return '》'
	case '「':
		return '」'
	case '『':
		return '』'
	case '“':
		return '”'
	case '‘':
		return '’'
	case '"':
		return '"'
	}
	return 0
}

func sentenceEnd(raw string, at, end int, mark rune) bool {
	if mark == '.' && at > 0 && raw[at-1] == '.' {
		return false // An ellipsis is not a dependable sentence boundary.
	}
	if end == len(raw) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(raw[end:])
	if mark < utf8.RuneSelf && !unicode.IsSpace(next) {
		return false // decimals, versions, domains, etc.
	}
	rest := strings.TrimLeftFunc(raw[end:], unicode.IsSpace)
	next, _ = utf8.DecodeRuneInString(rest)
	if strings.ContainsRune(",，、;；:：。.!?！？)]）】”’」』》", next) {
		return false
	}
	if mark == '.' {
		first := at
		for first > 0 && ((raw[first-1] >= 'A' && raw[first-1] <= 'Z') || (raw[first-1] >= 'a' && raw[first-1] <= 'z') || raw[first-1] == '.') {
			first--
		}
		word := strings.ToLower(raw[first:at])
		switch word {
		case "mr", "mrs", "ms", "dr", "prof", "vs", "e.g", "i.e", "etc", "no", "fig", "st":
			return false
		}
		return len(word) != 1 && !strings.Contains(word, ".") && !unicode.IsLower(next)
	}
	return true
}
