// SPDX-License-Identifier: AGPL-3.0-or-later
// qrconfirm_test.go —— P0 二轮：确认态双路径取 Cookie（路径A getSessionForPC 主 /
// 路径B GET redirectUrl 回退）+ 错误信息透出（不得退化成 "qr_poll: " 空消息）。
package alist189dual

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// confirmServer 是确认态专用假天翼端点（可编程 A/B 行为）。
type confirmServer struct {
	srv *httptest.Server
	a   atomic.Int32 // getSessionForPC 命中数
	b   atomic.Int32 // redirectUrl 命中数
	// 行为开关
	aSetsCookie bool   // 路径 A 响应 Set-Cookie COOKIE_LOGIN_USER
	aStatus     int    // 路径 A 状态码（默认 200）
	aBody       string // 路径 A 响应体
	bSetsCookie bool   // 路径 B 响应 Set-Cookie COOKIE_LOGIN_USER
	bStatus     int    // 路径 B 状态码（默认 200）
	seedCookie  string // 预先种的无关 Cookie（诊断"仅名字"断言用）
	lastBQuery  atomic.Value
}

func newConfirmServer(t *testing.T) (*confirmServer, *HTTPQRTransport) {
	t.Helper()
	cs := &confirmServer{aStatus: 200, bStatus: 200,
		aBody: `{"sessionKey":"sk-1","accessToken":"at-1","loginName":"天翼用户"}`}
	mux := http.NewServeMux()
	mux.HandleFunc("/getSessionForPC.action", func(w http.ResponseWriter, r *http.Request) {
		cs.a.Add(1)
		if cs.seedCookie != "" {
			http.SetCookie(w, &http.Cookie{Name: "SRV_SEED", Value: cs.seedCookie, Path: "/"})
		}
		if cs.aSetsCookie {
			http.SetCookie(w, &http.Cookie{Name: QRCookieKey, Value: "login-from-a", Path: "/"})
		}
		w.WriteHeader(cs.aStatus)
		_, _ = w.Write([]byte(cs.aBody))
	})
	mux.HandleFunc("/portal/sso", func(w http.ResponseWriter, r *http.Request) {
		cs.b.Add(1)
		cs.lastBQuery.Store(r.URL.RawQuery)
		if cs.bSetsCookie {
			http.SetCookie(w, &http.Cookie{Name: QRCookieKey, Value: "login-from-b", Path: "/"})
		}
		w.WriteHeader(cs.bStatus)
		_, _ = w.Write([]byte("ok"))
	})
	cs.srv = httptest.NewServer(mux)
	t.Cleanup(cs.srv.Close)
	tr := NewHTTPQRTransport(cs.srv.Client()).WithBaseURLs(cs.srv.URL, cs.srv.URL, cs.srv.URL)
	return cs, tr
}

// ① 路径 A 成功（响应 Set-Cookie 落 jar）→ 直接用 A，不触发 B。
func TestConfirmPathASuccess(t *testing.T) {
	cs, tr := newConfirmServer(t)
	cs.aSetsCookie = true

	cookies, tokens, err := tr.confirmLogin(context.Background(), cs.srv.URL+"/portal/sso?ticket=x")
	if err != nil {
		t.Fatalf("confirmLogin: %v", err)
	}
	if cookies[QRCookieKey] != "login-from-a" {
		t.Fatalf("路径 A 的 Cookie 未取到: %v", cookieNames(cookies))
	}
	if tokens["sessionKey"] != "sk-1" || tokens["loginName"] != "天翼用户" {
		t.Fatalf("token 解析错误: %v", tokens)
	}
	if cs.b.Load() != 0 {
		t.Fatalf("A 已成功时不得触发 B: b=%d", cs.b.Load())
	}
}

// ② 路径 A 成功但 jar 无登录 Cookie → B 回退成功，合并 A 优先。
func TestConfirmPathBFallback(t *testing.T) {
	cs, tr := newConfirmServer(t)
	cs.bSetsCookie = true // 只有 B 会给登录 Cookie

	cookies, _, err := tr.confirmLogin(context.Background(), cs.srv.URL+"/portal/sso?ticket=x")
	if err != nil {
		t.Fatalf("confirmLogin: %v", err)
	}
	if cookies[QRCookieKey] != "login-from-b" {
		t.Fatalf("B 回退 Cookie 未取到: %v", cookieNames(cookies))
	}
	if cs.a.Load() == 0 || cs.b.Load() == 0 {
		t.Fatalf("路径命中数异常: a=%d b=%d", cs.a.Load(), cs.b.Load())
	}
}

