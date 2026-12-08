package kb

import (
	"strings"
	"testing"
	"time"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func TestEvalRunner_RunFlywheelAndTrendFormatting(t *testing.T) {
	idx := &categoryAwareIndex{
		unfilteredHits: []VectorHit{
			{ID: 1, Question: "运费怎么算", Answer: "满99包邮", SectionPath: "开票与配送 / 运费与包邮"},
		},
	}
	retriever := Retriever{
		Embedder: publishTestEmbedder(publishTestVectors),
		Index:    idx,
		Reranker: stubReranker{fn: func(q string, _ []string, _ int) ([]RerankResult, error) {
			if strings.Contains(q, "修车") {
				return []RerankResult{{Index: 0, Score: 0.05}}, nil
			}
			return []RerankResult{{Index: 0, Score: 0.92}}, nil
		}},
		RecallTopK: 10,
		RerankTopK: 5,
	}
	ansModel := fakemodel.New()
	ansModel.AddGenerateContent("订单满 99 元包邮[1]。")
	judgeModel := fakemodel.New()
	judgeModel.AddGenerateContent(`{"faithful":true,"reason":"忠实于证据"}`)

	runner := EvalRunner{
		Retriever:   retriever,
		AnswerModel: ansModel,
		JudgeModel:  judgeModel,
		Pipeline: FAQPipeline{
			Retriever:           retriever,
			SelfChecker:         stubSelfCheck{res: SelfCheckResult{Useful: true}},
			ConfidenceThreshold: 0.26,
		},
		RecallK: 5,
		TopK:    5,
	}
	samples := []EvalSample{
		{ID: "A1", Bucket: "A_policy", Query: "运费怎么算", ExpectSection: []string{"运费与包邮"}},
		{ID: "D1", Bucket: "D_absent", Query: "能帮我修车吗", ShouldRefuse: true},
	}

	res, err := runner.RunFlywheel(t.Context(), samples)
	if err != nil {
		t.Fatalf("RunFlywheel: %v", err)
	}
	if res.DatasetSize != 2 || res.Metrics["recall_at_5"] != 1 || res.Metrics["mrr"] != 1 || res.Metrics["faithfulness"] != 1 || res.Metrics["refusal_rate"] != 1 {
		t.Fatalf("unexpected flywheel eval result: %+v", res)
	}

	txt := FormatEvalTrendText([]store.EvalRun{
		{ID: 2, TriggeredBy: store.EvalTriggerManual, DatasetSize: 300, Metrics: `{"recall_at_5":0.82,"mrr":0.78,"faithfulness":0.95,"refusal_rate":0.97}`, CreatedAt: time.Now()},
		{ID: 1, TriggeredBy: store.EvalTriggerScheduled, DatasetSize: 300, Metrics: `{"recall_at_5":0.88,"mrr":0.78,"faithfulness":0.94,"refusal_rate":0.97}`, CreatedAt: time.Now().Add(-time.Hour)},
	})
	if !strings.Contains(txt, "⚠↓") || !strings.Contains(txt, "recall_at_5(0.880->0.820)") {
		t.Fatalf("expected drop warning in trend text:\n%s", txt)
	}
}
