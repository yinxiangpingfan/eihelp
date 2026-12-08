// Package api 是 HTTP 层:gin 路由、请求/响应契约、SSE 组帧与错误契约。
// 业务逻辑不在这里,这里只做协议翻译。
package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

const maxRequestBodyBytes = 1 << 20 // 1 MiB

// NewRouter 返回装配好路由的 gin 引擎;传 nil 的 handler 不会注册对应路由。
// 可选附加参数支持 *ActionsHandler 与 *ConversationsHandler。
func NewRouter(chatHandler *ChatHandler, extractHandler *ExtractHandler, extra ...any) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBodyBytes)
		}
		c.Next()
	})
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	if chatHandler != nil {
		r.POST("/api/chat", chatHandler.Handle)
		r.POST("/api/agent", chatHandler.HandleAgent)
	}
	if extractHandler != nil {
		r.POST("/api/extract", extractHandler.Handle)
	}
	for _, h := range extra {
		switch v := h.(type) {
		case *ActionsHandler:
			if v != nil {
				r.POST("/api/actions/create-ticket", v.CreateTicket)
				r.POST("/api/actions/create-refund", v.CreateRefund)
				r.POST("/api/actions/resume", v.Resume)
			}
		case *ConversationsHandler:
			if v != nil {
				r.GET("/api/conversations", v.List)
				r.GET("/api/conversations/:id/messages", v.ListMessages)
			}
		case *FeedbackHandler:
			if v != nil {
				r.POST("/api/feedback", v.Handle)
			}
		case *ReviewHandler:
			if v != nil {
				r.GET("/api/review/queue", v.ListQueue)
				r.POST("/api/review/run", v.RunBatch)
				r.GET("/api/review/:id", v.Detail)
				r.POST("/api/review/:id/approve", v.Approve)
				r.POST("/api/review/:id/reject", v.Reject)
			}
		case *ObservabilityHandler:
			if v != nil {
				r.GET("/api/observability/overview", v.Overview)
			}
		}
	}
	registerStatic(r)
	return r
}
