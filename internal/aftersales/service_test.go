package aftersales

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/yinxiangpingfan/eihelp/internal/prompt"
	"github.com/yinxiangpingfan/eihelp/internal/testutil/fakemodel"
)

func newService(t *testing.T) (*Service, *fakemodel.Model) {
	t.Helper()
	tpl, err := prompt.Load()
	if err != nil {
		t.Fatal(err)
	}
	fm := fakemodel.New()
	return New(fm, tpl), fm
}

const validJSON = `{"order_id":"MH20260701123","request_type":"退款","expected_solution":"商品到货损坏,要求退款"}`

func strp(s string) *string { return &s }

func TestExtract_ValidJSON(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateContent(validJSON)
	ticket, err := svc.Extract(t.Context(), "订单 MH20260701123 到货就散架了,我要退款")
	if err != nil {
		t.Fatal(err)
	}
	want := Ticket{OrderID: strp("MH20260701123"), RequestType: "退款", ExpectedSolution: "商品到货损坏,要求退款"}
	if ticket.OrderID == nil || *ticket.OrderID != *want.OrderID || ticket.RequestType != want.RequestType || ticket.ExpectedSolution != want.ExpectedSolution {
		t.Errorf("ticket = %+v, want %+v", ticket, want)
	}
	input := fm.Inputs()[0]
	if len(input) != 2 || input[0].Role != schema.System || input[1].Role != schema.User || input[1].Content != "订单 MH20260701123 到货就散架了,我要退款" {
		t.Errorf("model input = %+v", input)
	}
}

func TestExtract_ToleratesFencesAndProse(t *testing.T) {
	cases := map[string]string{
		"markdown fence":     "```json\n" + validJSON + "\n```",
		"leading prose":      "以下是提取结果:" + validJSON,
		"surrounded by text": "好的,结果如下:\n" + validJSON + "\n以上。",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			svc, fm := newService(t)
			fm.AddGenerateContent(content)
			ticket, err := svc.Extract(t.Context(), "订单 MH20260701123 要退款")
			if err != nil {
				t.Fatal(err)
			}
			if ticket.OrderID == nil || *ticket.OrderID != "MH20260701123" || ticket.RequestType != "退款" {
				t.Errorf("ticket = %+v", ticket)
			}
		})
	}
}

func TestExtract_NormalizesMissingOrderID(t *testing.T) {
	for _, raw := range []string{`""`, `"无"`, `"null"`, `"none"`, `"N/A"`, `" - "`} {
		svc, fm := newService(t)
		fm.AddGenerateContent(`{"order_id":` + raw + `,"request_type":"维修","expected_solution":"修一下"}`)
		ticket, err := svc.Extract(t.Context(), "喂食器坏了")
		if err != nil {
			t.Fatalf("order_id=%s: %v", raw, err)
		}
		if ticket.OrderID != nil {
			t.Errorf("order_id=%s should normalize to nil, got %q", raw, *ticket.OrderID)
		}
	}
}

func TestExtract_MissingOrderIDKeyIsNull(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateContent(`{"request_type":"投诉","expected_solution":"投诉快递员"}`)
	ticket, err := svc.Extract(t.Context(), "快递员态度太差")
	if err != nil {
		t.Fatal(err)
	}
	if ticket.OrderID != nil || ticket.RequestType != "投诉" {
		t.Errorf("ticket = %+v", ticket)
	}
}

func TestExtract_HallucinatedOrderIDIsDropped(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateContent(`{"order_id":"MH99999999999","request_type":"退款","expected_solution":"退款"}`)
	ticket, err := svc.Extract(t.Context(), "东西坏了要退款,订单号忘了")
	if err != nil {
		t.Fatal(err)
	}
	if ticket.OrderID != nil {
		t.Errorf("order id not present in the input must be dropped, got %q", *ticket.OrderID)
	}
}

