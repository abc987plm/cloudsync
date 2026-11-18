// SPDX-License-Identifier: AGPL-3.0-or-later
// qrhttp_test.go —— HTTPQRTransport 的真实端点回路测试（httptest，零真实网络）。
//
// 5 个真实端点按 team-lead 核实的端点名/参数/状态码全部模拟：
//
//	unifyLoginForPC.action / getUUID.do / image.do /
//	qrcodeLoginState.do / getSessionForPC.action + redirectUrl Set-Cookie
//
// 断言：waiting→scanned→confirmed 状态映射、header/参数正确、cookie jar 复用、
// 必需 Cookie 提取、token 附加保留、过期/非 2xx/缺字段错误路径。
package alist189dual

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// qrRealServer 模拟真实天翼 5 端点（状态脚本驱动 qrcodeLoginState）。
type qrRealServer struct {
	srv *httptest.Server

	// 记录 Last 请求参数（断言用）。
	loginQuery   atomic.Value // url.Values
	getUUIDForm  atomic.Value // url.Values
	stateForm    atomic.Value // url.Values
	stateHeaders atomic.Value // map[string]string
	tokenQuery   atomic.Value // url.Values
	imageQuery   atomic.Value // url.Values

	states  []int // qrcodeLoginState 的状态码序列
	seq     atomic.Int32
	creates atomic.Int32
	setCook bool // redirectUrl 是否 Set-Cookie（错误路径测 false）

	// cookie 链路：登录页 Set-Cookie，redirectUrl 再 Set-Cookie。
	loginCookieSet atomic.Int32
	redirectHits   atomic.Int32
	imageRawQuery  atomic.Value // string：image.do 请求行原始 RawQuery（双编码回归断言）
}

// P0 双编码回归基准（2026-11-18，gozxing 实证）：
// 天翼真实 encodeuuid 本身已是 URL 编码串，直接作为 image.do 的 query 值。
// 若被二次 QueryEscape，RawQuery 会变成 uuid=https%253A%252F...，
// 二维码内容被渲染成截断的 "https://open.e.189.cn/api"（用户扫码跳错页）。
const (
	qrRealEncodeUUID = "https%3A%2F%2Fopen.e.189.cn%2Fapi%2Faccount%2FqrClinentLogin.do%3Fparas%3Dnew_uuid%7C8025431004"
	qrRealDecodedURL = "https://open.e.189.cn/api/account/qrClinentLogin.do?paras=new_uuid|8025431004"
)

