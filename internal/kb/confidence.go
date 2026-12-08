package kb

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

// 四信号证据置信度常量(权重写死为模块常量,评估集只校准总分阈值,避免两层旋钮互相打架)。
const (
	ConfidenceValidScoreFloor = 0.3
	ConfidenceValidCountCap   = 3
	ConfidenceWeightTop1      = 0.5
	ConfidenceWeightValid     = 0.2
	ConfidenceWeightMargin    = 0.2
	ConfidenceWeightKeyClause = 0.1
	DefaultSnapshotTopN       = 3
)

// KeyClauseTerms 关键条款词表(用于证据置信度信号 4 与飞轮沉淀 chunk 的 is_key_clause 标记)。
var KeyClauseTerms = []string{
	"退货", "退款", "换货", "运费", "包邮", "保修", "质保",
	"时效", "天内", "工作日", "无理由", "赔偿", "发票", "赠品", "破损",
}

// ConfidenceSignals 记录四信号原始值,供落池 reason、trace 留痕和事后复盘使用。
type ConfidenceSignals struct {
	Top1Score    float64 `json:"top1_score"`
	ValidCount   int     `json:"valid_count"`
	Margin       float64 `json:"margin"`
	KeyClauseHit bool    `json:"key_clause_hit"`
}

// EvidenceConfidence 是四信号加权计算出的证据置信度(0~1)及各原始信号。
type EvidenceConfidence struct {
	Score   float64           `json:"score"`
	Signals ConfidenceSignals `json:"signals"`
}

// ChunkSnapshot 是落池/审核页展示的单条召回片段快照。
type ChunkSnapshot struct {
	Question    string  `json:"question"`
	Answer      string  `json:"answer"`
	RerankScore float64 `json:"rerank_score"`
	SectionPath string  `json:"section_path"`
}

// IsKeyClauseText 判断问答文本是否命中关键条款词表。
func IsKeyClauseText(question, answer string) bool {
	combined := question + " " + answer
	for _, term := range KeyClauseTerms {
		if strings.Contains(combined, term) {
			return true
		}
	}
	return false
}

// ComputeEvidenceConfidence 按精排分降序计算四信号加权证据置信度(零额外模型调用,不修改输入切片)。
func ComputeEvidenceConfidence(hits []VectorHit) EvidenceConfidence {
	if len(hits) == 0 {
		return EvidenceConfidence{
			Score: 0,
			Signals: ConfidenceSignals{
				Top1Score:    0,
				ValidCount:   0,
				Margin:       0,
				KeyClauseHit: false,
			},
		}
	}
	ranked := slices.Clone(hits)
	slices.SortStableFunc(ranked, func(a, b VectorHit) int {
		return cmp.Compare(b.RerankScore, a.RerankScore)
	})

	top1 := float64(ranked[0].RerankScore)
	margin := top1
	if len(ranked) > 1 {
		margin = top1 - float64(ranked[1].RerankScore)
	}
	validCount := 0
	for _, h := range ranked {
		if float64(h.RerankScore) >= ConfidenceValidScoreFloor {
			validCount++
		}
	}
	keyHit := false
	topN := min(3, len(ranked))
	for i := 0; i < topN; i++ {
		if IsKeyClauseText(ranked[i].Question, ranked[i].Answer) {
			keyHit = true
			break
		}
	}

	validNorm := float64(min(validCount, ConfidenceValidCountCap)) / float64(ConfidenceValidCountCap)
	keyNorm := 0.0
	if keyHit {
		keyNorm = 1.0
	}
	rawScore := ConfidenceWeightTop1*clip01(top1) +
		ConfidenceWeightValid*validNorm +
		ConfidenceWeightMargin*clip01(margin) +
		ConfidenceWeightKeyClause*keyNorm

	return EvidenceConfidence{
		Score: round4(clip01(rawScore)),
		Signals: ConfidenceSignals{
			Top1Score:    round4(top1),
			ValidCount:   validCount,
			Margin:       round4(margin),
			KeyClauseHit: keyHit,
		},
	}
}

