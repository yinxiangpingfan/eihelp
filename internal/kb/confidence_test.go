package kb

import (
	"math"
	"strings"
	"testing"
)

func TestComputeEvidenceConfidence_FourSignalsAndSortOrder(t *testing.T) {
	// 空命中全 0
	empty := ComputeEvidenceConfidence(nil)
	if empty.Score != 0 || empty.Signals.ValidCount != 0 || empty.Signals.KeyClauseHit {
		t.Fatalf("empty hits should score 0, got %+v", empty)
	}

	// 单条强命中且含关键条款: margin=top1(0.8), valid=1/3, key=1
	single := ComputeEvidenceConfidence([]VectorHit{
		{ID: 1, Question: "7天无理由退货运费谁出", Answer: "非质量问题买家承担", RerankScore: 0.8},
	})
	wantSingle := 0.5*0.8 + 0.2*(1.0/3.0) + 0.2*0.8 + 0.1*1.0
	if math.Abs(single.Score-wantSingle) > 0.001 {
		t.Fatalf("single score = %.4f, want %.4f (%+v)", single.Score, wantSingle, single)
	}
	if !single.Signals.KeyClauseHit || single.Signals.ValidCount != 1 {
		t.Fatalf("unexpected single signals: %+v", single.Signals)
	}

	// 乱序输入(模拟 SubquerySplit 轮询合并): 必须先按 RerankScore 降序,且不改原切片
	unsorted := []VectorHit{
		{ID: 1, Question: "无关", Answer: "闲聊", RerankScore: 0.10},
		{ID: 2, Question: "型号规格", Answer: "支持 5kg", RerankScore: 0.90},
		{ID: 3, Question: "型号尺寸", Answer: "宽 40cm", RerankScore: 0.40},
		{ID: 4, Question: "材质", Answer: "ABS", RerankScore: 0.35},
	}
	got := ComputeEvidenceConfidence(unsorted)
	if unsorted[0].ID != 1 {
		t.Fatal("ComputeEvidenceConfidence must not mutate caller slice")
	}
	// top1=0.90, top2=0.40 -> margin=0.50, valid=3/3=1.0, key=false
	wantUnsorted := 0.5*0.90 + 0.2*1.0 + 0.2*0.50 + 0.1*0.0
	if math.Abs(got.Score-wantUnsorted) > 0.001 {
		t.Fatalf("unsorted score = %.4f, want %.4f (%+v)", got.Score, wantUnsorted, got)
	}
	if got.Signals.Top1Score != 0.9 || got.Signals.ValidCount != 3 || math.Abs(got.Signals.Margin-0.5) > 0.001 {
		t.Fatalf("unexpected signals: %+v", got.Signals)
	}
}

func TestSnapshotFromHits_ThreeStates(t *testing.T) {
	// 状态 1: 未走检索 -> nil
	if got := MarshalChunkSnapshot(false, nil); got != nil {
		t.Fatalf("unsearched snapshot must be nil, got %q", *got)
	}
	// 状态 2: 走了检索但 0 命中 -> "[]"
	emptySnaps := SnapshotFromHits(nil, 3)
	if emptySnaps == nil || len(emptySnaps) != 0 {
		t.Fatalf("empty searched snapshot must be non-nil empty slice, got %#v", emptySnaps)
	}
	if raw := MarshalChunkSnapshot(true, emptySnaps); raw == nil || *raw != "[]" {
		t.Fatalf("empty searched JSON = %v, want []", raw)
	}
	// 状态 3: 有命中 -> Top3 降序 JSON
	snaps := SnapshotFromHits([]VectorHit{
		{ID: 1, Question: "低分", Answer: "A", RerankScore: 0.2, SectionPath: "S1"},
		{ID: 2, Question: "高分", Answer: "B", RerankScore: 0.9, SectionPath: "S2"},
		{ID: 3, Question: "中分", Answer: "C", RerankScore: 0.6, SectionPath: "S3"},
		{ID: 4, Question: "次低", Answer: "D", RerankScore: 0.3, SectionPath: "S4"},
	}, 3)
	if len(snaps) != 3 || snaps[0].Question != "高分" || snaps[1].Question != "中分" || snaps[2].Question != "次低" {
		t.Fatalf("snapshot order/cap mismatch: %+v", snaps)
	}
	raw := MarshalChunkSnapshot(true, snaps)
	if raw == nil || !strings.Contains(*raw, `"高分"`) || strings.Contains(*raw, `"低分"`) {
		t.Fatalf("unexpected snapshot JSON: %v", raw)
	}
}

func TestScanYoudenJ_FindsSeparationPoint(t *testing.T) {
	answerable := []float64{0.62, 0.71, 0.80, 0.55, 0.45}
	absent := []float64{0.05, 0.12, 0.18, 0.22, 0.25}
	scan, best := ScanYoudenJ(answerable, absent)
	if len(scan) != 91 {
		t.Fatalf("expected 91 scan points, got %d", len(scan))
	}
	if best.YoudenJ != 1.0 || best.Threshold < 0.26 || best.Threshold > 0.45 {
		t.Fatalf("unexpected best separation: %+v", best)
	}
}
