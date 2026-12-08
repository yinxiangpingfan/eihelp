package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const (
	defaultCh09ReportsDir = "data/ch09/reports"
	evalTrendLimit        = 10
	evalDropEpsilon       = 0.005
)

// EvalRunLister 抽象评估趋势查询所需的仓储方法(*store.Repo 天然满足)。
type EvalRunLister interface {
	ListEvalRuns(ctx context.Context, limit int) ([]store.EvalRun, error)
}

// ObservabilityHandler 提供 /api/observability/overview:
//   - 按意图 token 花销: 只读 data/ch09/reports/cost_by_intent.json(不另算一份)
//   - 置信度校准: 只读 data/ch09/reports/confidence_calibration.json + 附带当前生效阈值与是否同步
//   - 评估趋势: 直读 MySQL eval_runs 最近 10 轮并计算相邻涨跌与下滑告警
type ObservabilityHandler struct {
	evalRuns        EvalRunLister
	reportsDir      string
	activeThreshold float64
	langfuseEnabled bool
	langfuseURL     string
}

// ObservabilityOptions 配置观测总览接口参数。
type ObservabilityOptions struct {
	ReportsDir      string
	ActiveThreshold float64
	LangfuseEnabled bool
	LangfuseURL     string
}

// NewObservabilityHandler 构造观测总览处理器。
func NewObservabilityHandler(evalRuns EvalRunLister, opts ObservabilityOptions) *ObservabilityHandler {
	dir := strings.TrimSpace(opts.ReportsDir)
	if dir == "" {
		dir = defaultCh09ReportsDir
	}
	return &ObservabilityHandler{
		evalRuns:        evalRuns,
		reportsDir:      dir,
		activeThreshold: opts.ActiveThreshold,
		langfuseEnabled: opts.LangfuseEnabled,
		langfuseURL:     strings.TrimSpace(opts.LangfuseURL),
	}
}

type evalRunTrendDTO struct {
	ID          int64              `json:"id"`
	TriggeredBy string             `json:"triggered_by"`
	DatasetSize uint32             `json:"dataset_size"`
	Metrics     map[string]float64 `json:"metrics"`
	Deltas      map[string]float64 `json:"deltas,omitempty"`
	Drops       []string           `json:"drops,omitempty"`
	CreatedAt   time.Time          `json:"created_at"`
}

// Overview 处理 GET /api/observability/overview。
func (h *ObservabilityHandler) Overview(c *gin.Context) {
	costBlock := loadReportJSON(filepath.Join(h.reportsDir, "cost_by_intent.json"),
		"尚未生成按意图花销报告，请先运行 make cost-report。")
	calibBlock := loadReportJSON(filepath.Join(h.reportsDir, "confidence_calibration.json"),
		"尚未生成置信度校准报告，请先运行 make calibrate-confidence。")
	calibBlock["in_use"] = math.Round(h.activeThreshold*100) / 100
	if raw, ok := calibBlock["data"].(json.RawMessage); ok {
		var parsed struct {
			Recommended struct {
				Threshold float64 `json:"threshold"`
			} `json:"recommended"`
		}
		if json.Unmarshal(raw, &parsed) == nil && parsed.Recommended.Threshold > 0 {
			calibBlock["in_sync"] = math.Abs(parsed.Recommended.Threshold-h.activeThreshold) < 0.001
		}
	}

	trendBlock := gin.H{"present": false, "runs": []evalRunTrendDTO{}, "latest_drops": []string{}}
	if h.evalRuns != nil {
		rows, err := h.evalRuns.ListEvalRuns(c.Request.Context(), evalTrendLimit)
		if err == nil && len(rows) > 0 {
			dtos := buildEvalTrendDTOs(rows)
			trendBlock["present"] = true
			trendBlock["runs"] = dtos
			if len(dtos) > 0 && len(dtos[0].Drops) > 0 {
				trendBlock["latest_drops"] = dtos[0].Drops
			}
		} else if err != nil {
			trendBlock["error"] = "读取 eval_runs 失败"
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"langfuse": gin.H{
			"enabled": h.langfuseEnabled,
			"url":     h.langfuseURL,
		},
		"cost_by_intent": costBlock,
		"calibration":    calibBlock,
		"eval_trend":     trendBlock,
	})
}

func loadReportJSON(path, missingHint string) gin.H {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return gin.H{"present": false, "path": path, "hint": missingHint}
		}
		return gin.H{"present": false, "path": path, "error": "读取报告文件失败"}
	}
	if !json.Valid(raw) {
		return gin.H{"present": false, "path": path, "error": "报告 JSON 格式无效"}
	}
	return gin.H{"present": true, "path": path, "data": json.RawMessage(raw)}
}

func buildEvalTrendDTOs(rows []store.EvalRun) []evalRunTrendDTO {
	dtos := make([]evalRunTrendDTO, len(rows))
	for i, r := range rows {
		m := make(map[string]float64)
		_ = json.Unmarshal([]byte(r.Metrics), &m)
		dtos[i] = evalRunTrendDTO{
			ID:          r.ID,
			TriggeredBy: r.TriggeredBy,
			DatasetSize: r.DatasetSize,
			Metrics:     m,
			CreatedAt:   r.CreatedAt,
		}
	}
	metricKeys := []string{"recall_at_5", "mrr", "faithfulness", "refusal_rate"}
	for i := 0; i < len(dtos)-1; i++ {
		cur := dtos[i].Metrics
		prev := dtos[i+1].Metrics
		deltas := make(map[string]float64)
		var drops []string
		for _, k := range metricKeys {
			cv, cok := cur[k]
			pv, pok := prev[k]
			if !cok || !pok {
				continue
			}
			d := math.Round((cv-pv)*1000) / 1000
			deltas[k] = d
			if d < -evalDropEpsilon {
				drops = append(drops, k)
			}
		}
		if len(deltas) > 0 {
			dtos[i].Deltas = deltas
		}
		if len(drops) > 0 {
			dtos[i].Drops = drops
		}
	}
	return dtos
}