// ③ A、B 都失败 → 错误含诊断字段；绝不允许退化成空消息。
func TestConfirmBothFailDiagnostic(t *testing.T) {
	cs, tr := newConfirmServer(t)
	cs.aStatus = 500
	cs.aBody = "boom-detail-500"
	cs.bStatus = 200 // B 也拿不到 Cookie
	cs.seedCookie = "sv-secret-value"

	_, _, err := tr.confirmLogin(context.Background(), cs.srv.URL+"/portal/sso?ticket=x")
	if err == nil {
		t.Fatal("双路径失败必须报错")
	}
	msg := err.Error()
	// 诊断要素：A 的状态码与响应体、cookie 名字列表。
	for _, want := range []string{"getSessionForPC status=500", "boom-detail-500", "SRV_SEED", QRCookieKey} {
		if !strings.Contains(msg, want) {
			t.Fatalf("诊断信息缺 %q: %s", want, msg)
		}
	}
	// 敏感值必须脱敏（只允许名字出现）。
	if strings.Contains(msg, "sv-secret-value") {
		t.Fatalf("cookie 值泄漏进错误信息: %s", msg)
	}
	// 错误码：未拿到登录 Cookie = AUTH_INVALID_GRANT（可操作：重新扫码）。
	if model.CodeOf(err) != model.CodeAuthInvalidGrant {
		t.Fatalf("错误码错误: %v", model.CodeOf(err))
	}
	if strings.TrimSpace(msg) == "" || strings.HasSuffix(msg, ": ") {
		t.Fatalf("错误消息不得为空/后缀空: %q", msg)
	}
}

// ④ redirectUrl 为相对路径 → 自动用 webBase 拼绝对 URL。
func TestConfirmRelativeRedirect(t *testing.T) {
	cs, tr := newConfirmServer(t)
	cs.bSetsCookie = true

	cookies, _, err := tr.confirmLogin(context.Background(), "/portal/sso?ticket=rel")
	if err != nil {
		t.Fatalf("相对路径 redirectUrl 应可回退: %v", err)
	}
	if cookies[QRCookieKey] != "login-from-b" {
		t.Fatalf("相对路径 B 回退失败: %v", cookieNames(cookies))
	}
}

// ⑤ redirectUrl 含 HTML 实体 &amp; → 解码后请求参数正确。
func TestConfirmHTMLEntityRedirect(t *testing.T) {
	cs, tr := newConfirmServer(t)
	cs.bSetsCookie = true

	raw := cs.srv.URL + "/portal/sso?a=1&amp;parse=false&ticket=ent"
	if _, _, err := tr.confirmLogin(context.Background(), raw); err != nil {
		t.Fatalf("含 &amp; 的 redirectUrl 应可回退: %v", err)
	}
	got := cs.lastBQuery.Load().(string)
	if !strings.Contains(got, "parse=false") || strings.Contains(got, "amp;parse") {
		t.Fatalf("&amp; 未正确解码: %q", got)
	}
}

// ⑥ 错误透传单测：WrapBizError 空业务码 + cause → 用 cause 错误码，不默认 NET_RESET。
func TestWrapBizErrorNoEmptyBizCodeSwallow(t *testing.T) {
	cause := model.E(model.CodeAuthInvalidGrant, "真实失败详情")
	e := WrapBizError("qr_poll", "", 0, cause)
	if e.Code != model.CodeAuthInvalidGrant {
		t.Fatalf("空业务码应沿用 cause 错误码: %v", e.Code)
	}
	if e.Code == model.CodeNetReset {
		t.Fatal("不得默认成 NET_RESET（历史双吞 bug）")
	}
	if !strings.Contains(e.Msg, "真实失败详情") {
		t.Fatalf("message 必须携带底层文本: %q", e.Msg)
	}

	plain := errors.New("dial tcp 10.0.0.1:443: i/o timeout")
	e2 := WrapBizError("qr_poll", "", 0, plain)
	if e2.Code == model.CodeNetReset {
		t.Fatal("普通错误的包装也不得默认 NET_RESET")
	}
	if !strings.Contains(e2.Msg, "i/o timeout") {
		t.Fatalf("普通错误文本必须透出: %q", e2.Msg)
	}
}

// ⑦ NormalizeAuthError：AppError 原样透传（code+message 零损失）。
func TestNormalizeAuthErrorPassthrough(t *testing.T) {
	inner := model.E(model.CodeCloudBusinessUnmapped, "qrcodeLoginState 缺 status（msg=风控）")
	got := NormalizeAuthError("qr_poll", inner)
	if model.CodeOf(got) != model.CodeCloudBusinessUnmapped {
		t.Fatalf("AppError 应原样透传: %v", model.CodeOf(got))
	}
	if !strings.Contains(got.Error(), "风控") {
		t.Fatalf("message 丢失: %v", got)
	}
	if NormalizeAuthError("qr_poll", nil) != nil {
		t.Fatal("nil 应透传 nil")
	}
}

