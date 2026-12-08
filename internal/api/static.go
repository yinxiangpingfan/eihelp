package api

import (
	"embed"
	"io/fs"
	"net/http"

	"github.com/gin-gonic/gin"
)

// static 里放着演示用的聊天页与 ch09 审核/观测后台页(单文件,无构建步骤),编进二进制,同源调用 /api/*。
//
//go:embed static
var staticFS embed.FS

func registerStatic(r *gin.Engine) {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic("embed static: " + err.Error())
	}
	r.GET("/", gin.WrapH(http.FileServer(http.FS(sub))))
	r.GET("/review", serveStaticHTML("static/review.html"))
	r.GET("/observability", serveStaticHTML("static/observability.html"))
}

func serveStaticHTML(path string) gin.HandlerFunc {
	data, err := staticFS.ReadFile(path)
	if err != nil {
		panic("embed " + path + ": " + err.Error())
	}
	return func(c *gin.Context) {
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	}
}
