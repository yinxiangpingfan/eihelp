// Package api 是 HTTP 层:gin 路由、请求/响应契约、SSE 组帧与错误契约。
// 业务逻辑不在这里,这里只做协议翻译。
package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// NewRouter 返回装配好路由的 gin 引擎;传 nil 的 handler 不会注册对应路由。
func NewRouter(chatHandler *ChatHandler, extractHandler *ExtractHandler) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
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
	registerStatic(r)
	return r
}
