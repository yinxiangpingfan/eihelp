package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestWriteError_ShapeAndStatus(t *testing.T) {
	r := newTestRouter(t)
	r.GET("/boom", func(c *gin.Context) {
		writeError(c, http.StatusBadGateway, "upstream_error", "upstream_unavailable", "上游模型暂时不可用,请稍后重试")
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"error":{"message":"上游模型暂时不可用,请稍后重试","type":"upstream_error","code":"upstream_unavailable"}}` {
		t.Errorf("body = %s", got)
	}
}

func TestWriteError_OmitsEmptyCode(t *testing.T) {
	r := newTestRouter(t)
	r.GET("/bad", func(c *gin.Context) {
		writeError(c, http.StatusBadRequest, "invalid_request_error", "", "message 不能为空")
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bad", nil))
	if strings.Contains(rec.Body.String(), "code") {
		t.Errorf("empty code should be omitted: %s", rec.Body.String())
	}
}

// failingWriter 让每次 Write 都失败,模拟客户端断开后的 broken pipe。
type failingWriter struct {
	header http.Header
	err    error
}

func (f *failingWriter) Header() http.Header       { return f.header }
func (f *failingWriter) WriteHeader(int)           {}
func (f *failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestSSEWriter_WriteFailureIsReturned(t *testing.T) {
	w := NewSSEWriter(&failingWriter{header: http.Header{}, err: errors.New("broken pipe")}, "id", "m")
	// 写响应头不会报错,第一帧才会
	if err := w.Content("x"); err == nil {
		t.Fatal("want the writer's error to surface so the caller can cancel the upstream call")
	}
}
