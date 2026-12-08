package kb

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

type miningFunc func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error)

func (f miningFunc) Generate(ctx context.Context, msgs []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return f(ctx, msgs, opts...)
}

type miningMemory struct {
	history       []store.ApprovedHistory
	staged        []store.QAExtraction
	reads, writes int
}

func (m *miningMemory) ReadApprovedHistory(context.Context, []int64, time.Time, time.Time) ([]store.ApprovedHistory, error) {
	m.reads++
	return m.history, nil
}
func (m *miningMemory) StageMinedQA(_ context.Context, _ string, rows []store.QAExtraction) (int, error) {
	m.writes++
	m.staged = rows
	return len(rows), nil
}

func TestMiningRedactsAndStagesOnlyCompleteRun(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	history := &miningMemory{history: []store.ApprovedHistory{
		{ConversationID: 1234, UserID: "secret-user", Messages: []store.HistoryMessage{
			{Role: store.RoleUser, Content: "My name is Alice Turner. 用户ID: secret-user; alice@example.test; １３８００１３８０００。订单号：AB889921。收货地址：北京市朝阳区，望京花园3栋502室。How do I get a receipt?"},
			{Role: store.RoleTool, Content: `{"tool-private":"RAW"}`},
			{Role: store.RoleAssistant, Content: "You can download receipts from the order page."},
		}},
		{ConversationID: 5678, Messages: []store.HistoryMessage{
			{Role: store.RoleUser, Content: "How do I get a receipt?"},
			{Role: store.RoleAssistant, Content: "Download receipts from the order page."},
		}},
	}}
	valid := `{"pairs":[{"source_id":"S1","question":"How do I get a receipt?","answer":"You can download receipts from the order page."}]}`
	calls := 0
	model := miningFunc(func(_ context.Context, msgs []*schema.Message, _ ...model.Option) (*schema.Message, error) {
		calls++
		if len(msgs) != 2 || msgs[0].Role != schema.System || msgs[1].Role != schema.User {
			t.Fatalf("wrong model roles: %+v", msgs)
		}
		for _, secret := range []string{"Alice", "Turner", "secret-user", "alice@example", "13800138000", "１３８", "AB889921", "北京市朝阳区", "望京花园", "502室", "tool-private", "1234"} {
			if strings.Contains(msgs[1].Content, secret) {
				t.Errorf("leaked %q", secret)
			}
		}
		if calls == 2 {
			return nil, errors.New("private upstream diagnostic")
		}
		if calls == 4 {
			return schema.AssistantMessage(`{"pairs":[{"source_id":"S2","question":"How do I get a receipt?","answer":"Download receipts from the order page."}]}`, nil), nil
		}
		return schema.AssistantMessage(valid, nil), nil
	})
	miner := Miner{Repo: history, Model: model, BatchSize: 1}
	if result, err := miner.Run(t.Context(), nil, from, from.Add(time.Hour)); err != nil || history.reads != 0 || result.Batches != 0 {
		t.Fatalf("empty allowlist: %+v, %v", result, err)
	}
	if _, err := miner.Run(t.Context(), []int64{1234, 5678}, from, from.Add(time.Hour)); err == nil || strings.Contains(err.Error(), "private upstream") || history.writes != 0 {
		t.Fatalf("partial run staged: %v; %d writes", err, history.writes)
	}
	got, err := miner.Run(t.Context(), []int64{1234, 5678}, from, from.Add(time.Hour))
	if err != nil || got.Batches != 2 || got.Accepted != 2 || history.writes != 1 || len(history.staged) != 2 || *history.staged[0].SourceRef != "conversation:1234" || *history.staged[1].SourceRef != "conversation:5678" {
		t.Fatalf("complete run: %+v, %v, %+v", got, err, history.staged)
	}
}

type miningAnnotation struct {
	SourceID string          `json:"source_id"`
	Messages []miningMessage `json:"messages"`
	Expected []miningPair    `json:"expected"`
}

func annotatedMining(t *testing.T) ([]miningConversation, map[miningPair]bool, []miningPair) {
	t.Helper()
	raw, err := os.ReadFile("testdata/mining_annotated.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Conversations []miningAnnotation `json:"conversations"`
		Probes        []miningPair       `json:"validator_probes"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	var batch []miningConversation
	want := make(map[miningPair]bool)
	for i, a := range fixture.Conversations {
		h := store.ApprovedHistory{ConversationID: int64(i + 1)}
		for _, msg := range a.Messages {
			h.Messages = append(h.Messages, store.HistoryMessage{Role: msg.Role, Content: msg.Content})
		}
		safe, ok := prepareMiningConversation(h, a.SourceID)
		if !ok {
			t.Fatalf("fixture %s was not sent", a.SourceID)
		}
		batch = append(batch, safe)
		for _, pair := range a.Expected {
			want[miningPair{SourceID: a.SourceID, Question: cleanMiningText(pair.Question), Answer: cleanMiningText(pair.Answer)}] = true
		}
	}
	return batch, want, fixture.Probes
}

func assertMiningAnnotations(t *testing.T, got []miningPair, want map[miningPair]bool) {
	t.Helper()
	actual := make(map[miningPair]bool)
	for _, pair := range got {
		actual[pair] = true
	}
	if !reflect.DeepEqual(actual, want) || len(got) != len(want) {
		t.Fatalf("annotated extraction mismatch\n got: %+v\nwant: %+v", got, want)
	}
}

func TestMiningAnnotatedValidator(t *testing.T) {
	batch, want, probes := annotatedMining(t)
	got, rejected := validateMiningPairs(batch, probes)
	assertMiningAnnotations(t, got, want)
	if rejected != len(probes)-len(want) {
		t.Fatalf("rejected %d", rejected)
	}
}

func TestMiningPromptLiveAnnotated(t *testing.T) {
	if os.Getenv("KB_MINING_LIVE_EVAL") != "1" {
		t.Skip("set KB_MINING_LIVE_EVAL=1 to send the synthetic annotated set to your configured LLM")
	}
	cfg, err := config.Load("../../.env")
	if err != nil {
		t.Fatal(err)
	}
	m, err := llm.NewFactory(cfg).Extract(t.Context())
	if err != nil {
		t.Fatal("could not build extraction model")
	}
	batch, want, _ := annotatedMining(t)
	pairs, err := extractMiningBatch(t.Context(), m, batch)
	if err != nil {
		t.Fatal(err)
	}
	got, rejected := validateMiningPairs(batch, pairs)
	if rejected != 0 {
		t.Errorf("model emitted %d invalid, nongrounded, or case-specific pair(s)", rejected)
	}
	assertMiningAnnotations(t, got, want)
}
