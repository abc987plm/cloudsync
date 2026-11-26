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
// `mux.Handler(r)` 问一句"ServeMux 自己想给哪个 pattern"，分三种情形：
//
//	pattern 是真实路由                    → 放行，行为零变化；
//	pattern 空 + 有其它方法的路由         → 交回 mux，由它**原生**回 405 + Allow；
//	pattern = `GET /`（SPA 子树）+ 有其它方法的路由 → 自己回 405（见 apiFallback
//	                                        情形 B：交回 mux 会被 SPA 接走变 200）；
//	其余（没有任何方法的路由）           → 404 + 统一 JSON 错误壳。
//
// 完全不改动既有路由表。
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
// 含 HEAD 是刻意的：删掉它会改变"HEAD 落在只有 GET 的路径上应得 405"的语义。
//
// 不含 OPTIONS/CONNECT/TRACE —— **这只对未注册路径成立**（那种路径本身回 404，
// 用什么方法都一样）。对**已注册路径**，r.Method 不在本表 → 下面
// `m != r.Method` 一条都不过滤 → 6 个方法全探，只要命中就按"方法不匹配"
// 处理（405 + Allow），而不是当未知路径 404。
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
		_, pattern := s.mux.Handler(r)
		if pattern != "" && pattern != spaFallbackPattern {
			// 有真实路由认领（含方法路由）：原样交给 mux，行为零变化。
			next.ServeHTTP(w, r)
			return
		}
		// 走到这里只剩两种情形：
		//   A. pattern == ""        —— 当前方法没有任何 pattern 匹配（非 GET/HEAD）；
		//   B. pattern == "GET /"   —— 只命中了 SPA 子树（仅 GET/HEAD 会这样）。
		// 两种都要先回答"这条路径是不是只是方法不对"：那种必须保持 405
		//（把 405 说成 404 会让调用方以为接口被删了）。
		if allow := s.allowedMethods(r); len(allow) > 0 {
			if pattern == "" {
				// 情形 A：mux 自己的 405 判定会命中（Go 1.22 ServeMux 对
				// "路径有路由、方法不匹配"原生回 405 + Allow）。交回给它，
				// Allow 字符串不经过我们的手，也就不存在抄错/漏抄的问题。
				next.ServeHTTP(w, r)
				return
			}
			// 情形 B：**不能**交回 mux。GET/HEAD 会命中 `GET /` 子树被 SPA
			// 接走，返回 200 + index.html —— 那正是本层要消灭的
			// "405 被吞成 200"。这里显式 405；Allow 仍取 mux 的探针结果
			//（不是手写常量），与原生 405 的取值口径一致。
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
//
// 返回值有两个用途：判定该回 405 还是 404（空 = 404），以及在 GET/HEAD 会被
// SPA 子树吞掉的场景下拼 Allow 头（见 apiFallback 的情形 B）。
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
