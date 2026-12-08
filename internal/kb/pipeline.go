package kb

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// Citation maps an inline answer reference [N] back to its source chunk and section path.
type Citation struct {
	N           int    `json:"n"`
	ID          int64  `json:"id"`
	SectionPath string `json:"section_path"`
	Question    string `json:"question"`
	Answer      string `json:"answer"`
	ContentType string `json:"content_type"`
}

// LowConfRecorder persists refused low-confidence queries for the data flywheel.
type LowConfRecorder interface {
	InsertLowConfidence(ctx context.Context, row *store.LowConfidenceQuestion) (int64, error)
}

// FAQPipelineResult is the full outcome of the online ch04/ch09 RAG pipeline.
type FAQPipelineResult struct {
	Sufficient         bool              `json:"sufficient"`
	Evidence           string            `json:"evidence,omitempty"`
	Citations          []Citation        `json:"citations,omitempty"`
	Source             string            `json:"source,omitempty"` // retrieval_low_conf | self_check
	Reason             string            `json:"reason,omitempty"`
	EvidenceConfidence float64           `json:"evidence_confidence"`
	ConfidenceSignals  ConfidenceSignals `json:"confidence_signals"`
	RetrievedSnapshot  []ChunkSnapshot   `json:"retrieved_snapshot,omitempty"`
	Searched           bool              `json:"searched"`
}

// FAQPipeline orchestrates: Query understanding -> hybrid+rerank (with category fallback)
// -> 4-signal evidence_confidence gate -> semantic useful gate -> low_confidence recording -> head-tail numbered evidence.
type FAQPipeline struct {
	Understander        QueryUnderstander
	Retriever           Retriever
	SelfChecker         SelfChecker
	Recorder            LowConfRecorder
	MinScore            float32 // 兼容旧单测/配置;ConfidenceThreshold 未设时回落到此值
	ConfidenceThreshold float32 // ch09 四信号证据置信度阈值(由评估集 Youden J 校准)
	TopK                int
}

func (p FAQPipeline) Query(ctx context.Context, rawQuery, category string, conversationID *int64) (FAQPipelineResult, error) {
	raw := strings.TrimSpace(rawQuery)
	if raw == "" {
		return FAQPipelineResult{}, fmt.Errorf("question must not be empty")
	}
	threshold := float64(p.ConfidenceThreshold)
	if threshold <= 0 {
		threshold = float64(p.MinScore)
	}
	if threshold <= 0 {
		threshold = 0.25
	}
	topK := p.TopK
	if topK <= 0 {
		topK = 10
	}

	u := QueryUnderstanding{Standard: raw}
	if p.Understander != nil {
		u = p.Understander.Understand(ctx, raw)
	}
	bm25Text := BuildBM25Text(u.Standard, u.Expanded)

	cat := strings.TrimSpace(category)
	hits, err := p.Retriever.Search(ctx, SearchRequest{
		Query:    u.Standard,
		BM25Text: bm25Text,
		Strategy: StrategyHybridRerank,
		TopK:     topK,
		Category: cat,
	})
	if err != nil {
		return FAQPipelineResult{}, err
	}

	// Category filter robustness (D3): filter is an optimization, never a hard failure.
	if cat != "" && (len(hits) == 0 || ComputeEvidenceConfidence(hits).Score < threshold) {
		hits, err = p.Retriever.Search(ctx, SearchRequest{
			Query:    u.Standard,
			BM25Text: bm25Text,
			Strategy: StrategyHybridRerank,
			TopK:     topK,
		})
		if err != nil {
			return FAQPipelineResult{}, err
		}
	}

	// Gate 1 (ch09 upgraded): 4-signal evidence_confidence gate + Top3 retrieval snapshot.
	conf := ComputeEvidenceConfidence(hits)
	snapshot := SnapshotFromHits(hits, DefaultSnapshotTopN)
	if len(hits) == 0 || conf.Score < threshold {
		reason := FormatConfidenceReason(conf, threshold)
		p.recordLowConfidence(ctx, conversationID, raw, store.LowConfSourceRetrieval, reason, true, snapshot)
		return FAQPipelineResult{
			Sufficient:         false,
			Source:             store.LowConfSourceRetrieval,
			Reason:             reason,
			EvidenceConfidence: conf.Score,
			ConfidenceSignals:  conf.Signals,
			RetrievedSnapshot:  snapshot,
			Searched:           true,
		}, nil
	}

	// Sort by RerankScore descending so Gate 2 and ArrangeHeadTail always see the strongest evidence first.
	ranked := slices.Clone(hits)
	slices.SortStableFunc(ranked, func(a, b VectorHit) int {
		return cmp.Compare(b.RerankScore, a.RerankScore)
	})

	// Gate 2: pre-generation semantic self-check gate
	if p.SelfChecker != nil {
		evTexts := make([]string, len(ranked))
		for i, h := range ranked {
			evTexts[i] = strings.TrimSpace(h.Question + " " + h.Answer)
		}
		chk := p.SelfChecker.Check(ctx, u.Standard, evTexts)
		if ctx.Err() != nil {
			return FAQPipelineResult{}, ctx.Err()
		}
		if !chk.Useful {
			reason := chk.Reason
			if reason == "" {
				reason = "语义自评认为证据不足以回答问题"
			}
			p.recordLowConfidence(ctx, conversationID, raw, store.LowConfSourceSelfCheck, reason, true, snapshot)
			return FAQPipelineResult{
				Sufficient:         false,
				Source:             store.LowConfSourceSelfCheck,
				Reason:             reason,
				EvidenceConfidence: conf.Score,
				ConfidenceSignals:  conf.Signals,
				RetrievedSnapshot:  snapshot,
				Searched:           true,
			}, nil
		}
	}

	// Passed both gates: arrange head-tail and build numbered evidence + citations.
	arranged := ArrangeHeadTail(ranked)
	citations := make([]Citation, len(arranged))
	var b strings.Builder
	for i, h := range arranged {
		sp := h.SectionPath
		if sp == "" {
			sp = h.Category
		}
		citations[i] = Citation{
			N:           i + 1,
			ID:          h.ID,
			SectionPath: sp,
			Question:    h.Question,
			Answer:      h.Answer,
			ContentType: h.ContentType,
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[%d] %s: %s", i+1, h.Question, h.Answer)
	}
	return FAQPipelineResult{
		Sufficient:         true,
		Evidence:           b.String(),
		Citations:          citations,
		EvidenceConfidence: conf.Score,
		ConfidenceSignals:  conf.Signals,
		RetrievedSnapshot:  snapshot,
		Searched:           true,
	}, nil
}

func (p FAQPipeline) recordLowConfidence(ctx context.Context, convID *int64, rawQuestion, source, reason string, searched bool, snapshot []ChunkSnapshot) {
	if p.Recorder == nil {
		return
	}
	r := reason
	if _, err := p.Recorder.InsertLowConfidence(ctx, &store.LowConfidenceQuestion{
		ConversationID:  convID,
		RawQuestion:     rawQuestion,
		Source:          source,
		Reason:          &r,
		RetrievedChunks: MarshalChunkSnapshot(searched, snapshot),
	}); err != nil {
		slog.Warn("写入 low_confidence_questions 失败", "source", source, "err", err)
	}
}
