package server

import (
	"net/http"
	"strings"

	"github.com/ZFXing-lite/capy2api/internal/panel"
)

// handlePanel 提供内嵌控制台。
//
// 面板与 API 同源：静态页本身不含凭据，所有数据访问都要带管理口令。
func (s *Server) handlePanel(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/" || p == "/panel" || p == "/panel/" {
		panel.Handler().ServeHTTP(w, r)
		return
	}
	if strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/admin/") {
		writeError(w, 404, "not_found", "接口不存在: "+p)
		return
	}
	// 其余路径一律回面板（单页应用语义）。
	panel.Handler().ServeHTTP(w, r)
}
