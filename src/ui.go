package main

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed webroot
var uiFS embed.FS

// handleUI 把面板直接由网关提供：用浏览器打开 http://127.0.0.1:<port>/#key=<口令> 即可，
// 不需要管理器注入 shell。KSU WebUI 仍走 file:// + ksu.exec，两套入口共用同一份页面。
func (g *Gateway) handleUI(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/" || p == "/index.html":
		g.serveUIFile(w, "webroot/index.html", "text/html; charset=utf-8")
	case p == "/app.js":
		g.serveUIFile(w, "webroot/app.js", "application/javascript; charset=utf-8")
	case p == "/style.css":
		g.serveUIFile(w, "webroot/style.css", "text/css; charset=utf-8")
	default:
		if strings.HasPrefix(p, "/v1/") || p == "/api/health" {
			writeJSON(w, 404, map[string]any{"error": "未知接口"})
			return
		}
		writeJSON(w, 404, map[string]any{"error": "not found"})
	}
}

func (g *Gateway) serveUIFile(w http.ResponseWriter, name, ctype string) {
	b, err := fs.ReadFile(uiFS, name)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": "面板资源缺失"})
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}
