// SPDX-License-Identifier: AGPL-3.0-or-later
// apifallback.go —— 未注册的 /api/* 路径统一返回 JSON 404（P2 十七轮）。
//
// 背景：`routes()` 末尾注册了 `GET /`（内嵌 Web UI 的 SPA 兜底），它同样
// 吃下所有未知的 GET 路径。于是 `GET /api/v1/definitely-not-exists` 会拿到
// **200 + index.html**：调用方（前端/脚本/第三方集成）看到的是"成功拿到了
// 一页 HTML"，代码里 `resp.ok` 为真、JSON 解析才炸，排查成本极高。
//
// 语义应当是：/api/* 是 API 命名空间，未知路径 = 404 且是 JSON 错误壳
// （与项目统一响应壳一致，含 trace_id），绝不回落到 SPA。UI 路径（/、/drive、
// /settings…）继续由 SPA 兜底接管。
//
// 实现方式刻意**不加** ServeMux 的 catch-all 模式：`/api/` 与 `GET /` 在
// ServeMux 里属于"互相冲突"（无法判断谁更具体）会直接 panic，而按方法逐条
// 注册 `GET /api/` 又会把"方法不匹配 = 405"吞成 404。这里改成在 mux 之前用
// `mux.Handler(r)` 问一句"ServeMux 自己想给哪个 pattern"——空串即"真的没有
// 任何路由匹配"，此时再区分 404 与 405，完全不改动既有路由表。
package api

import (
	"net/http"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// spaFallbackPattern 是内嵌 Web UI 兜底注册的 ServeMux pattern 文本。
//
// 关键点：`GET /` 是**子树 pattern**，它"匹配"一切 GET/HEAD 路径。所以
// `mux.Handler` 返回非空 pattern 并不等于"有真实路由认领"——对
// `/api/v1/definitely-not-exists` 它返回的正是 `GET /`。必须把它当成
// "没匹配"，否则拦截层形同虚设（实测：不排除时该路径仍回落到 index.html）。
//
// 与 routes() 里的 `mux.Handle("GET /", webui.Handler())` 一一对应，
// 改动那里必须同步这里。
const spaFallbackPattern = "GET /"

// apiProbeMethods 是"路径存在但方法不对"判定时探测的方法集合（顺序即 Allow 头的顺序）。
//
// 不含 OPTIONS/CONNECT/TRACE：本项目不开 CORS 预检，也不支持隧道方法，
// 它们落到 API 命名空间里一律按"未知路径"处理。
var apiProbeMethods = []string{
	http.MethodGet,
	http.MethodHead,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
}

// apiFallback 把"没有任何路由匹配的 /api/* 请求"翻译成 JSON 404。
//
// 装配位置：中间件链最内层、ServeMux 之前（见 Handler）。放在中间件之内是
// 刻意的——trace/日志/panic 兜底对 404 同样要生效（响应壳里带 trace_id）。
func (s *Server) apiFallback(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if _, pattern := s.mux.Handler(r); pattern != "" && pattern != spaFallbackPattern {
			// 有真实路由认领（含方法路由）：原样交给 mux，行为零变化。
			next.ServeHTTP(w, r)
			return
		}
		// 走到这里 = 当前方法没有任何 pattern 匹配。先确认是不是"路径存在、
		// 只是方法不对"，那种情况必须保持 405（把 405 说成 404 会让调用方
		// 以为接口被删了）。
		if allow := s.allowedMethods(r); len(allow) > 0 {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		WriteError(w, r, model.E(model.CodeStoreNotFound,
			"接口不存在: %s %s", r.Method, r.URL.Path))
	})
}

// allowedMethods 返回"同一路径上已被注册的其它方法"（空 = 路径本身不存在）。
//
// 只探测不以 r.Method 为主的方法：调用它的前提是 mux 对 r.Method 无匹配，
// 因此任何非空 pattern（SPA 兜底除外）都意味着该路径对别的方法有效。
func (s *Server) allowedMethods(r *http.Request) []string {
	var allow []string
	for _, m := range apiProbeMethods {
		if m == r.Method {
			continue
		}
		// 浅拷贝即可：ServeMux 路由只看 Method/Host/URL.Path，不读 Body。
		probe := *r
		probe.Method = m
		if _, pattern := s.mux.Handler(&probe); pattern != "" && pattern != spaFallbackPattern {
			allow = append(allow, m)
		}
	}
	return allow
}

// isAPIPath 判断路径是否落在 API 命名空间（/api 与 /api/...）。
func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/")
}
