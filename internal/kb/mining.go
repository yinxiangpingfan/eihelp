package kb

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"golang.org/x/text/unicode/norm"
)

//go:embed mining_prompt.md
var miningPrompt string

const (
	maxMiningBatch     = 10
	maxTranscriptBytes = 6500
	maxBatchBytes      = 18000
	redaction          = "[REDACTED]"
)

// MiningRepository keeps source reads and the single complete-run write separate.
type MiningRepository interface {
	ReadApprovedHistory(context.Context, []int64, time.Time, time.Time) ([]store.ApprovedHistory, error)
	StageMinedQA(context.Context, string, []store.QAExtraction) (int, error)
}

// MiningModel is the Generate subset of Eino's extraction model.
type MiningModel interface {
	Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error)
}

type Miner struct {
	Repo      MiningRepository
	Model     MiningModel
	BatchSize int // zero uses the default of four conversations per model call
}

type MiningResult struct {
	Conversations int
	Batches       int
	Accepted      int
	Rejected      int
	Kept          int
}

type miningMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type miningConversation struct {
	SourceID string          `json:"source_id"`
	Messages []miningMessage `json:"messages"`
	id       int64           // Not sent to the model.
}

type miningPair struct {
	SourceID string `json:"source_id"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

type minedCandidate struct {
	Source   string `json:"source"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// Run stages no work unless each model batch finished successfully. It does not publish.
func (m Miner) Run(ctx context.Context, approvedIDs []int64, from, until time.Time) (MiningResult, error) {
	var result MiningResult
	if len(approvedIDs) == 0 {
		return result, nil
	}
	if m.Repo == nil || m.Model == nil {
		return result, errors.New("mining requires a repository and extraction model")
	}
	size := m.BatchSize
	if size == 0 {
		size = 4
	}
	if size < 1 || size > maxMiningBatch {
		return result, errors.New("mining batch size must be between 1 and 10")
	}
	histories, err := m.Repo.ReadApprovedHistory(ctx, approvedIDs, from, until)
	if err != nil {
		return result, err
	}
	var batch []miningConversation
	batchBytes := 0
	var candidates []minedCandidate
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		result.Batches++
		pairs, err := extractMiningBatch(ctx, m.Model, batch)
		if err != nil {
			return fmt.Errorf("mining batch %d: %w", result.Batches, err)
		}
		valid, rejected := validateMiningPairs(batch, pairs)
		result.Rejected += rejected
		sourceRefs := make(map[string]int64, len(batch))
		for _, c := range batch {
			sourceRefs[c.SourceID] = c.id
		}
		for _, pair := range valid {
			ref := "conversation:" + strconv.FormatInt(sourceRefs[pair.SourceID], 10)
			candidates = append(candidates, minedCandidate{Source: ref, Question: pair.Question, Answer: pair.Answer})
		}
		batch = batch[:0]
		batchBytes = 0
		return nil
	}
	for i, history := range histories {
		c, ok := prepareMiningConversation(history, "S"+strconv.Itoa(i+1))
		if !ok {
			continue
		}
		encoded, _ := json.Marshal(c)
		if len(batch) == size || batchBytes+len(encoded) > maxBatchBytes {
			if err := flush(); err != nil {
				return result, err
			}
		}
		batch = append(batch, c)
		batchBytes += len(encoded)
		result.Conversations++
	}
	if err := flush(); err != nil {
		return result, err
	}
	result.Accepted = len(candidates)
	if len(candidates) == 0 {
		return result, nil
	}
	// Canonical ordering also makes exact replay independent of model output order.
	slices.SortFunc(candidates, func(a, b minedCandidate) int {
		if len(a.Source) != len(b.Source) {
			return len(a.Source) - len(b.Source)
		}
		if a.Source != b.Source {
			return strings.Compare(a.Source, b.Source)
		}
		if a.Question != b.Question {
			return strings.Compare(a.Question, b.Question)
		}
		return strings.Compare(a.Answer, b.Answer)
	})
	payload, _ := json.Marshal(candidates)
	sum := sha256.Sum256(payload)
	rows := make([]store.QAExtraction, 0, len(candidates))
	for _, c := range candidates {
		rows = append(rows, store.QAExtraction{SourceRef: &c.Source, Question: c.Question, Answer: c.Answer})
	}
	result.Kept, err = m.Repo.StageMinedQA(ctx, hex.EncodeToString(sum[:]), rows)
	return result, err
}

