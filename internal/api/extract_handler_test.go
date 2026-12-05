package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func newExtractRouter(t *testing.T, fm *fakemodel.Model) *gin.Engine {
	t.Helper()
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	svc := aftersales.New(fm, tpl)
	gin.SetMode(gin.TestMode)
	return NewRouter(nil, NewExtractHandler(svc))
}

func postExtract(r *gin.Engine, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/extract", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	return rec
}

func TestExtractHandler_ReturnsTicketJSON(t *testing.T) {
	fm := fakemodel.New()
	fm.AddGenerateContent(`{"order_id":"MH1","request_type":"退款","expected_solution":"全额退款"}`)
	rec := postExtract(newExtractRouter(t, fm), `{"text":"订单 MH1 坏了要退款"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"order_id":"MH1","request_type":"退款","expected_solution":"全额退款"}` {
		t.Errorf("body = %s", got)
	}
}

func TestExtractHandler_NullOrderIDWhenMissing(t *testing.T) {
	fm := fakemodel.New()
	fm.AddGenerateContent(`{"order_id":null,"request_type":"维修","expected_solution":"修一下"}`)
	rec := postExtract(newExtractRouter(t, fm), `{"text":"喂食器坏了"}`)
	if !strings.Contains(rec.Body.String(), `"order_id":null`) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestExtractHandler_EmptyTextIs400(t *testing.T) {
	rec := postExtract(newExtractRouter(t, fakemodel.New()), `{"text":"  "}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), ErrorTypeInvalidRequest) {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExtractHandler_InvalidJSONIs400(t *testing.T) {
	rec := postExtract(newExtractRouter(t, fakemodel.New()), `{"text":`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestExtractHandler_InvalidOutputTwiceIs502(t *testing.T) {
	fm := fakemodel.New()
	fm.AddGenerateContent("不是json")
	fm.AddGenerateContent(`{"request_type":"瞎填"}`)
	rec := postExtract(newExtractRouter(t, fm), `{"text":"退货"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"invalid_structured_output"`) || !strings.Contains(rec.Body.String(), ErrorTypeUpstream) {
		t.Errorf("body = %s", rec.Body.String())
	}
	if len(fm.Calls()) != 2 {
		t.Errorf("calls = %d, want 2", len(fm.Calls()))
	}
}

func TestExtractHandler_UpstreamDownIs502(t *testing.T) {
	fm := fakemodel.New()
	fm.AddGenerateError(errors.New("connection refused"))
	fm.AddGenerateError(errors.New("connection refused"))
	rec := postExtract(newExtractRouter(t, fm), `{"text":"退货"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"code":"upstream_unavailable"`) {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExtractHandler_UnsupportedResponseFormatIs502WithHint(t *testing.T) {
	fm := fakemodel.New()
	fm.AddGenerateError(errors.New("status code: 400, message: This response_format type is unavailable now"))
	rec := postExtract(newExtractRouter(t, fm), `{"text":"退货"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"code":"response_format_unsupported"`) || !strings.Contains(body, "json_object") {
		t.Errorf("body should name json_object and the code, got %s", body)
	}
	if len(fm.Calls()) != 1 {
		t.Errorf("must not retry a config mismatch, calls = %d", len(fm.Calls()))
	}
}
