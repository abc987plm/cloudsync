// Package webui 内嵌 Web UI（T-10 的 M1 版：免构建单页应用）。
//
// 为什么 M1 先不上 Vite+React：构建链（node_modules、esbuild 二进制）
// 会把"能否冒烟验证"和"前端工程"耦合在一起。M1 用一个零依赖单文件 UI
// 先跑通完整闭环；T-10 的正式版把产物输出到 web/dist 后，本包的 embed
// 目标一改即可切换，API 契约不变。
package webui

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static
var staticFS embed.FS

// Handler 返回 UI 的静态文件服务（SPA：未知路径回落到 index.html）。
func Handler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		// go:embed 编译期保证存在，到这里即程序组装错误。
		return http.NotFoundHandler()
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 只允许回落在页面路径上；API 前缀的 404 交给 API 路由自己表达。
		if _, err := fs.Stat(sub, trimLeadingSlash(r.URL.Path)); err != nil {
			// SPA 回落：让前端路由接管。
			serveIndex(w, sub)
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}

// serveIndex 输出 index.html（SPA 回落）。
func serveIndex(w http.ResponseWriter, sub fs.FS) {
	data, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		http.NotFound(w, newEmptyRequest())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

// newEmptyRequest 构造空请求（http.NotFound 需要）。
func newEmptyRequest() *http.Request {
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	return req
}

// trimLeadingSlash 去掉路径首个 '/'（fs.Stat 不接受以 '/' 开头的相对路径）。
func trimLeadingSlash(p string) string {
	if len(p) > 0 && p[0] == '/' {
		return p[1:]
	}
	return p
}