func extractMiningBatch(ctx context.Context, model MiningModel, batch []miningConversation) ([]miningPair, error) {
	payload, err := json.Marshal(struct {
		Conversations []miningConversation `json:"conversations"`
	}{batch})
	if err != nil {
		return nil, errors.New("could not encode extraction request")
	}
	msg, err := model.Generate(ctx, []*schema.Message{schema.SystemMessage(miningPrompt), schema.UserMessage(string(payload))})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("extraction model request failed")
	}
	if msg == nil || len(msg.Content) > 48*1024 {
		return nil, errors.New("missing or oversized extraction response")
	}
	var output struct {
		Pairs []miningPair `json:"pairs"`
	}
	dec := json.NewDecoder(strings.NewReader(msg.Content))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&output); err != nil || output.Pairs == nil || len(output.Pairs) > len(batch)*3 || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid extraction response; expected a single JSON object with a pairs array")
	}
	return output.Pairs, nil
}

var privateText = []*regexp.Regexp{
	regexp.MustCompile(`(?i)https?://[^\s<>"，。！？]+|www\.[^\s<>"，。！？]+`),
	regexp.MustCompile(`(?i)[a-z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)+`),
	regexp.MustCompile(`(?i)\b(?:my name is|customer name|recipient name|contact name|cardholder name)[:= ]+[a-z][a-z' -]{0,62}`),
	regexp.MustCompile(`\b(?i:hi|hello|dear|this is)[, ]+[A-Z][a-z']+(?: [A-Z][a-z']+){0,2}\b`),
	regexp.MustCompile(`(?:姓名|收件人|联系人|我的名字是|我叫|您好[, ]+)[ :=是为]*[\p{Han}]{1,4}`),
	regexp.MustCompile(`(?:收货地址|家庭住址|详细地址|配送地址|住址|地址是)[ :=是为]*[^\n。;；!?]+`),
	regexp.MustCompile(`(?i)\b\d{1,6}\s+(?:[\w.'-]+\s+){1,5}(?:st(?:reet)?|ave(?:nue)?|rd|road|lane|ln|drive|dr|blvd|boulevard)\b[^\n,;!?]*`),
	regexp.MustCompile(`[\p{Han}]{1,24}(?:路|街|巷|大道)\s*\d{1,6}(?:号|弄)(?:[\p{Han}\d-]{0,16})`),
	regexp.MustCompile(`(?i)(?:订单(?:编号|号)?|快递单号|物流单号|运单号|工单号|账号|帐号|证件号|身份证号|税号|银行卡号|会员(?:号|ID)|用户(?:号|ID)|手机号|电话号码|电话|微信号|邮箱|验证码|密码|e-?mail|order\s*(?:number|id|#)|ticket\s*(?:id|number|#)|tracking\s*(?:number|id|#)|user\s*id|account\s*(?:id|number)|password|api\s*key|verification\s*code)\s*[:=#是为]?\s*[\w+@][\w.+@()/-]{2,}`),
	regexp.MustCompile(`(?i)\b[0-9]{17}[0-9x]\b|(?:\+?\d[ ().-]*){6,}\d`),
	regexp.MustCompile(`(?i)\b(?:[a-z]{1,8}\d{5,}[a-z0-9]*|(?:ord|tkt|trk|ticket|order|track)[-_][a-z0-9-]{4,})\b`),
}

var asciiWordBoundedID = regexp.MustCompile(`^[A-Za-z0-9_].*[A-Za-z0-9_]$|^[A-Za-z0-9_]$`)
var rawToolText = regexp.MustCompile(`(?i)<\/?(?:tool(?:_call|_result)?|function_call)\b|"(?:tool_calls|tool_call_id|tool_call|tool_result|function_call)"\s*:`)
var caseSpecific = regexp.MustCompile(`(?i)这[笔个张件](?:订单|工单|包裹|快递)|您(?:这[笔个张件]|的(?:订单|退款|工单|包裹)(?:已|正在|现在|目前))|已(?:经)?为[您你]|(?:今天|明天)(?:早上|上午|下午|送达|到达)|到达.{1,15}转运中心|\byour (?:order|package|ticket|refund|shipment) (?:is|has|was|will|arrived)\b|\b(?:i|we) (?:have |already )?(?:issued|processed|refunded|created|updated|cancelled) (?:your|the)\b`)
var nonAnswer = regexp.MustCompile(`(?i)^(?:请稍等|稍等|正在核实|我帮[您你]核实|(?:请)?联系(?:人工)?客服[。.! ]*$|好的[。.! ]*$|没问题[。.! ]*$|可以[。.! ]*$|当然可以[。.! ]*$|不可以[。.! ]*$|不确定[。.! ]*$|(?:yes|no)[.! ]*$|(?:please )?hold on|(?:please )?contact (?:customer )?support[.! ]*$|i(?:'ll| will) (?:check|look into)|i (?:cannot|can't) (?:check|confirm|help)|i don't know)`)

