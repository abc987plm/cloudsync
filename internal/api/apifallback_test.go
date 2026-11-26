// SPDX-License-Identifier: AGPL-3.0-or-later
// apifallback_test.go —— 未知 /api/* 的 JSON 404 契约（P2 十七轮）。
//
// 判定标准（三条缺一不可）：
//  1. 未知 /api/* → 404 + application/json + 统一错误壳（含 trace_id）；
//  2. UI 路径（/、任意 SPA 路由）→ 仍然 200 + html（SPA 兜底不被破坏）；
//  3. "路径存在、方法不对" → 仍然 405 + Allow（不能退化成 404）。
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestUnknownAPIPathReturnsJSON404 未知 API 路径必须是 404 JSON，而不是 SPA 的 200 HTML。
func TestUnknownAPIPathReturnsJSON404(t *testing.T) {
	s := newTestServer(t, Options{Port: 0})
	paths := []string{
		"/api/v1/definitely-not-exists",
		"/api/v1/accounts/acc1/unknown-sub",
		"/api", // 裸命名空间也不能回落到 index.html
	}
	for _, p := range paths {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))

		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s 状态码 = %d，期望 404（body=%s）", p, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("%s Content-Type = %q，期望 JSON", p, ct)
		}
		body := rec.Body.String()
		if strings.Contains(body, "<html") {
			t.Fatalf("%s 返回了 HTML（SPA 兜底没被绕开）: %s", p, body)
		}
		env := decodeEnvelope(t, body)
		if env.Code != string("STORE_NOT_FOUND") {
			t.Fatalf("%s code = %v，期望 STORE_NOT_FOUND", p, env.Code)
		}
		if env.TraceID == "" {
			t.Fatalf("%s trace_id 为空（404 也必须带 trace）", p)
		}
		if rec.Header().Get("Allow") != "" {
			t.Fatalf("%s 不应带 Allow 头（路径本身不存在）", p)
		}
	}
}

// TestSPAFallbackStillServesHTML UI 路径仍由 SPA 兜底（本次改动的回归护栏）。
//
// 需要完整装配（svc 非 nil）才会注册 `GET /`：系统自检模式下 SPA 本就不挂载。
func TestSPAFallbackStillServesHTML(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	for _, p := range []string{"/", "/some-spa-route", "/drive/root/deep"} {
		rec := h.do(http.MethodGet, p, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 状态码 = %d，期望 200（body=%s）", p, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Fatalf("%s Content-Type = %q，期望 html", p, ct)
		}
	}
}

// TestUnknownAPIPathWithFullRoutes 完整路由表下同样 404 JSON（已注册路由不受影响）。
func TestUnknownAPIPathWithFullRoutes(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	rec := h.do(http.MethodGet, "/api/v1/definitely-not-exists", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404（body=%s）", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q，期望 JSON", ct)
	}
	// 已注册路由必须照旧可用（拦截层不能把正常请求吃了）。
	ok := h.do(http.MethodGet, "/api/v1/system/health", nil)
	if ok.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system/health 被误伤: %d %s", ok.Code, ok.Body.String())
	}
}

// TestMethodMismatchStays405 "路径存在、方法不对"必须是 405 + 非空 Allow，
// 不得退化成 404，也不得被 SPA 兜底吞成 200。
//
// 刻意走完整路由表（newHarness）：只有全路由模式下 `GET /` 这条 SPA 子树才
// 存在，而它正是"GET 落在只注册了 POST 的子路径上"会把 405 吞成 200 的根因。
// 用自检模式（newTestServer）跑后两行只会得到 404（/sync-roots 压根没注册），
// 测不到真正要守的东西。
func TestMethodMismatchStays405(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	cases := []struct {
		method    string
		path      string
		wantAllow string // Allow 必须包含该方法；RFC 允许额外列出 HEAD，故用 Contains
		why       string
	}{
		{http.MethodPost, "/api/v1/system/info", http.MethodGet,
			"只有 GET 的路径 + 非 GET 方法 → 交回 mux 原生 405"},
		{http.MethodDelete, "/api/v1/system/health", http.MethodGet,
			"同上，换 DELETE 验探针集不依赖具体方法"},
		{http.MethodPut, "/api/v1/sync-roots", http.MethodGet,
			"只有 GET/POST 的路径 + 两者都不是的方法 → Allow 至少含其一"},
		{http.MethodGet, "/api/v1/sync-roots/sr1/confirm", http.MethodPost,
			"只注册了 POST 的子路径 + GET → GET 会命中 `GET /` 子树（SPA）"},
	}
	for _, c := range cases {
		rec := h.do(c.method, c.path, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s 状态码 = %d，期望 405（%s；body=%s）",
				c.method, c.path, rec.Code, c.why, rec.Body.String())
		}
		allow := rec.Header().Get("Allow")
		t.Logf("%s %s → 405, Allow=%q", c.method, c.path, allow)
		// 显式断言非空：把 405 交回 mux 生成 Allow 之后，若哪天 mux 不再生成，
		// 光靠 Contains 会以"Allow 里没有 GET"这种绕的原因失败。
		if allow == "" {
			t.Fatalf("%s %s 的 Allow 头为空（405 必须带 Allow；%s）", c.method, c.path, c.why)
		}
		if !strings.Contains(allow, c.wantAllow) {
			t.Fatalf("%s %s 的 Allow = %q，应包含 %s", c.method, c.path, allow, c.wantAllow)
		}
		// 最要命的一种退化：405 被 SPA 兜底接走，回 200 + index.html。
		if strings.Contains(rec.Body.String(), "<html") {
			t.Fatalf("%s %s 返回了 HTML（405 被 SPA 吞成 200；%s）", c.method, c.path, c.why)
		}
	}
}

// TestUnknownAPIPathAnyMethodStaysJSON404 未注册的 /api/* 不分方法都是 404 JSON。
// 404/405 的区分只能看"路径本身在不在"，不能看方法。
func TestUnknownAPIPathAnyMethodStaysJSON404(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	methods := []string{
		http.MethodGet, http.MethodHead, http.MethodPost,
		http.MethodPut, http.MethodPatch, http.MethodDelete,
	}
	for _, m := range methods {
		rec := h.do(m, "/api/v1/definitely-not-exists", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s 未知路径状态码 = %d，期望 404（body=%s）", m, rec.Code, rec.Body.String())
		}
		if allow := rec.Header().Get("Allow"); allow != "" {
			t.Fatalf("%s 未知路径不应带 Allow 头（Allow=%q）", m, allow)
		}
		env := decodeEnvelope(t, rec.Body.String())
		if env.Code != string("STORE_NOT_FOUND") {
			t.Fatalf("%s code = %v，期望 STORE_NOT_FOUND", m, env.Code)
		}
	}
}
