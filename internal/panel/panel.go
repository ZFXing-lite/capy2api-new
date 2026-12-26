package panel

import (
	_ "embed"
	"net/http"
)

//go:embed index.html
var indexHTML []byte

// HTML 返回面板页面。
func HTML() []byte { return indexHTML }

// Handler 提供面板静态页。
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Header().Set("cache-control", "no-store")
		w.Header().Set("x-content-type-options", "nosniff")
		// 内嵌页面只用自身脚本，禁止外部资源。
		w.Header().Set("content-security-policy",
			"default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'")
		_, _ = w.Write(indexHTML)
	})
}
