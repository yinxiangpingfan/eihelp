package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/yinxiangpingfan/eihelp/internal/aftersales"
)

// ExtractRequest 是 POST /api/extract 的请求体。
type ExtractRequest struct {
	Text string `json:"text"` // 必填,买家的售后描述原文
}

// ExtractHandler 把 aftersales.Service 的结果和错误翻译成 HTTP。
type ExtractHandler struct {
	svc *aftersales.Service
}

func NewExtractHandler(svc *aftersales.Service) *ExtractHandler {
	return &ExtractHandler{svc: svc}
}

// Handle 是 POST /api/extract:成功 200 工单 JSON;text 为空 / JSON 非法 400;上游问题一律 502。
func (h *ExtractHandler) Handle(c *gin.Context) {
	var req ExtractRequest
	if !bindJSON(c, &req) {
		return
	}
	ticket, err := h.svc.Extract(c.Request.Context(), req.Text)
	switch {
	case err == nil:
		c.JSON(http.StatusOK, ticket)
	case errors.Is(err, aftersales.ErrEmptyText):
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "empty_text", err.Error())
	case errors.Is(err, aftersales.ErrUnsupportedResponseFormat):
		writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "response_format_unsupported",
			"当前上游不支持 response_format=json_object,请检查 LLM_BASE_URL 指向的兼容端点")
	case errors.Is(err, aftersales.ErrInvalidOutput):
		writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "invalid_structured_output",
			"上游模型返回的结构化结果不合法,请稍后重试")
	case errors.Is(err, aftersales.ErrUpstream):
		writeError(c, http.StatusBadGateway, ErrorTypeUpstream, "upstream_unavailable", "上游模型暂时不可用,请稍后重试")
	default:
		writeError(c, http.StatusInternalServerError, "internal_error", "", "内部错误")
	}
}
