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

// TestMethodMismatchStays405 路径存在但方法不对 → 405 + Allow，不得退化成 404。
func TestMethodMismatchStays405(t *testing.T) {
	s := newTestServer(t, Options{Port: 0})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system/info", nil)
	req.Header.Set("X-CSD-Request", "1") // 非 GET 必须带 CSRF 头，否则先被 CSRF 中间件挡掉
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d，期望 405（body=%s）", rec.Code, rec.Body.String())
	}
	allow := rec.Header().Get("Allow")
	if !strings.Contains(allow, http.MethodGet) {
		t.Fatalf("Allow = %q，应包含 GET", allow)
	}
	// 未知路径 + 非 GET：依然是 404 JSON（404/405 的区分不能靠方法）。
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/definitely-not-exists", nil)
	req2.Header.Set("X-CSD-Request", "1")
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("未知路径 POST 状态码 = %d，期望 404（body=%s）", rec2.Code, rec2.Body.String())
	}
	env := decodeEnvelope(t, rec2.Body.String())
	if env.Code != string("STORE_NOT_FOUND") {
		t.Fatalf("code = %v，期望 STORE_NOT_FOUND", env.Code)
	}
}
