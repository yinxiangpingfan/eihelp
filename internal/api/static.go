package api

import (
	"embed"
	"io/fs"
	"net/http"

	"github.com/gin-gonic/gin"
)

// static 里放着演示用的聊天页(单文件,无构建步骤),编进二进制,GET / 直接出。
// 同源调用 /api/chat,不需要 CORS。
//
//go:embed static
var staticFS embed.FS

func registerStatic(r *gin.Engine) {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic("embed static: " + err.Error())
	}
	r.GET("/", gin.WrapH(http.FileServer(http.FS(sub))))
}