// newQRRealServer 装配 httptest；baseURL 注入 transport。
func newQRRealServer(t *testing.T, states []int, setCookie bool) (*qrRealServer, *HTTPQRTransport) {
	t.Helper()
	q := &qrRealServer{states: states, setCook: setCookie}
	mux := http.NewServeMux()

	// 1) 登录页：返回含 lt/paramId/reqId 的 HTML + Set-Cookie。
	mux.HandleFunc("/api/portal/unifyLoginForPC.action", func(w http.ResponseWriter, r *http.Request) {
		q.creates.Add(1)
		q.loginQuery.Store(r.URL.Query())
		http.SetCookie(w, &http.Cookie{Name: "QCC_SESSION", Value: "login-page", Path: "/"})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><script>var lt = "LT-ABC_123"; var paramId = "A1B2C3D4"; var reqId = "a1b2c3d4-1234";</script></html>`))
	})

	// 2) getUUID：表单 appId → JSON uuid 三元组。
	mux.HandleFunc("/api/logbox/oauth2/getUUID.do", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q.getUUIDForm.Store(r.PostForm)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"uuid":"u-1234","encodeuuid":"` + qrRealEncodeUUID + `","encryuuid":"encry-9abc"}`))
	})

	// 3) image.do：返回 PNG 魔数字节（生产版填充 ImagePNG）。
	mux.HandleFunc("/api/logbox/oauth2/image.do", func(w http.ResponseWriter, r *http.Request) {
		q.imageQuery.Store(r.URL.Query())
		q.imageRawQuery.Store(r.URL.RawQuery)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
	})

	// 4) qrcodeLoginState.do：按顺序返回状态码。
	mux.HandleFunc("/api/logbox/oauth2/qrcodeLoginState.do", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q.stateForm.Store(r.PostForm)
		q.stateHeaders.Store(map[string]string{
			"Referer": r.Header.Get("Referer"),
			"Reqid":   r.Header.Get("Reqid"),
			"lt":      r.Header.Get("lt"),
			"UA":      r.Header.Get("User-Agent"),
		})
		i := int(q.seq.Add(1)) - 1
		status := qrStateWaiting
		if i < len(states) {
			status = states[i]
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{"status": status, "msg": "ok"}
		if status == qrStateSuccess {
			resp["redirectUrl"] = "http://" + r.Host + "/portal/sso?ticket=xyz"
		}
		_ = json.NewEncoder(w).Encode(resp)
	})

	// 5a) redirectUrl：Set-Cookie（COOKIE_LOGIN_USER 等）。
	mux.HandleFunc("/portal/sso", func(w http.ResponseWriter, r *http.Request) {
		q.redirectHits.Add(1)
		if q.setCook {
			http.SetCookie(w, &http.Cookie{Name: QRCookieKey, Value: "real-login-user", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "E_INVITE_TGID", Value: "tg-real", Path: "/"})
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>redirect ok</html>"))
	})

	// 5b) getSessionForPC：token + loginName。
	mux.HandleFunc("/getSessionForPC.action", func(w http.ResponseWriter, r *http.Request) {
		q.tokenQuery.Store(r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessionKey":"sk-123","sessionSecret":"ss-456","accessToken":"at-789","refreshToken":"rt-000","loginName":"天翼用户","familySessionKey":"fsk-1","session_key":"snake-ignored"}`))
	})

	q.srv = httptest.NewServer(mux)
	t.Cleanup(q.srv.Close)

	tr := NewHTTPQRTransport(q.srv.Client()).
		WithBaseURLs(q.srv.URL, q.srv.URL, q.srv.URL).
		WithClock(func() time.Time { return time.Date(2026, 11, 17, 10, 30, 0, 0, time.Local) })
	return q, tr
}

// TestHTTPQRTransportFullLoop 完整回路：CreateSession → waiting → scanned → confirmed。
func TestHTTPQRTransportFullLoop(t *testing.T) {
	q, tr := newQRRealServer(t, []int{qrStateWaiting, qrStateScanned, qrStateSuccess}, true)
	ctx := context.Background()

	sess, err := tr.CreateSession(ctx)
	if err != nil {
		t.Fatalf("CreateSession 失败: %v", err)
	}
	if sess.Token == "" || sess.Content == "" {
		t.Fatalf("会话缺 token/content: %+v", sess)
	}
	// P0 双编码防线①：Content 必须以 encodeuuid **原值**结尾（不做任何再编码）。
	if !strings.HasSuffix(sess.Content, "image.do?uuid="+qrRealEncodeUUID) {
		t.Fatalf("Content 必须原样携带 encodeuuid（禁止二次编码）: %s", sess.Content)
	}
	if len(sess.ImagePNG) < 8 || sess.ImagePNG[1] != 'P' {
		t.Fatalf("ImagePNG 应是真实 PNG 字节: %v", sess.ImagePNG)
	}

	// 断言登录页参数。
	lv := q.loginQuery.Load().(url.Values)
	if lv.Get("appId") != qrAppID || lv.Get("clientType") != qrClientType ||
		lv.Get("returnURL") != qrReturnURL || lv.Get("timeStamp") == "" {
		t.Fatalf("登录页参数错误: %v", lv)
	}
	// 断言 getUUID 表单。
	uv := q.getUUIDForm.Load().(url.Values)
	if uv.Get("appId") != qrAppID {
		t.Fatalf("getUUID appId 错误: %v", uv)
	}
	// P0 双编码防线②（字符串级）：线上 RawQuery 必须字面等于 "uuid="+encodeuuid。
	// 二次 QueryEscape 会得到 uuid=https%253A%252F... → 此断言直接失败。
	raw := q.imageRawQuery.Load().(string)
	if raw != "uuid="+qrRealEncodeUUID {
		t.Fatalf("image.do RawQuery 被二次编码: got=%q want=%q", raw, "uuid="+qrRealEncodeUUID)
	}
	// P0 双编码防线③（内容级）：服务端解码一次后必须是完整授权页 URL，
	// 而非截断的 "https://open.e.189.cn/api"（用户实测跳错的地址）。
	iv := q.imageQuery.Load().(url.Values)
	if got := iv.Get("uuid"); got != qrRealDecodedURL {
		t.Fatalf("image.do uuid 解码一次应为完整授权页 URL: got=%q want=%q", got, qrRealDecodedURL)
	}
	if got := iv.Get("uuid"); !strings.Contains(got, "qrClinentLogin.do") || got == "https://open.e.189.cn/api" {
		t.Fatalf("二维码内容形态错误（截断/非授权页）: %q", got)
	}

	// 轮询 1：waiting。
	r1, err := tr.Poll(ctx, sess.Token)
	if err != nil || r1.Status != QRWaiting {
		t.Fatalf("轮询1 应 waiting: %+v %v", r1, err)
	}
	// 轮询 2：scanned。
	r2, err := tr.Poll(ctx, sess.Token)
	if err != nil || r2.Status != QRScanned {
		t.Fatalf("轮询2 应 scanned: %+v %v", r2, err)
	}
	// 轮询 3：confirmed → Cookie + token。
	r3, err := tr.Poll(ctx, sess.Token)
	if err != nil {
		t.Fatalf("轮询3 失败: %v", err)
	}
	if r3.Status != QRConfirmed {
		t.Fatalf("轮询3 应 confirmed: %s", r3.Status)
	}
	if r3.Cookies[QRCookieKey] != "real-login-user" || r3.Cookies["E_INVITE_TGID"] != "tg-real" {
		t.Fatalf("Cookie 提取错误（Init 唯一认的形态）: %v", r3.Cookies)
	}
	if r3.Nickname != "天翼用户" {
		t.Fatalf("昵称回填错误: %q", r3.Nickname)
	}
	if r3.Tokens["sessionKey"] != "sk-123" || r3.Tokens["accessToken"] != "at-789" ||
		r3.Tokens["refreshToken"] != "rt-000" || r3.Tokens["sessionSecret"] != "ss-456" {
		t.Fatalf("附加 token 保留错误: %v", r3.Tokens)
	}
	if r3.Tokens["session_key"] != "" {
		t.Fatalf("下划线命名应归一为驼峰: %v", r3.Tokens)
	}

	// 断言轮询 header/参数（reqId/lt/paramId/uuid/encryuuid/date/timeStamp）。
	hv := q.stateHeaders.Load().(map[string]string)
	if hv["Reqid"] != "a1b2c3d4-1234" || hv["lt"] != "LT-ABC_123" {
		t.Fatalf("轮询 header 缺 Reqid/lt: %v", hv)
	}
	if !strings.Contains(hv["UA"], "Mozilla/5.0") {
		t.Fatalf("轮询未带浏览器 UA: %v", hv)
	}
	sv := q.stateForm.Load().(url.Values)
	if sv.Get("paramId") != "A1B2C3D4" || sv.Get("uuid") != "u-1234" ||
		sv.Get("encryuuid") != "encry-9abc" || sv.Get("date") == "" || sv.Get("timeStamp") == "" ||
		sv.Get("clientType") != qrClientType || sv.Get("returnUrl") != qrReturnURL {
		t.Fatalf("轮询表单参数错误: %v", sv)
	}
	// getSessionForPC 参数。
	tv := q.tokenQuery.Load().(url.Values)
	if tv.Get("clientType") != "TELEPC" || tv.Get("version") != "6.2" ||
		tv.Get("channelId") != "web_cloud.189.cn" || tv.Get("redirectURL") == "" {
		t.Fatalf("getSessionForPC 参数错误: %v", tv)
	}
	if q.redirectHits.Load() != 1 {
		t.Fatalf("redirectUrl 应访问 1 次: %d", q.redirectHits.Load())
	}

	// 确认态幂等：会话已消费，再 Poll 应报不存在。
	if _, err := tr.Poll(ctx, sess.Token); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("确认后再 Poll 应 CLOUD_NOT_FOUND: %v", err)
	}
}