// SnapshotFromHits 生成召回片段快照(TopN 按精排分降序)。
// 注意三态语义: 只要走过检索,即使 hits 为空也返回非 nil 空切片(序列化为 "[]"),
// 与未走检索的 nil(数据库 NULL) 明确区分。
func SnapshotFromHits(hits []VectorHit, topN int) []ChunkSnapshot {
	if topN <= 0 {
		topN = DefaultSnapshotTopN
	}
	if len(hits) == 0 {
		return []ChunkSnapshot{}
	}
	ranked := slices.Clone(hits)
	slices.SortStableFunc(ranked, func(a, b VectorHit) int {
		return cmp.Compare(b.RerankScore, a.RerankScore)
	})
	limit := min(topN, len(ranked))
	out := make([]ChunkSnapshot, limit)
	for i := 0; i < limit; i++ {
		sp := ranked[i].SectionPath
		if sp == "" {
			sp = ranked[i].Category
		}
		out[i] = ChunkSnapshot{
			Question:    ranked[i].Question,
			Answer:      ranked[i].Answer,
			RerankScore: round4(float64(ranked[i].RerankScore)),
			SectionPath: sp,
		}
	}
	return out
}

// MarshalChunkSnapshot 将三态快照编码为数据库 JSON 字符串指针:
// searched=false 返回 nil(SQL NULL); searched=true 且空切片返回 "[]"; 有命中返回 JSON 数组(不转义 HTML)。
func MarshalChunkSnapshot(searched bool, snaps []ChunkSnapshot) *string {
	if !searched {
		return nil
	}
	if snaps == nil {
		snaps = []ChunkSnapshot{}
	}
	raw, err := json.Marshal(snaps)
	if err != nil {
		empty := "[]"
		return &empty
	}
	s := string(raw)
	return &s
}

// FormatConfidenceReason 生成人类可读的置信度不足说明(带四信号明细)。
func FormatConfidenceReason(conf EvidenceConfidence, threshold float64) string {
	return fmt.Sprintf(
		"evidence_confidence=%.3f < %.2f (top1=%.3f, valid=%d, margin=%.3f, key_clause=%v)",
		conf.Score, threshold,
		conf.Signals.Top1Score, conf.Signals.ValidCount, conf.Signals.Margin, conf.Signals.KeyClauseHit,
	)
}

func clip01(x float64) float64 {
	if x < 0 {
		return 0
	}
	if x > 1 {
		return 1
	}
	return x
}

// DistributionStat 描述一组置信度分数的分位数分布。
type DistributionStat struct {
	N   int     `json:"n"`
	Min float64 `json:"min"`
	P25 float64 `json:"p25"`
	P50 float64 `json:"p50"`
	P75 float64 `json:"p75"`
	Max float64 `json:"max"`
}

// ThresholdScanPoint 是阈值扫描曲线上的单个采样点。
type ThresholdScanPoint struct {
	Threshold float64 `json:"t"`
	PassRate  float64 `json:"pass_rate"`
	LeakRate  float64 `json:"leak_rate"`
	YoudenJ   float64 `json:"youden_j"`
}

// CalibrationRecommendation 是 Youden J 最优推荐阈值。
type CalibrationRecommendation struct {
	Threshold float64 `json:"threshold"`
	YoudenJ   float64 `json:"youden_j"`
	PassRate  float64 `json:"pass_rate"`
	LeakRate  float64 `json:"leak_rate"`
}

// CalibrationReportMeta 是置信度校准报告元信息。
type CalibrationReportMeta struct {
	GeneratedAt string `json:"generated_at"`
	Strategy    string `json:"strategy"`
	Dataset     string `json:"dataset"`
	NAnswerable int    `json:"n_answerable"`
	NAbsent     int    `json:"n_absent"`
}

// CalibrationReport 是 data/ch09/reports/confidence_calibration.json 的权威结构。
type CalibrationReport struct {
	Meta         CalibrationReportMeta        `json:"meta"`
	Distribution map[string]*DistributionStat `json:"distribution"`
	Scan         []ThresholdScanPoint         `json:"scan"`
	Recommended  CalibrationRecommendation    `json:"recommended"`
}

