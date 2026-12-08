package kbadmin

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const defaultReportPath = "data/ch04/reports/rag_eval.json"

// FaithCaseStore is the persistence contract for /api/rag-eval/faith-cases*.
type FaithCaseStore interface {
	ListFaithCases(ctx context.Context, status string, page, size int) ([]store.FaithCase, int64, map[string]int64, error)
	UpdateFaithCaseStatus(ctx context.Context, id int64, status, resolution string) (*store.FaithCase, error)
}

// Options configures optional ch04 RAG evaluation views on the local admin server.
type Options struct {
	ReportPath string
	FaithCases FaithCaseStore
}

//go:embed rageval.html
var ragEvalPage []byte

//go:embed rageval.css
var ragEvalCSS []byte

//go:embed rageval.js
var ragEvalJS []byte

type faithCaseDTO struct {
	ID          int64           `json:"id"`
	EvalID      string          `json:"eval_id"`
	Bucket      string          `json:"bucket"`
	Query       string          `json:"query"`
	Strategy    string          `json:"strategy"`
	Answer      string          `json:"answer"`
	Reason      string          `json:"reason"`
	Citations   json.RawMessage `json:"citations,omitempty"`
	JudgeModel  *string         `json:"judge_model,omitempty"`
	Status      string          `json:"status"`
	SeenCount   uint32          `json:"seen_count"`
	FirstSeenAt time.Time       `json:"first_seen_at"`
	LastSeenAt  time.Time       `json:"last_seen_at"`
	Resolution  *string         `json:"resolution,omitempty"`
	ResolvedAt  *time.Time      `json:"resolved_at,omitempty"`
	Relapsed    bool            `json:"relapsed"`
}

func toFaithCaseDTO(row store.FaithCase) faithCaseDTO {
	dto := faithCaseDTO{
		ID:          row.ID,
		EvalID:      row.EvalID,
		Bucket:      row.Bucket,
		Query:       row.Query,
		Strategy:    row.Strategy,
		Answer:      row.Answer,
		Reason:      row.Reason,
		JudgeModel:  row.JudgeModel,
		Status:      row.Status,
		SeenCount:   row.SeenCount,
		FirstSeenAt: row.FirstSeenAt,
		LastSeenAt:  row.LastSeenAt,
		Resolution:  row.Resolution,
		ResolvedAt:  row.ResolvedAt,
		Relapsed:    row.Status == store.FaithStatusUnresolved && row.ResolvedAt != nil,
	}
	if row.Citations != nil && json.Valid([]byte(*row.Citations)) {
		dto.Citations = json.RawMessage(*row.Citations)
	}
	return dto
}

func ragEvalOverviewHandler(reportPath string) gin.HandlerFunc {
	if strings.TrimSpace(reportPath) == "" {
		reportPath = defaultReportPath
	}
	return func(c *gin.Context) {
		raw, err := os.ReadFile(reportPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				c.JSON(http.StatusOK, gin.H{
					"present": false,
					"path":    reportPath,
					"hint":    "尚未生成 RAG 评估报告，请先在终端运行 make eval-rag（或 make eval-rag SKIP_GEN=1 只跑检索段）。",
				})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "无法读取 RAG 评估报告"})
			return
		}
		if !json.Valid(raw) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "RAG 评估报告 JSON 格式无效"})
			return
		}
		var mtime string
		if st, err := os.Stat(reportPath); err == nil {
			mtime = st.ModTime().Format(time.RFC3339)
		}
		c.JSON(http.StatusOK, gin.H{
			"present": true,
			"path":    reportPath,
			"mtime":   mtime,
			"report":  json.RawMessage(raw),
		})
	}
}

func faithCasesListHandler(fc FaithCaseStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		if fc == nil {
			c.JSON(http.StatusOK, gin.H{
				"items":  []faithCaseDTO{},
				"total":  0,
				"page":   1,
				"size":   20,
				"counts": map[string]int64{store.FaithStatusUnresolved: 0, store.FaithStatusResolved: 0, store.FaithStatusWontFix: 0},
			})
			return
		}
		status := strings.TrimSpace(c.Query("status"))
		if status != "" && status != store.FaithStatusUnresolved && status != store.FaithStatusResolved && status != store.FaithStatusWontFix {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
			return
		}
		page := 1
		if raw := c.Query("page"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page"})
				return
			}
			page = v
		}
		size := 20
		if raw := c.Query("size"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 || v > 100 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid size"})
				return
			}
			size = v
		}
		rows, total, counts, err := fc.ListFaithCases(c.Request.Context(), status, page, size)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "读取编造台账失败"})
			return
		}
		items := make([]faithCaseDTO, len(rows))
		for i, r := range rows {
			items[i] = toFaithCaseDTO(r)
		}
		c.JSON(http.StatusOK, gin.H{
			"items":  items,
			"total":  total,
			"page":   page,
			"size":   size,
			"counts": counts,
		})
	}
}

func faithCaseStatusHandler(fc FaithCaseStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		if fc == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "编造台账存储未配置"})
			return
		}
		ct, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
		if err != nil || ct != "application/json" {
			c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "expected application/json"})
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
			return
		}
		dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxBatchBytes))
		dec.DisallowUnknownFields()
		var body struct {
			Status     string `json:"status"`
			Resolution string `json:"resolution"`
		}
		if err := dec.Decode(&body); err != nil || dec.Decode(new(any)) != io.EOF {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		updated, err := fc.UpdateFaithCaseStatus(c.Request.Context(), id, body.Status, body.Resolution)
		if err != nil {
			switch {
			case errors.Is(err, store.ErrInvalidFaithStatus), errors.Is(err, store.ErrResolutionRequired), errors.Is(err, store.ErrResolutionTooLong):
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			case errors.Is(err, store.ErrNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "未找到该编造个案"})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": "更新状态失败"})
			}
			return
		}
		c.JSON(http.StatusOK, toFaithCaseDTO(*updated))
	}
}