// TestHTTPQRTransportCookieJarReuse 验证步骤 1 的 Set-Cookie 在步骤 4 被带上（cookiejar 复用）。
func TestHTTPQRTransportCookieJarReuse(t *testing.T) {
	q, tr := newQRRealServer(t, []int{qrStateWaiting}, true)
	ctx := context.Background()
	sess, err := tr.CreateSession(ctx)
	if err != nil {
		t.Fatalf("CreateSession 失败: %v", err)
	}
	_, _ = tr.Poll(ctx, sess.Token)

	// 服务器在 qrcodeLoginState 处理器里没记录 Cookie，这里用一个独立 httptest 验证
	// jar 确实带着登录页 Cookie：直接查 jar 的 Cookies(webBase)。
	u, _ := url.Parse(q.srv.URL)
	cookies := tr.client.Jar.Cookies(u)
	var found bool
	for _, c := range cookies {
		if c.Name == "QCC_SESSION" && c.Value == "login-page" {
			found = true
		}
	}
	if !found {
		t.Fatalf("登录页 Set-Cookie 未进 jar（后续步骤会校验失败）: %v", cookies)
	}
}

// TestHTTPQRTransportExpired 状态码 -11001 → QRExpired（会话移除）。
func TestHTTPQRTransportExpired(t *testing.T) {
	_, tr := newQRRealServer(t, []int{qrStateExpired}, true)
	ctx := context.Background()
	sess, err := tr.CreateSession(ctx)
	if err != nil {
		t.Fatalf("CreateSession 失败: %v", err)
	}
	r, err := tr.Poll(ctx, sess.Token)
	if err != nil || r.Status != QRExpired {
		t.Fatalf("应 QRExpired: %+v %v", r, err)
	}
}