func TestExtract_InvalidEnumRetriesOnceThenSucceeds(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateContent(`{"order_id":null,"request_type":"退货退款","expected_solution":"x"}`)
	fm.AddGenerateContent(`{"order_id":null,"request_type":"其他","expected_solution":"x"}`)
	ticket, err := svc.Extract(t.Context(), "想退货")
	if err != nil {
		t.Fatal(err)
	}
	if ticket.RequestType != "其他" || len(fm.Inputs()) != 2 {
		t.Errorf("ticket = %+v, calls = %d", ticket, len(fm.Inputs()))
	}
}

func TestExtract_EmptyThenInvalidGivesUpAfterRetry(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateContent("   ")
	fm.AddGenerateContent(`{"order_id":null,"request_type":"不知道","expected_solution":""}`)
	_, err := svc.Extract(t.Context(), "随便")
	if !errors.Is(err, ErrInvalidOutput) {
		t.Fatalf("err = %v, want ErrInvalidOutput", err)
	}
	if len(fm.Inputs()) != 2 {
		t.Errorf("calls = %d, want exactly 2", len(fm.Inputs()))
	}
}

func TestExtract_TruncatedJSONRetries(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateContent(`{"order_id":"MH1","request_type":"退`)
	fm.AddGenerateContent(validJSON)
	ticket, err := svc.Extract(t.Context(), "订单 MH20260701123 要退款")
	if err != nil || ticket.RequestType != "退款" {
		t.Fatalf("ticket = %+v, err = %v", ticket, err)
	}
}

func TestExtract_UpstreamErrorRetriesOnce(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateError(errors.New("503 service unavailable"))
	fm.AddGenerateContent(validJSON)
	ticket, err := svc.Extract(t.Context(), "订单 MH20260701123 要退款")
	if err != nil || ticket == nil {
		t.Fatalf("ticket = %+v, err = %v", ticket, err)
	}
	if len(fm.Inputs()) != 2 {
		t.Errorf("calls = %d, want 2", len(fm.Inputs()))
	}
}

func TestExtract_UpstreamErrorTwiceIsErrUpstream(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateError(errors.New("timeout"))
	fm.AddGenerateError(errors.New("timeout"))
	_, err := svc.Extract(t.Context(), "订单 MH20260701123 要退款")
	if !errors.Is(err, ErrUpstream) {
		t.Fatalf("err = %v, want ErrUpstream", err)
	}
	if len(fm.Inputs()) != 2 {
		t.Errorf("calls = %d, want 2", len(fm.Inputs()))
	}
}

func TestExtract_UnsupportedResponseFormatIsNotRetried(t *testing.T) {
	svc, fm := newService(t)
	// 这是 DeepSeek 对 json_schema 的原话;换成不支持 json_object 的上游也会给类似的 400
	fm.AddGenerateError(errors.New(`error, status code: 400, message: This response_format type is unavailable now`))
	_, err := svc.Extract(t.Context(), "订单 MH20260701123 要退款")
	if !errors.Is(err, ErrUnsupportedResponseFormat) {
		t.Fatalf("err = %v, want ErrUnsupportedResponseFormat", err)
	}
	if len(fm.Inputs()) != 1 {
		t.Errorf("unsupported response_format must not be retried, calls = %d", len(fm.Inputs()))
	}
}

func TestExtract_CancelledContextIsNotRetried(t *testing.T) {
	svc, fm := newService(t)
	fm.AddGenerateError(errors.New("context canceled"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.Extract(ctx, "订单 MH20260701123 要退款")
	if !errors.Is(err, context.Canceled) || len(fm.Inputs()) != 1 {
		t.Fatalf("err = %v, calls = %d", err, len(fm.Inputs()))
	}
}

func TestExtract_EmptyTextIsRejectedWithoutCallingTheModel(t *testing.T) {
	svc, fm := newService(t)
	if _, err := svc.Extract(t.Context(), "  "); !errors.Is(err, ErrEmptyText) {
		t.Fatalf("err = %v, want ErrEmptyText", err)
	}
	if len(fm.Calls()) != 0 {
		t.Errorf("model must not be called for empty text")
	}
}

func TestRequestTypes_AreExactlyTheFiveFromMewhelp(t *testing.T) {
	if got := strings.Join(RequestTypes, ","); got != "退款,换货,维修,投诉,其他" {
		t.Errorf("RequestTypes = %s", got)
	}
}
