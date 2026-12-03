// Package api 是 HTTP 层:gin 路由、请求/响应契约、SSE 组帧与错误契约。
// 业务逻辑不在这里,这里只做协议翻译。
package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// NewRouter 返回装配好路由的 gin 引擎。
func NewRouter(chatHandler *ChatHandler) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	r.POST("/api/chat", chatHandler.Handle)
	return r
}