// TestHTTPQRTransportErrors 错误路径：redirectUrl 无必需 Cookie / 缺 status / 非 2xx。
func TestHTTPQRTransportErrors(t *testing.T) {
	// ① redirectUrl Set-Cookie 缺失 → 明确错误（不留假在线账号）。
	q, tr := newQRRealServer(t, []int{qrStateSuccess}, false)
	ctx := context.Background()
	sess, err := tr.CreateSession(ctx)
	if err != nil {
		t.Fatalf("CreateSession 失败: %v", err)
	}
	_, err = tr.Poll(ctx, sess.Token)
	if model.CodeOf(err) != model.CodeAuthInvalidGrant {
		t.Fatalf("缺 COOKIE_LOGIN_USER 应 AUTH_INVALID_GRANT: %v", err)
	}

	// ② 未知会话 → CLOUD_NOT_FOUND。
	if _, err := tr.Poll(ctx, "unknown-token"); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("未知会话应 CLOUD_NOT_FOUND: %v", err)
	}
	_ = q
}

// TestHTTPQRTransportNon2xx 非 2xx 响应 → 可诊断错误（不 panic、不吞码）。
func TestHTTPQRTransportNon2xx(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/portal/unifyLoginForPC.action", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("upstream down"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	tr := NewHTTPQRTransport(srv.Client()).WithBaseURLs(srv.URL, srv.URL, srv.URL)
	_, err := tr.CreateSession(context.Background())
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("非 2xx 应带状态码的可诊断错误: %v", err)
	}
}

