package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// writeError 按 OpenAI 风格回一个错误 JSON:{"error":{"message":…,"type":…,"code":…}}。
// 用于流开始之前的失败(400 参数非法、502 上游不可用);流中途的失败走 SSEWriter.Fail。
func writeError(c *gin.Context, status int, typ, code, message string) {
	c.JSON(status, ErrorBody{Error: ErrorObject{Message: message, Type: typ, Code: code}})
}

// bindJSON 解析并校验请求体,失败时已写出 400 并返回 false。
func bindJSON(c *gin.Context, req any) bool {
	if err := c.ShouldBindJSON(req); err != nil {
		writeError(c, http.StatusBadRequest, ErrorTypeInvalidRequest, "invalid_json", "请求体不是合法的 JSON")
		return false
	}
	return true
}