// ⑧ SSON-only 确认（P0 三轮实测形态）：路径 A 只落 SSON（无 COOKIE_LOGIN_USER）→ 成功。
func TestConfirmSSONOnly(t *testing.T) {
	cs, _ := newConfirmServer(t)
	// 路径 A 响应 Set-Cookie SSON（真实天翼扫码会话键名）。
	mux := http.NewServeMux()
	mux.HandleFunc("/getSessionForPC.action", func(w http.ResponseWriter, r *http.Request) {
		cs.a.Add(1)
		http.SetCookie(w, &http.Cookie{Name: "SSON", Value: "sson-abc", Path: "/"})
		_, _ = w.Write([]byte(`<userSession><loginName>18900000000@189.cn</loginName><sessionKey>sk</sessionKey></userSession>`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tr2 := NewHTTPQRTransport(srv.Client()).WithBaseURLs(srv.URL, srv.URL, srv.URL)

	cookies, tokens, err := tr2.confirmLogin(context.Background(), srv.URL+"/web/main")
	if err != nil {
		t.Fatalf("SSON-only 应通过: %v", err)
	}
	if cookies["SSON"] != "sson-abc" {
		t.Fatalf("SSON 未收入: %v", cookieNames(cookies))
	}
	if tokens["loginName"] != "18900000000@189.cn" {
		t.Fatalf("XML token 解析失败: %v", tokens)
	}
	if cs.b.Load() != 0 {
		t.Fatal("SSON 已命中时不应触发路径 B")
	}
}

// ⑨ 双键都缺 → 错误点名 SSON 与 COOKIE_LOGIN_USER（可操作提示）。
func TestConfirmErrorNamesBothKeys(t *testing.T) {
	_, tr := newConfirmServer(t) // A/B 都不落会话 cookie
	_, _, err := tr.confirmLogin(context.Background(), "https://cloud.189.cn/web/main")
	if err == nil {
		t.Fatal("双键都缺必须报错")
	}
	for _, k := range QRCookieKeys {
		if !strings.Contains(err.Error(), k) {
			t.Fatalf("错误必须点名 %s: %v", k, err)
		}
	}
}

// ⑩ 路径 C（web/main 预热）：SSON 会话下服务端补发网页 Cookie → 合并入凭证。
func TestConfirmWarmWebSession(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/getSessionForPC.action", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SSON", Value: "sson-1", Path: "/"})
		_, _ = w.Write([]byte(`{"sessionKey":"sk"}`))
	})
	mux.HandleFunc("/web/main", func(w http.ResponseWriter, r *http.Request) {
		// 只有 SSON 会话在才补发网页 Cookie（真实天翼行为）。
		if c, err := r.Cookie("SSON"); err == nil && c.Value == "sson-1" {
			http.SetCookie(w, &http.Cookie{Name: QRCookieKey, Value: "web-session-1", Path: "/"})
		}
		_, _ = w.Write([]byte("<html>main</html>"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tr := NewHTTPQRTransport(srv.Client()).WithBaseURLs(srv.URL, srv.URL, srv.URL)

	cookies, _, err := tr.confirmLogin(context.Background(), srv.URL+"/web/main")
	if err != nil {
		t.Fatalf("确认失败: %v", err)
	}
	if cookies["SSON"] != "sson-1" {
		t.Fatalf("SSON 丢失: %v", cookieNames(cookies))
	}
	if cookies[QRCookieKey] != "web-session-1" {
		t.Fatalf("网页体系 Cookie 未由 web/main 补发: %v", cookieNames(cookies))
	}
}

// ⑪ 路径 C 失败不致命：web/main 404 时仍以 A/B 凭证成功。
func TestConfirmWarmFailureTolerated(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/getSessionForPC.action", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SSON", Value: "sson-1", Path: "/"})
		_, _ = w.Write([]byte(`{"sessionKey":"sk"}`))
	})
	// 无 /web/main → 404
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tr := NewHTTPQRTransport(srv.Client()).WithBaseURLs(srv.URL, srv.URL, srv.URL)

	cookies, _, err := tr.confirmLogin(context.Background(), srv.URL+"/web/main")
	if err != nil {
		t.Fatalf("预热失败不应拖垮确认: %v", err)
	}
	if cookies["SSON"] != "sson-1" {
		t.Fatalf("SSON 丢失: %v", cookieNames(cookies))
	}
}