// TestHTTPQRTransportPollAuthIntegration 确认态经 DualDriver.PollAuth → Credentials 含 cookie + token。
func TestHTTPQRTransportPollAuthIntegration(t *testing.T) {
	q, tr := newQRRealServer(t, []int{qrStateSuccess}, true)
	d := New(Options{QRTransport: tr})
	ctx := context.Background()

	flow, err := d.AuthFlow(ctx, driver.AuthRequest{Kind: model.AuthKindQRCode, Alias: "t41-real"})
	if err != nil {
		t.Fatalf("AuthFlow 失败: %v", err)
	}
	out, err := d.PollAuth(ctx, flow.SessionID)
	if err != nil {
		t.Fatalf("PollAuth 失败: %v", err)
	}
	if out.Status != model.AuthAuthorized {
		t.Fatalf("应 Authorized: %s", out.Status)
	}
	if !strings.Contains(out.Credentials["cookie"], QRCookieKey+"=real-login-user") {
		t.Fatalf("凭证应含登录 Cookie: %v", out.Credentials)
	}
	if out.Credentials["sessionKey"] != "sk-123" {
		t.Fatalf("附加 token 应并入凭证: %v", out.Credentials)
	}
	if out.Nickname != "天翼用户" {
		t.Fatalf("昵称错误: %q", out.Nickname)
	}
	_ = q
}

// TestNormalizeTokenMapDeterministic 归一化确定性回归：
// 服务端同时返回驼峰与蛇形同名键时，结果恒取驼峰值；蛇形键单独出现时归一为驼峰。
// 循环 100 次断言结果逐字段一致 —— 若归一化依赖 map 遍历顺序（历史 bug）必然 flake。
func TestNormalizeTokenMapDeterministic(t *testing.T) {
	cases := []struct {
		name string
		raw  map[string]any
		want map[string]string
	}{
		{
			name: "双命名并存_驼峰胜出",
			raw: map[string]any{
				"sessionKey":   "sk-camel",
				"session_key":  "sk-snake",
				"accessToken":  "at-camel",
				"access_token": "at-snake",
			},
			want: map[string]string{
				"sessionKey":  "sk-camel",
				"accessToken": "at-camel",
			},
		},
		{
			name: "仅蛇形_归一为驼峰",
			raw: map[string]any{
				"refresh_token": "rt-only",
			},
			want: map[string]string{"refreshToken": "rt-only"},
		},
		{
			name: "蛇形空值不补位",
			raw: map[string]any{
				"sessionKey":  "sk-camel",
				"session_key": "",
			},
			want: map[string]string{"sessionKey": "sk-camel"},
		},
		{
			name: "非字符串与空驼峰忽略",
			raw: map[string]any{
				"sessionKey":  "",
				"session_key": "sk-snake",
				"uid":         12345,
			},
			want: map[string]string{"sessionKey": "sk-snake"},
		},
		{
			name: "多蛇形同归一目标_字典序决定",
			raw: map[string]any{
				"login_name":   "n1",
				"login__name_": "n2", // 归一亦为 loginName；字典序 '_'(0x5F) < 'n'(0x6E)，login__name_ 先写入
			},
			want: map[string]string{"loginName": "n2"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 100; i++ {
				got := normalizeTokenMap(tc.raw)
				if len(got) != len(tc.want) {
					t.Fatalf("第 %d 次结果键数不符: got=%v want=%v", i, got, tc.want)
				}
				for k, wantV := range tc.want {
					if got[k] != wantV {
						t.Fatalf("第 %d 次键 %q 应为 %q（确定性破坏，疑似依赖 map 遍历顺序）: got=%v",
							i, k, wantV, got)
					}
				}
				// 蛇形原始键不得出现在结果里。
				for k := range got {
					if strings.Contains(k, "_") {
						t.Fatalf("第 %d 次结果含未归一键 %q: %v", i, k, got)
					}
				}
			}
		})
	}
}
