// Package kbadmin serves the local knowledge base review console.
package kbadmin

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const (
	defaultPageSize = 20
	maxPageSize     = store.MaxQAReviewBatch - 1 // Leave room for the lookahead row.
	maxBatchBytes   = 8192
)

// Service lists rows in ascending ID order, strictly after the given cursor.
// The kept filter excludes rows linked to a knowledge chunk; pending includes
// only kept rows with such a link. The router requests one extra row to detect
// a next page. Approve must support retries and Reject must not reject pending
// rows, even when a previously displayed review page is stale.
type Service interface {
	List(ctx context.Context, status string, after int64, limit int) ([]store.QAExtraction, error)
	Approve(ctx context.Context, ids []int64) (int, error)
	Reject(ctx context.Context, ids []int64) (int, error)
}

//go:embed review.html
var reviewPage []byte

//go:embed review.css
var reviewCSS []byte

//go:embed review.js
var reviewJS []byte

// New serves the admin on the exact HTTP authority host (including the port).
// The caller must serve this handler on a dedicated loopback listener.
func New(service Service, host string) http.Handler {
	return NewWithOptions(service, host, Options{})
}

// NewWithOptions serves both the QA review console and the ch04 /rag-eval console.
func NewWithOptions(service Service, host string, opts Options) http.Handler {
	r := gin.New()
	r.RedirectTrailingSlash = false
	r.Use(gin.Recovery())
	r.GET("/", asset("text/html; charset=utf-8", reviewPage))
	r.GET("/review.css", asset("text/css; charset=utf-8", reviewCSS))
	r.GET("/review.js", asset("text/javascript; charset=utf-8", reviewJS))
	r.GET("/api/qa", listHandler(service))
	r.POST("/api/qa/approve", batchHandler(service.Approve))
	r.POST("/api/qa/reject", batchHandler(service.Reject))

	r.GET("/rag-eval", asset("text/html; charset=utf-8", ragEvalPage))
	r.GET("/rageval.css", asset("text/css; charset=utf-8", ragEvalCSS))
	r.GET("/rageval.js", asset("text/javascript; charset=utf-8", ragEvalJS))
	r.GET("/api/rag-eval/overview", ragEvalOverviewHandler(opts.ReportPath))
	r.GET("/api/rag-eval/faith-cases", faithCasesListHandler(opts.FaithCases))
	r.POST("/api/rag-eval/faith-cases/:id/status", faithCaseStatusHandler(opts.FaithCases))

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'self'; base-uri 'none'; form-action 'none'")
		if host == "" || req.Host != host {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		switch req.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			origins := req.Header.Values("Origin")
			if len(origins) != 1 || origins[0] != "http://"+host {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
		}
		r.ServeHTTP(w, req)
	})
}

func asset(contentType string, data []byte) gin.HandlerFunc {
	return func(c *gin.Context) { c.Data(http.StatusOK, contentType, data) }
}

type reviewItem struct {
	// Strings preserve full int64 precision in browser selections and cursors.
	ID        int64   `json:"id,string"`
	Question  string  `json:"question"`
	Answer    string  `json:"answer"`
	SourceRef *string `json:"source_ref"`
	BatchNo   string  `json:"batch_no"`
	Status    string  `json:"status"`
}

func reviewStatus(row store.QAExtraction) string {
	if row.Status == store.QAKept && row.KnowledgeChunkID != nil {
		return store.QAPending
	}
	return row.Status
}

func listHandler(service Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		query, err := url.ParseQuery(c.Request.URL.RawQuery)
		if err != nil || len(query["status"]) > 1 || len(query["after"]) > 1 || len(query["limit"]) > 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid list parameters"})
			return
		}
		status := store.QAKept
		if query.Has("status") {
			status = query.Get("status")
		}
		switch status {
		case store.QAKept, store.QAPending, store.QAApproved, store.QARejected, store.QADiscarded:
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
			return
		}
		var after int64
		if query.Has("after") {
			after, err = strconv.ParseInt(query.Get("after"), 10, 64)
			if err != nil || after < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cursor"})
				return
			}
		}
		limit := defaultPageSize
		if query.Has("limit") {
			limit, err = strconv.Atoi(query.Get("limit"))
			if err != nil || limit < 1 || limit > maxPageSize {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page size"})
				return
			}
		}
		rows, err := service.List(c.Request.Context(), status, after, limit+1)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load review items"})
			return
		}
		var page struct {
			Items     []reviewItem `json:"items"`
			NextAfter int64        `json:"next_after,string,omitempty"`
		}
		if len(rows) > limit {
			rows = rows[:limit]
			page.NextAfter = rows[limit-1].ID
		}
		page.Items = make([]reviewItem, 0, len(rows))
		for _, row := range rows {
			page.Items = append(page.Items, reviewItem{
				ID: row.ID, Question: row.Question, Answer: row.Answer,
				SourceRef: row.SourceRef, BatchNo: row.BatchNo, Status: reviewStatus(row),
			})
		}
		c.JSON(http.StatusOK, page)
	}
}

func batchHandler(action func(context.Context, []int64) (int, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		contentType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
		if err != nil || contentType != "application/json" {
			c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "expected application/json"})
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxBatchBytes))
		decoder.DisallowUnknownFields()
		var body struct {
			IDs []json.Number `json:"ids"`
		}
		if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF || len(body.IDs) == 0 || len(body.IDs) > store.MaxQAReviewBatch {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid batch"})
			return
		}
		ids := make([]int64, 0, len(body.IDs))
		seen := make(map[int64]bool, len(body.IDs))
		for _, raw := range body.IDs {
			id, err := raw.Int64()
			if err != nil || id < 1 || seen[id] {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or duplicate ID"})
				return
			}
			seen[id] = true
			ids = append(ids, id)
		}
		updated, err := action(c.Request.Context(), ids)
		if errors.Is(err, store.ErrQAReviewConflict) {
			c.JSON(http.StatusConflict, gin.H{"updated": updated, "error": "selected items are no longer eligible"})
			return
		}
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"updated": updated, "error": "batch action did not complete"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"updated": updated})
	}
}
