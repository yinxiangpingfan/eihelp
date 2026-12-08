package kb

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

type routingJudgeModel struct{}

func (routingJudgeModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	if len(input) > 0 && strings.Contains(input[0].Content, "忠实度") {
		return &schema.Message{Role: schema.Assistant, Content: `{"faithful": false, "reason": "证据未承诺明天必到"}`}, nil
	}
	return &schema.Message{Role: schema.Assistant, Content: `{"covered_count": 1}`}, nil
}

func (routingJudgeModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, nil
}

func TestEvalDataset_All300ValidAndAlignedWithPublishedKB(t *testing.T) {
	samples, err := LoadEvalSamples("../../testdata/eval/eval_ch04.jsonl", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 300 {
		t.Fatalf("expected 300 eval samples, got %d", len(samples))
	}
	docs, err := LoadDocuments("../../data/kb")
	if err != nil {
		t.Fatal(err)
	}
	var publishedPaths []string
	for _, doc := range docs {
		for _, ch := range doc {
			if ch.SectionPath != nil {
				publishedPaths = append(publishedPaths, *ch.SectionPath)
			}
		}
	}
	buckets := map[string]int{}
	for _, s := range samples {
		buckets[s.Bucket]++
		if s.ShouldRefuse {
			continue
		}
		for _, pt := range s.ExpectPoints {
			if strings.Contains(pt, "10 元运费") || strings.Contains(pt, "10元运费") {
				t.Errorf("sample %s still references excluded 10-yuan shipping rule: %q", s.ID, pt)
			}
		}
		groups := SectionGroups(s)
		if len(groups) == 0 {
			t.Errorf("sample %s has no expected section", s.ID)
		}
		for _, g := range groups {
			matched := false
			for _, sp := range publishedPaths {
				for _, alias := range g {
					if strings.Contains(sp, alias) {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				t.Errorf("sample %s expects section %v which does not match any published EiHelp KB chunk", s.ID, g)
			}
		}
	}
	for _, b := range []string{"A_policy", "B_model", "C_colloquial", "E_multi", "D_absent"} {
		if buckets[b] != 60 {
			t.Errorf("bucket %s count = %d, want 60", b, buckets[b])
		}
	}
}

func TestScoreRetrieval_MultiGroupAndSingleGroup(t *testing.T) {
	hits := []VectorHit{
		{ID: 1, SectionPath: "开票与配送 / 运费与包邮", Question: "运费与包邮", Answer: "满 99 元包邮，未满 6 元基础运费"},
		{ID: 2, SectionPath: "其他"},
		{ID: 3, SectionPath: "会员权益 / 积分怎么用", Question: "积分怎么用", Answer: "600 积分抵扣 6 元运费"},
	}
	s := EvalSample{
		ID:                "E1",
		Bucket:            "E_multi",
		ExpectSectionsAll: [][]string{{"运费与包邮"}, {"积分怎么用"}},
		ExpectPoints:      []string{"满 99 元包邮", "600 积分"},
	}
	rec, mrr := ScoreRetrieval(hits, s, 5)
	if rec != 1.0 {
		t.Fatalf("recall = %v, want 1.0", rec)
	}
	// ranks 1 and 3 -> (1/1 + 1/3) / 2 = 2/3
	if mrr < 0.66 || mrr > 0.67 {
		t.Fatalf("mrr = %v, want ~0.6667", mrr)
	}
	if cov := ScoreEvidenceCoverage(hits, s.ExpectPoints); cov != 1.0 {
		t.Fatalf("evidence coverage = %v, want 1.0", cov)
	}
}

func TestEvalRunner_EndToEndAndUpsertsFaithCase(t *testing.T) {
	db := storetest.NewDB(t)
	repo := store.NewRepo(db)
	idx := &stubHybridIndex{
		denseHits:  []VectorHit{{ID: 1, SectionPath: "开票与配送 / 运费与包邮", Question: "运费", Answer: "满 99 元包邮，未满 6 元"}},
		bm25Hits:   []VectorHit{{ID: 1, SectionPath: "开票与配送 / 运费与包邮", Question: "运费", Answer: "满 99 元包邮，未满 6 元"}},
		hybridHits: []VectorHit{{ID: 1, SectionPath: "开票与配送 / 运费与包邮", Question: "运费", Answer: "满 99 元包邮，未满 6 元"}},
	}
	retr := Retriever{
		Embedder: publishTestEmbedder(publishTestVectors),
		Index:    idx,
		Reranker: stubReranker{fn: func(query string, docs []string, topN int) ([]RerankResult, error) {
			if strings.Contains(query, "机油") {
				return []RerankResult{{Index: 0, Score: 0.05}}, nil
			}
			return []RerankResult{{Index: 0, Score: 0.92}}, nil
		}},
		RecallTopK: 10,
		RerankTopK: 5,
	}
	ansModel := fakemodel.New()
	for range 4 {
		ansModel.AddGenerateContent("满 99 元包邮，明天必到[1]")
	}

	runner := EvalRunner{
		Retriever: retr,
		Pipeline: FAQPipeline{
			Retriever: retr,
			MinScore:  0.3,
		},
		AnswerModel:     ansModel,
		JudgeModel:      routingJudgeModel{},
		JudgeModelName:  "fake-judge",
		FaithCases:      repo,
		RetrConcurrency: 1,
		GenConcurrency:  1,
	}
	samples := []EvalSample{
		{ID: "A5", Bucket: "A_policy", Query: "运费多少", ExpectSection: []string{"运费与包邮"}, ExpectPoints: []string{"满 99 元包邮"}},
		{ID: "D1", Bucket: "D_absent", Query: "卖不卖汽车机油", ShouldRefuse: true},
	}
	report, err := runner.Run(context.Background(), samples, "test.jsonl", false)
	if err != nil {
		t.Fatal(err)
	}
	if report.Retrieval[StrategyHybridRerank]["overall"].Recall != 1.0 {
		t.Fatalf("unexpected retrieval report: %+v", report.Retrieval)
	}
	if report.Generation == nil || report.Generation.Faithfulness.Unfaithful != 1 || report.Generation.Refusal.Rate != 1.0 {
		t.Fatalf("unexpected generation report: %+v", report.Generation)
	}
	rows, total, _, err := repo.ListFaithCases(t.Context(), "", 1, 10)
	if err != nil || total != 1 || rows[0].EvalID != "A5" {
		t.Fatalf("faith_cases not persisted: total=%d rows=%+v err=%v", total, rows, err)
	}
	dir := t.TempDir()
	txtP, jsonP, err := WriteEvalReport(dir, report)
	if err != nil || filepath.Base(txtP) != "rag_eval.txt" || filepath.Base(jsonP) != "rag_eval.json" {
		t.Fatalf("WriteEvalReport = %q %q %v", txtP, jsonP, err)
	}
}