func cleanMiningText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, norm.NFKC.String(s))
	return strings.Join(strings.Fields(s), " ")
}

func redactMiningText(text, userID string) string {
	text = cleanMiningText(text)
	if id := cleanMiningText(userID); id != "" {
		if asciiWordBoundedID.MatchString(id) {
			text = regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(id)+`\b`).ReplaceAllString(text, redaction)
		} else {
			text = strings.ReplaceAll(text, id, redaction)
		}
	}
	for _, rule := range privateText {
		text = rule.ReplaceAllString(text, redaction)
	}
	return text
}

func prepareMiningConversation(history store.ApprovedHistory, alias string) (miningConversation, bool) {
	out := miningConversation{SourceID: alias, id: history.ConversationID}
	user, assistant := false, false
	total := 0
	for _, msg := range history.Messages {
		if msg.Role != store.RoleUser && msg.Role != store.RoleAssistant {
			continue
		}
		text := cleanMiningText(msg.Content)
		if text == "" {
			continue
		}
		if rawToolText.MatchString(text) || strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
			return out, false
		}
		text = redactMiningText(text, history.UserID)
		total += len(text) + 32
		if total > maxTranscriptBytes {
			return out, false
		}
		out.Messages = append(out.Messages, miningMessage{Role: msg.Role, Content: text})
		if msg.Role == store.RoleUser {
			user = true
		} else if user {
			assistant = true
		}
	}
	return out, user && assistant
}

func validateMiningPairs(batch []miningConversation, pairs []miningPair) ([]miningPair, int) {
	allowed := make(map[string][]miningMessage, len(batch))
	for _, c := range batch {
		allowed[c.SourceID] = c.Messages
	}
	var valid []miningPair
	counts := make(map[string]int)
	unique := make(map[miningPair]bool)
	for _, pair := range pairs {
		pair.Question = cleanMiningText(pair.Question)
		pair.Answer = cleanMiningText(pair.Answer)
		if counts[pair.SourceID] >= 3 || unique[pair] || !validMiningText(pair.Question, 512) || !validMiningText(pair.Answer, 1500) ||
			pair.Question == pair.Answer || nonAnswer.MatchString(pair.Answer) || !groundedMiningPair(allowed[pair.SourceID], pair) {
			continue
		}
		valid = append(valid, pair)
		counts[pair.SourceID]++
		unique[pair] = true
	}
	return valid, len(pairs) - len(valid)
}

func validMiningText(s string, limit int) bool {
	if len(s) > limit || strings.Contains(strings.ToUpper(s), redaction) || caseSpecific.MatchString(s) || redactMiningText(s, "") != s {
		return false
	}
	letters := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	return letters >= 4
}

func groundedMiningPair(messages []miningMessage, pair miningPair) bool {
	asked := false
	for _, msg := range messages {
		switch msg.Role {
		case store.RoleUser:
			asked = completeExcerpt(msg.Content, pair.Question)
		case store.RoleAssistant:
			// Keep the entire answer so a condition, negation or exception cannot be dropped.
			if asked && msg.Content == pair.Answer {
				return true
			}
		}
	}
	return false
}

func completeExcerpt(text, excerpt string) bool {
	const boundary = ".。?!！？"
	for offset := 0; offset < len(text); {
		index := strings.Index(text[offset:], excerpt)
		if index < 0 {
			return false
		}
		start := offset + index
		end := start + len(excerpt)
		prev, _ := utf8.DecodeLastRuneInString(strings.TrimRightFunc(text[:start], unicode.IsSpace))
		next, _ := utf8.DecodeRuneInString(strings.TrimLeftFunc(text[end:], unicode.IsSpace))
		last, _ := utf8.DecodeLastRuneInString(excerpt)
		if (start == 0 || strings.ContainsRune(boundary, prev)) && (end == len(text) || strings.ContainsRune(boundary, last) || strings.ContainsRune(boundary, next)) {
			return true
		}
		offset = start + len(excerpt)
	}
	return false
}