// ComputeDistribution 计算分数的 min/p25/p50/p75/max 分布(不修改原切片)。
func ComputeDistribution(xs []float64) *DistributionStat {
	if len(xs) == 0 {
		return nil
	}
	sorted := slices.Clone(xs)
	slices.Sort(sorted)
	pct := func(q float64) float64 {
		idx := int(q * float64(len(sorted)))
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		return round3(sorted[idx])
	}
	return &DistributionStat{
		N:   len(sorted),
		Min: round3(sorted[0]),
		P25: pct(0.25),
		P50: pct(0.50),
		P75: pct(0.75),
		Max: round3(sorted[len(sorted)-1]),
	}
}

// ScanYoudenJ 在 [0.05, 0.95] 区间以 0.01 步长扫描阈值,返回完整扫描点与 Youden J 最优推荐点。
func ScanYoudenJ(answerable, absent []float64) ([]ThresholdScanPoint, CalibrationRecommendation) {
	scan := make([]ThresholdScanPoint, 0, 91)
	bestRawJ := -2.0
	best := CalibrationRecommendation{YoudenJ: -2}
	for i := 5; i <= 95; i++ {
		t := float64(i) / 100.0
		var tpr, fpr float64
		if len(answerable) > 0 {
			passed := 0
			for _, s := range answerable {
				if s >= t {
					passed++
				}
			}
			tpr = float64(passed) / float64(len(answerable))
		}
		if len(absent) > 0 {
			leaked := 0
			for _, s := range absent {
				if s >= t {
					leaked++
				}
			}
			fpr = float64(leaked) / float64(len(absent))
		}
		j := tpr - fpr
		pt := ThresholdScanPoint{
			Threshold: math.Round(t*100) / 100,
			PassRate:  round3(tpr),
			LeakRate:  round3(fpr),
			YoudenJ:   round3(j),
		}
		scan = append(scan, pt)
		if j > bestRawJ {
			bestRawJ = j
			best = CalibrationRecommendation{
				Threshold: pt.Threshold,
				YoudenJ:   pt.YoudenJ,
				PassRate:  pt.PassRate,
				LeakRate:  pt.LeakRate,
			}
		}
	}
	return scan, best
}

// FormatCalibrationReport 输出终端可读的校准分布与阈值扫描报告。
func FormatCalibrationReport(r *CalibrationReport) string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("=== evidence_confidence 分布 (hybrid_rerank) ===\n")
	writeDist := func(label string, d *DistributionStat) {
		if d == nil {
			return
		}
		fmt.Fprintf(&b, "%-14s n=%3d min=%.3f p25=%.3f p50=%.3f p75=%.3f max=%.3f\n",
			label, d.N, d.Min, d.P25, d.P50, d.P75, d.Max)
	}
	writeDist("可答(A/B/C/E)", r.Distribution["answerable"])
	writeDist("应拒(D_absent)", r.Distribution["absent"])
	b.WriteString("\n=== 阈值扫描 (每 0.05 + 最优点) ===\n")
	fmt.Fprintf(&b, "%6s %10s %10s %8s\n", "t", "可答通过率", "应拒放行率", "YoudenJ")
	for _, pt := range r.Scan {
		cents := int(math.Round(pt.Threshold * 100))
		if cents%5 == 0 || pt.Threshold == r.Recommended.Threshold {
			mark := ""
			if pt.Threshold == r.Recommended.Threshold {
				mark = "  <- 推荐"
			}
			fmt.Fprintf(&b, "%6.2f %10.3f %10.3f %8.3f%s\n", pt.Threshold, pt.PassRate, pt.LeakRate, pt.YoudenJ, mark)
		}
	}
	fmt.Fprintf(&b, "\n推荐阈值 EVIDENCE_CONFIDENCE_THRESHOLD = %.2f (Youden J=%.3f, 可答通过=%.1f%%, 应拒放行=%.1f%%)\n",
		r.Recommended.Threshold, r.Recommended.YoudenJ, r.Recommended.PassRate*100, r.Recommended.LeakRate*100)
	return b.String()
}

func round3(x float64) float64 {
	return math.Round(x*1000) / 1000
}
