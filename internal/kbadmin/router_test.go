package kbadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const adminHost = "127.0.0.1:8473"

type testService struct {
	list    func(string, int64, int) ([]store.QAExtraction, error)
	approve func([]int64) (int, error)
	reject  func([]int64) (int, error)
}

func (s testService) List(_ context.Context, status string, after int64, limit int) ([]store.QAExtraction, error) {
	return s.list(status, after, limit)
}
func (s testService) Approve(_ context.Context, ids []int64) (int, error) { return s.approve(ids) }
func (s testService) Reject(_ context.Context, ids []int64) (int, error)  { return s.reject(ids) }

func TestRequestGuards(t *testing.T) {
	const origin = "http://" + adminHost
	for _, tc := range []struct {
		name, method, path, host string
		origins                  []string
		want, wantWrites         int
	}{
		{"page", "GET", "/", adminHost, nil, 200, 0},
		{"script", "GET", "/review.js", adminHost, nil, 200, 0},
		{"stylesheet", "GET", "/review.css", adminHost, nil, 200, 0},
		{"wrong read host", "GET", "/", "evil.example", nil, 403, 0},
		{"wrong read port", "GET", "/api/qa", "127.0.0.1:8474", nil, 403, 0},
		{"missing read host", "GET", "/", "", nil, 403, 0},
		{"valid write", "POST", "/api/qa/approve", adminHost, []string{origin}, 200, 1},
		{"wrong write host", "POST", "/api/qa/approve", "evil.example", []string{origin}, 403, 0},
		{"no origin", "POST", "/api/qa/approve", adminHost, nil, 403, 0},
		{"cross origin", "POST", "/api/qa/approve", adminHost, []string{"http://evil.example"}, 403, 0},
		{"other loopback host", "POST", "/api/qa/approve", adminHost, []string{"http://localhost:8473"}, 403, 0},
		{"other port", "POST", "/api/qa/approve", adminHost, []string{"http://127.0.0.1:8474"}, 403, 0},
		{"other scheme", "POST", "/api/qa/approve", adminHost, []string{"https://" + adminHost}, 403, 0},
		{"origin path", "POST", "/api/qa/approve", adminHost, []string{origin + "/"}, 403, 0},
		{"opaque origin", "POST", "/api/qa/reject", adminHost, []string{"null"}, 403, 0},
		{"multiple origins", "POST", "/api/qa/approve", adminHost, []string{origin, "http://evil.example"}, 403, 0},
		{"preflight", "OPTIONS", "/api/qa/approve", adminHost, []string{"http://evil.example"}, 404, 0},
		{"no get mutations", "GET", "/api/qa/approve", adminHost, nil, 404, 0},
		{"no customer route", "POST", "/api/chat", adminHost, []string{origin}, 404, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			service := testService{
				approve: func([]int64) (int, error) { writes++; return 1, nil },
				reject:  func([]int64) (int, error) { writes++; return 1, nil },
			}
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"ids":[1]}`))
			req.Host = tc.host
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-Host", adminHost)
			for _, origin := range tc.origins {
				req.Header.Add("Origin", origin)
			}
			res := httptest.NewRecorder()
			New(service, adminHost).ServeHTTP(res, req)
			if res.Code != tc.want || writes != tc.wantWrites {
				t.Fatalf("status = %d, writes = %d, body = %s", res.Code, writes, res.Body)
			}
			if res.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatal("admin must not enable CORS")
			}
			if res.Header().Get("X-Frame-Options") != "SAMEORIGIN" || res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("missing security headers: %v", res.Header())
			}
		})
	}
}

func TestListStateAndPagination(t *testing.T) {
	const largeID = 9007199254740993
	const text = "<script>alert(1)</script>\nfull answer"
	chunkID := int64(999)
	source := "conversation #24"
	service := testService{list: func(status string, after int64, limit int) ([]store.QAExtraction, error) {
		if status != "pending" || after != 3 || limit != 6 {
			t.Fatalf("List(%q, %d, %d)", status, after, limit)
		}
		return []store.QAExtraction{
			{ID: 4, Status: store.QAKept, BatchNo: "batch-1", SourceRef: &source, Answer: text},
			{ID: 5, Status: store.QAKept, KnowledgeChunkID: &chunkID},
			{ID: 6, Status: store.QAApproved, KnowledgeChunkID: &chunkID},
			{ID: 7, Status: store.QARejected},
			{ID: largeID, Status: store.QADiscarded},
			{ID: largeID + 1, Status: store.QADiscarded},
		}, nil
	}}
	res := request(New(service, adminHost), "GET", "/api/qa?status=pending&after=3&limit=5", "", "")
	var page struct {
		Items []struct {
			ID, Status, Answer string
			BatchNo            string `json:"batch_no"`
			SourceRef          string `json:"source_ref"`
		} `json:"items"`
		NextAfter string `json:"next_after"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &page); res.Code != 200 || err != nil {
		t.Fatalf("status = %d, body = %s, decode = %v", res.Code, res.Body, err)
	}
	var states []string
	for _, item := range page.Items {
		states = append(states, item.Status)
	}
	if want := []string{"kept", "pending", "approved", "rejected", "discarded"}; !reflect.DeepEqual(states, want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	if page.Items[0].Answer != text || page.Items[0].BatchNo != "batch-1" || page.Items[0].SourceRef != source {
		t.Fatalf("incomplete content: %+v", page.Items[0])
	}
	if page.NextAfter != "9007199254740993" || page.Items[4].ID != page.NextAfter {
		t.Fatalf("unexpected cursor or ID: %+v", page)
	}
	if body := res.Body.String(); strings.Contains(body, "<script>") || strings.Contains(body, "KnowledgeChunkID") || strings.Contains(body, "knowledge_chunk_id") {
		t.Fatalf("unsafe response: %s", body)
	}
}

func TestListValidationAndEmpty(t *testing.T) {
	service := testService{list: func(status string, after int64, limit int) ([]store.QAExtraction, error) {
		if status != store.QAKept || after != 0 || limit != 21 {
			t.Fatalf("List(%q, %d, %d)", status, after, limit)
		}
		return nil, nil
	}}
	handler := New(service, adminHost)
	for _, query := range []string{"status=extracted", "status=kept&status=pending", "after=-1", "after=9223372036854775808", "limit=0", "limit=100", "limit=q"} {
		if res := request(handler, "GET", "/api/qa?"+query, "", ""); res.Code != 400 {
			t.Errorf("%q: status = %d", query, res.Code)
		}
	}
	res := request(handler, "GET", "/api/qa", "", "")
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"items":[]`) || strings.Contains(res.Body.String(), `next_after`) {
		t.Fatalf("empty list: status = %d, body = %s", res.Code, res.Body)
	}
}

func TestListMaximumUsesStoreLimit(t *testing.T) {
	service := testService{list: func(_ string, _ int64, limit int) ([]store.QAExtraction, error) {
		if limit != store.MaxQAReviewBatch {
			t.Fatalf("List limit = %d", limit)
		}
		return nil, nil
	}}
	res := request(New(service, adminHost), "GET", "/api/qa?limit=99", "", "")
	if res.Code != 200 {
		t.Fatalf("max page size: status = %d, body = %s", res.Code, res.Body)
	}
}

func TestBatchActions(t *testing.T) {
	var approved, rejected []int64
	backendErr := errors.New("internal database detail")
	service := testService{
		approve: func(ids []int64) (int, error) { approved = ids; return 1, backendErr },
		reject:  func(ids []int64) (int, error) { rejected = ids; return 2, nil },
	}
	handler := New(service, adminHost)
	for _, body := range []string{"{}", `{"ids":null}`, `{"ids":[]}`, `{"ids":[-1]}`, `{"ids":[1,1]}`, `{"ids":[1.2]}`, `{"ids":[9223372036854775808]}`, `{"ids":[1],"unexpected":1}`, `{"ids":[1]} {}`, strings.Repeat(" ", 8193)} {
		res := request(handler, "POST", "/api/qa/approve", "application/json", body)
		if res.Code != 400 {
			t.Errorf("invalid batch: status = %d, body = %s", res.Code, res.Body)
		}
	}
	res := request(handler, "POST", "/api/qa/approve", "text/plain", `{"ids":[1]}`)
	if res.Code != 415 || approved != nil {
		t.Fatalf("unsupported content type: status = %d, approved = %v", res.Code, approved)
	}
	res = request(handler, "POST", "/api/qa/approve", "application/json", `{"ids":[1,"9007199254740993"]}`)
	if res.Code != 500 || !reflect.DeepEqual(approved, []int64{1, 9007199254740993}) || !strings.Contains(res.Body.String(), `"updated":1`) || strings.Contains(res.Body.String(), backendErr.Error()) {
		t.Fatalf("failed publish: status = %d, approved = %v, body = %s", res.Code, approved, res.Body)
	}
	res = request(handler, "POST", "/api/qa/reject", "application/json; charset=utf-8", `{"ids":["7",8]}`)
	if res.Code != 200 || !reflect.DeepEqual(rejected, []int64{7, 8}) || res.Body.String() != `{"updated":2}` {
		t.Fatalf("reject: status = %d, rejected = %v, body = %s", res.Code, rejected, res.Body)
	}
}

func TestStaleReject(t *testing.T) {
	service := testService{reject: func([]int64) (int, error) { return 0, store.ErrQAReviewConflict }}
	res := request(New(service, adminHost), "POST", "/api/qa/reject", "application/json", `{"ids":[1]}`)
	if res.Code != 409 || strings.Contains(res.Body.String(), store.ErrQAReviewConflict.Error()) {
		t.Fatalf("stale reject: status = %d, body = %s", res.Code, res.Body)
	}
}

func request(handler http.Handler, method, path, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://"+adminHost+path, strings.NewReader(body))
	req.Header.Set("Origin", "http://"+adminHost)
	req.Header.Set("Content-Type", contentType)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}
