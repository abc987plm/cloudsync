// SPDX-License-Identifier: AGPL-3.0-or-later
// qrhttp.go —— 天翼云盘扫码的生产 HTTP 传输层（真实 open.e.189.cn API）。
//
// 与 snapshot.go（合成回放）的关键区别：本文件打真实 5 端点回路：
//
//  1. GET  WEB/api/portal/unifyLoginForPC.action  → HTML 提取 lt/paramId/reqId（Set-Cookie）
//  2. POST AUTH/api/logbox/oauth2/getUUID.do      → {uuid, encodeuuid, encryuuid}
//  3. GET  AUTH/api/logbox/oauth2/image.do?uuid=…  → 二维码 PNG 字节（同时 URL 作 Content 兜底）
//  4. POST AUTH/api/logbox/oauth2/qrcodeLoginState.do → {status, redirectUrl?}
//  5. GET  redirectUrl（Set-Cookie → COOKIE_LOGIN_USER）
//     + POST API/getSessionForPC.action → sessionKey/accessToken 等附加 token
//
// 凭证形态的关键裁决（面向 vendored alist 189/189pc 的实际消费面）：
//   - alist 189 的 Addition = {username, password, cookie}，用 cookie 自己换 sessionKey；
//     189pc 的 Addition 只有 username/password。**两者都不直接消费 getSessionForPC 的 token**。
//   - 因此 confirmed 必须经步骤 5 的 redirectUrl 让服务端 Set-Cookie，从 cookiejar 导出
//     Cookie map（含必需的 COOKIE_LOGIN_USER）——这是 Init 唯一认的形态；
//     getSessionForPC 的 token 放进 QRPollResult.Tokens 作为附加凭证保留（供未来 token 面），
//     不覆盖 cookie，也不会让「只拿 token 却发现 Init 不认」的坑重演。
//
// 测试：全部端点可注入 baseURL + *http.Client（httptest），不发真实网络请求。
package alist189dual

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// 真实天翼端点的生产常量（open.e.189.cn / cloud.189.cn / api.cloud.189.cn）。
const (
	qrWebBase    = "https://cloud.189.cn"
	qrAuthBase   = "https://open.e.189.cn"
	qrApiBase    = "https://api.cloud.189.cn"
	qrAppID      = "8025431004"
	qrClientType = "10020"
	qrReturnURL  = "https://m.cloud.189.cn/zhuanti/2020/loginErrorPc/index.html"

	// qrBrowserUA 是真实浏览器 UA（天翼风控会拦 Go 默认 UA）。
	qrBrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

	// qrMaxPNG 是二维码图片响应体上限（防止异常响应把内存吃爆）。
	qrMaxPNG = 1 << 20 // 1MB
)

// qrcodeLoginState 的真实状态码（team-lead 已从公开实现核实）。
const (
	qrStateSuccess = 0      // 成功（带 redirectUrl）
	qrStateWaiting = -106   // 等待扫描
	qrStateScanned = -11002 // 已扫描待确认
	qrStateExpired = -11001 // 已过期
)

// 登录页 HTML 中提取轮询必需参数的三条正则（宽松空白，兼容天翼页面改版空格）。
var (
	reQRlt      = regexp.MustCompile(`lt\s*=\s*"([a-zA-Z0-9_\-]+)"`)
	reQRParamID = regexp.MustCompile(`paramId\s*=\s*"([A-Fa-f0-9]+)"`)
	reQRReqID   = regexp.MustCompile(`reqId\s*=\s*"([a-fA-F0-9\-]+)"`)
)

// HTTPQRTransport 是 QRTransport 的生产实现（真实 HTTP 端点 + cookiejar 复用）。
//
// 同一实例的多次 CreateSession 共享一个 cookiejar（步骤 1 的 Set-Cookie 供步骤 4 校验），
// 会话 token → qrHTTPSession 的映射受 mu 保护（HTTP 并发 Poll 安全）。
type HTTPQRTransport struct {
	client     *http.Client
	webBase    string
	authBase   string
	apiBase    string
	now        func() time.Time
	ttl        time.Duration
	appID      string
	clientType string
	returnURL  string

	mu       sync.Mutex
	sessions map[string]*qrHTTPSession
}

// qrHTTPSession 是一次扫码会话的轮询上下文（CreateSession 生成，Poll 消费）。
type qrHTTPSession struct {
	uuid       string
	encodeUUID string
	encryUUID  string
	lt         string
	paramID    string
	reqID      string
	imageURL   string
	createdAt  time.Time
	consumed   bool // confirmed 后幂等（避免重复换 cookie）
}

// NewHTTPQRTransport 构造生产传输层。
//
// client 可注入 httptest.Server.Client()；nil 时用默认 client + 自带 cookiejar。
// 若注入的 client.Jar 为 nil，本方法会补一个 cookiejar（步骤 1/5 必须复用同一 jar）。
func NewHTTPQRTransport(client *http.Client) *HTTPQRTransport {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	if client.Jar == nil {
		jar, _ := cookiejar.New(nil) // cookiejar.New 对 nil options 永不返回 error
		client.Jar = jar
	}
	return &HTTPQRTransport{
		client:     client,
		webBase:    qrWebBase,
		authBase:   qrAuthBase,
		apiBase:    qrApiBase,
		now:        time.Now,
		ttl:        QRSessionTimeout,
		appID:      qrAppID,
		clientType: qrClientType,
		returnURL:  qrReturnURL,
		sessions:   make(map[string]*qrHTTPSession, 4),
	}
}

// WithBaseURLs 覆盖三个 base URL（httptest 用；传空串保留默认）。
func (t *HTTPQRTransport) WithBaseURLs(web, auth, api string) *HTTPQRTransport {
	if web != "" {
		t.webBase = strings.TrimRight(web, "/")
	}
	if auth != "" {
		t.authBase = strings.TrimRight(auth, "/")
	}
	if api != "" {
		t.apiBase = strings.TrimRight(api, "/")
	}
	return t
}

// WithClock 注入时钟（TTL 与轮询 date/timeStamp 断言用）。
func (t *HTTPQRTransport) WithClock(now func() time.Time) *HTTPQRTransport {
	if now != nil {
		t.now = now
	}
	return t
}

// CreateSession 走步骤 1+2+3：登录页取参 → getUUID → image.do。
func (t *HTTPQRTransport) CreateSession(ctx context.Context) (*QRSession, error) {
	// 1) 登录页：提取 lt/paramId/reqId（同时让客户端收下初始 Cookie）。
	ts := strconv.FormatInt(t.now().UnixMilli(), 10)
	loginURL := t.webBase + "/api/portal/unifyLoginForPC.action?" + encodeValues(url.Values{
		"appId":      {t.appID},
		"clientType": {t.clientType},
		"returnURL":  {t.returnURL},
		"timeStamp":  {ts},
	})
	html, err := t.doRead(ctx, http.MethodGet, loginURL, nil, nil, "unifyLogin")
	if err != nil {
		return nil, err
	}
	lt := matchGroup(reQRlt, string(html))
	paramID := matchGroup(reQRParamID, string(html))
	reqID := matchGroup(reQRReqID, string(html))
	if lt == "" || paramID == "" || reqID == "" {
		return nil, model.E(model.CodeCloudBusinessUnmapped,
			"登录页缺少轮询参数 lt/paramId/reqId（lt=%q paramId=%q reqId=%q），天翼页面可能已改版",
			lt, paramID, reqID)
	}

	// 2) getUUID：拿 uuid/encodeuuid/encryuuid。
	uuidBody, err := t.doRead(ctx, http.MethodPost, t.authBase+"/api/logbox/oauth2/getUUID.do",
		url.Values{"appId": {t.appID}}, map[string]string{
			"Content-Type": "application/x-www-form-urlencoded",
		}, "getUUID")
	if err != nil {
		return nil, err
	}
	var uuidResp struct {
		UUID       string `json:"uuid"`
		EncodeUUID string `json:"encodeuuid"`
		EncryUUID  string `json:"encryuuid"`
	}
	if err := json.Unmarshal(uuidBody, &uuidResp); err != nil {
		return nil, model.Wrap(model.CodeCloudBusinessUnmapped, err, "getUUID 响应不是合法 JSON")
	}
	if uuidResp.UUID == "" || uuidResp.EncodeUUID == "" {
		return nil, model.E(model.CodeCloudBusinessUnmapped, "getUUID 响应缺 uuid/encodeuuid")
	}

	// 3) image.do：图片字节填充 ImagePNG（UI 走 data URI，避免外链被拦）；
	//    Content 保留图片 URL 作为「打不开时手动打开」兜底。
	//
	// 关键（P0 修复，2026-11-18）：getUUID.do 返回的 encodeuuid **本身已是
	// URL 编码过的字符串**（形如 https%3A%2F%2Fopen.e.189.cn%2Fapi%2F...），
	// 它就是 image.do 的合法 query 值，必须原样拼接。二次 QueryEscape 会让
	// 服务端解出的内容残缺，二维码被渲染成截断的 "https://open.e.189.cn/api"，
	// 用户扫码后跳错页面（gozxing 解码实证）。禁止对 encodeuuid 再做任何编码。
	imageURL := t.authBase + "/api/logbox/oauth2/image.do?uuid=" + uuidResp.EncodeUUID
	png, pngErr := t.doRead(ctx, http.MethodGet, imageURL, nil, nil, "image")
	if pngErr != nil || len(png) == 0 {
		// 图片 GET 失败不致命：Content 仍是图片 URL，UI 可回退外链。
		png = nil
	}

	sess := &qrHTTPSession{
		uuid: uuidResp.UUID, encodeUUID: uuidResp.EncodeUUID, encryUUID: uuidResp.EncryUUID,
		lt: lt, paramID: paramID, reqID: reqID, imageURL: imageURL, createdAt: t.now(),
	}
	t.mu.Lock()
	t.sessions[uuidResp.UUID] = sess
	t.mu.Unlock()

	return &QRSession{
		Token:     uuidResp.UUID,
		ImagePNG:  png,
		Content:   imageURL,
		ExpiresAt: t.now().Add(t.ttl),
	}, nil
}

// Poll 走步骤 4（+成功时步骤 5）：轮询状态 → confirmed 换 Cookie + token。
func (t *HTTPQRTransport) Poll(ctx context.Context, token string) (*QRPollResult, error) {
	t.mu.Lock()
	sess := t.sessions[token]
	t.mu.Unlock()
	if sess == nil {
		return nil, model.E(model.CodeCloudNotFound, "扫码会话不存在: %s", token)
	}

	// 4) qrcodeLoginState.do：header 带 Reqid/lt，表单带全部会话参数。
	date := t.now().Format("2006-01-02 15:04:05")
	ts := strconv.FormatInt(t.now().UnixMilli(), 10)
	form := url.Values{
		"appId":      {t.appID},
		"clientType": {t.clientType},
		"returnUrl":  {t.returnURL},
		"paramId":    {sess.paramID},
		"uuid":       {sess.uuid},
		"encryuuid":  {sess.encryUUID},
		"date":       {date},
		"timeStamp":  {ts},
	}
	headers := map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Referer":      t.authBase,
		"Reqid":        sess.reqID,
		"lt":           sess.lt,
	}
	stateBody, err := t.doRead(ctx, http.MethodPost,
		t.authBase+"/api/logbox/oauth2/qrcodeLoginState.do", form, headers, "qrcodeLoginState")
	if err != nil {
		return nil, err
	}
	var stateResp struct {
		Status      *int   `json:"status"`
		RedirectURL string `json:"redirectUrl"`
		Msg         string `json:"msg"`
	}
	if err := json.Unmarshal(stateBody, &stateResp); err != nil {
		return nil, model.Wrap(model.CodeCloudBusinessUnmapped, err, "qrcodeLoginState 响应不是合法 JSON")
	}
	if stateResp.Status == nil {
		return nil, model.E(model.CodeCloudBusinessUnmapped,
			"qrcodeLoginState 响应缺 status（msg=%s）", stateResp.Msg)
	}

	switch *stateResp.Status {
	case qrStateWaiting:
		return &QRPollResult{Status: QRWaiting}, nil
	case qrStateScanned:
		return &QRPollResult{Status: QRScanned}, nil
	case qrStateExpired:
		t.dropSession(token)
		return &QRPollResult{Status: QRExpired}, nil
	case qrStateSuccess:
		// 5) 确认态：双路径取凭证（P0 二轮重写，2026-11-18）。
		// 真实天翼流程是 POST getSessionForPC.action 换 sessionKey 并让服务端
		// 经共享 jar 落 Cookie；GET redirectUrl 只在 jar 仍缺登录 Cookie 时回退。
		if stateResp.RedirectURL == "" {
			return nil, model.E(model.CodeCloudBusinessUnmapped,
				"扫码成功但响应缺 redirectUrl（无法取得登录 Cookie）")
		}
		cookies, tokens, cerr := t.confirmLogin(ctx, stateResp.RedirectURL)
		if cerr != nil {
			return nil, cerr
		}

		t.mu.Lock()
		sess.consumed = true
		delete(t.sessions, token) // 确认态幂等：消费一次即从表移除
		t.mu.Unlock()

		return &QRPollResult{
			Status:   QRConfirmed,
			Cookies:  cookies,
			Nickname: tokens["loginName"],
			Tokens:   tokens,
		}, nil
	default:
		return nil, model.E(model.CodeCloudBusinessUnmapped,
			"qrcodeLoginState 未知状态码 %d（msg=%s）", *stateResp.Status, stateResp.Msg)
	}
}

// confirmLogin 确认态取凭证：路径 A（POST getSessionForPC）为主，
// 路径 B（GET redirectUrl）仅在 A 后 jar 仍缺 COOKIE_LOGIN_USER 时回退，
// 合并时 A 优先。任何失败都给出可诊断的错误（脱敏）。
func (t *HTTPQRTransport) confirmLogin(ctx context.Context, redirectURL string) (
	map[string]string, map[string]string, error) {

	// ---- 路径 A（主）：POST api.cloud.189.cn/getSessionForPC.action ----
	// redirectURL 作为 query 参数（原值，经 encodeValues 单次编码）；服务端
	// 除返回 token 外，还会经 Set-Cookie 在共享 jar 落 .189.cn 域 Cookie。
	aStatus, aBody, aErr := t.fetchSessionForPC(ctx, redirectURL)
	tokens := parseSessionTokens(aBody)
	cookiesA := t.cookiesFromJar(redirectURL)

	// ---- 路径 B（回退）：仅当 jar 缺会话 Cookie（SSON/COOKIE_LOGIN_USER 皆无）时 GET redirectUrl ----
	var bErr error
	cookiesB := map[string]string{}
	if _, ok := SessionCookieKey(cookiesA); !ok {
		cookiesB, bErr = t.getRedirectAndExportJar(ctx, redirectURL)
	}

	// 合并：A 优先（同名键取 A）。
	final := make(map[string]string, len(cookiesA)+len(cookiesB))
	for k, v := range cookiesB {
		final[k] = v
	}
	for k, v := range cookiesA {
		final[k] = v
	}

	// ---- 路径 C（预热）：GET /web/main 让服务端按 SSON 补发网页体系 Cookie ----
	// 天翼扫码体系（SSON）与网页体系（COOKIE_LOGIN_USER…）可能不通用；
	// web/main 是官方页面自己必走的入口，服务端会在此按会话补 Set-Cookie。
	// 预热失败不致命（保留已有凭证），成功则以新下发的 Cookie 为准（最权威）。
	var cErr error
	cookiesC := map[string]string{}
	if _, ok := SessionCookieKey(final); ok {
		cookiesC, cErr = t.warmWebSession(ctx)
		for k, v := range cookiesC {
			final[k] = v
		}
	}

	// 诊断日志（INFO；cookie 只记名字，值一律脱敏）。
	sessionKey, hasSession := SessionCookieKey(final)
	slog.Default().Info("qr.confirm",
		"redirect_url", redactURL(redirectURL),
		"path_a_status", aStatus,
		"path_a_err", errStrOf(aErr),
		"path_a_keys", sortedKeys(tokens),
		"path_b_err", errStrOf(bErr),
		"path_c_err", errStrOf(cErr),
		"cookie_names", cookieNames(final),
		"has_session_cookie", hasSession,
		"session_cookie_key", sessionKey,
	)

	if _, ok := SessionCookieKey(final); !ok {
		return nil, tokens, model.E(model.CodeAuthInvalidGrant,
			"扫码已确认但未取得登录会话 Cookie（需要 %s 之一）：redirect_url=%s；路径A=getSessionForPC status=%d body=%q；路径B=%v；jar cookie 名字=%v",
			strings.Join(QRCookieKeys, " 或 "), redactURL(redirectURL), aStatus,
			truncForErr(aBody), errStrOf(bErr), cookieNames(final))
	}
	return final, tokens, nil
}

// fetchSessionForPC 执行路径 A：POST getSessionForPC.action（诊断需要状态码+响应体）。
func (t *HTTPQRTransport) fetchSessionForPC(ctx context.Context, redirectURL string) (int, []byte, error) {
	q := url.Values{
		"redirectURL": {redirectURL},
		"clientType":  {"TELEPC"},
		"version":     {"6.2"},
		"channelId":   {"web_cloud.189.cn"},
		"rand":        {strconv.FormatInt(t.now().UnixMilli(), 10)},
	}
	endpoint := t.apiBase + "/getSessionForPC.action?" + encodeValues(q)
	return t.doFetch(ctx, http.MethodPost, endpoint, map[string]string{
		"User-Agent": qrBrowserUA,
		"Referer":    t.webBase,
	})
}

// parseSessionTokens 解析 getSessionForPC 响应里的 token（JSON 优先，XML 兜底；
// 驼峰/蛇形键均兼容，驼峰优先——见 normalizeTokenMap）。
func parseSessionTokens(body []byte) map[string]string {
	if len(body) == 0 {
		return map[string]string{}
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err == nil {
		if out := normalizeTokenMap(raw); len(out) > 0 {
			return out
		}
	}
	// XML 兜底：<sessionKey>/<accessToken>/<refreshToken>/<loginName>…（扁平结构）。
	var x struct {
		SessionKey    string `xml:"sessionKey"`
		SessionSecret string `xml:"sessionSecret"`
		AccessToken   string `xml:"accessToken"`
		RefreshToken  string `xml:"refreshToken"`
		LoginName     string `xml:"loginName"`
	}
	if err := xml.Unmarshal(body, &x); err == nil {
		out := map[string]string{}
		for k, v := range map[string]string{
			"sessionKey": x.SessionKey, "sessionSecret": x.SessionSecret,
			"accessToken": x.AccessToken, "refreshToken": x.RefreshToken,
			"loginName": x.LoginName,
		} {
			if v != "" {
				out[k] = v
			}
		}
		return out
	}
	return map[string]string{}
}

// normalizeRedirectURL 规范化 redirectUrl：① HTML 实体（&amp;）解码；
// ② 相对路径用 webBase 拼成绝对 URL（否则 http.Client 报 unsupported protocol scheme）。
func (t *HTTPQRTransport) normalizeRedirectURL(raw string) string {
	u := html.UnescapeString(strings.TrimSpace(raw))
	parsed, err := url.Parse(u)
	if err != nil {
		return u
	}
	if parsed.IsAbs() {
		return u
	}
	base, berr := url.Parse(t.webBase)
	if berr != nil {
		return u
	}
	return base.ResolveReference(parsed).String()
}

// getRedirectAndExportJar 执行路径 B：GET redirectUrl（规范化 + 跟重定向），
// 从共享 jar 导出 Cookie。返回 jar 内容不受"是否含登录 Cookie"影响（由调用方裁决）。
func (t *HTTPQRTransport) getRedirectAndExportJar(ctx context.Context, redirectURL string) (map[string]string, error) {
	target := t.normalizeRedirectURL(redirectURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return map[string]string{}, model.Wrap(model.CodeParamInvalid, err,
			"构造 redirectUrl 请求失败（target=%s）", redactURL(target))
	}
	req.Header.Set("User-Agent", qrBrowserUA)
	req.Header.Set("Referer", t.authBase)
	resp, err := t.client.Do(req)
	if err != nil {
		return map[string]string{}, model.Wrap(model.CodeNetReset, err,
			"访问 redirectUrl 失败（target=%s）", redactURL(target))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, qrMaxPNG))
	_ = resp.Body.Close()
	cookies := t.cookiesFromJar(target)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cookies, model.E(model.CodeCloudBusinessUnmapped,
			"redirectUrl 返回 HTTP %d（target=%s）", resp.StatusCode, redactURL(target))
	}
	return cookies, nil
}

// warmWebSession 用当前 jar 会话 GET /web/main（预热网页体系：服务端按会话
// Set-Cookie 补发 COOKIE_LOGIN_USER 等），返回刷新后的 jar Cookie。
// 触发条件：已取得 SSON/COOKIE_LOGIN_USER（有会话才值得预热）。
func (t *HTTPQRTransport) warmWebSession(ctx context.Context) (map[string]string, error) {
	target := t.webBase + "/web/main"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return map[string]string{}, model.Wrap(model.CodeParamInvalid, err, "构造 web/main 预热请求失败")
	}
	req.Header.Set("User-Agent", qrBrowserUA)
	req.Header.Set("Referer", t.webBase+"/")
	resp, err := t.client.Do(req)
	if err != nil {
		return map[string]string{}, model.Wrap(model.CodeNetReset, err, "web/main 预热失败")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, qrMaxPNG))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return t.cookiesFromJar(target), model.E(model.CodeCloudBusinessUnmapped,
			"web/main 预热返回 HTTP %d", resp.StatusCode)
	}
	return t.cookiesFromJar(target), nil
}

// cookiesFromJar 从共享 cookiejar 导出 .189.cn 各域 Cookie（同名后写覆盖）。
func (t *HTTPQRTransport) cookiesFromJar(extraURL string) map[string]string {
	out := map[string]string{}
	jar := t.client.Jar
	if jar == nil {
		return out
	}
	bases := []string{t.webBase, t.authBase, t.apiBase, "https://cloud.189.cn"}
	if extraURL != "" {
		bases = append(bases, extraURL)
	}
	for _, raw := range bases {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		for _, c := range jar.Cookies(u) {
			if c.Value != "" {
				out[c.Name] = c.Value
			}
		}
	}
	return out
}

// doFetch 执行请求并返回（状态码, 响应体, error）。
// 与 doRead 的区别：非 2xx 不短路，body 原样返回供错误诊断（前 200 字符入 message）。
func (t *HTTPQRTransport) doFetch(ctx context.Context, method, endpoint string,
	headers map[string]string) (int, []byte, error) {

	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return 0, nil, model.Wrap(model.CodeParamInvalid, err, "构造请求失败")
	}
	req.Header.Set("User-Agent", qrBrowserUA)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return 0, nil, model.Wrap(model.CodeNetReset, err, "请求 getSessionForPC 失败")
	}
	defer func() { _ = resp.Body.Close() }()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		return resp.StatusCode, body, model.Wrap(model.CodeNetReset, rerr, "读取 getSessionForPC 响应失败")
	}
	return resp.StatusCode, body, nil
}

// dropSession 移除会话（过期/确认）。
func (t *HTTPQRTransport) dropSession(token string) {
	t.mu.Lock()
	delete(t.sessions, token)
	t.mu.Unlock()
}

// doRead 统一 HTTP 执行：带浏览器 UA、ctx、非 2xx 报可诊断错误。
func (t *HTTPQRTransport) doRead(ctx context.Context, method, endpoint string,
	form url.Values, headers map[string]string, op string) ([]byte, error) {

	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, model.Wrap(model.CodeParamInvalid, err, "%s: 构造请求失败", op)
	}
	req.Header.Set("User-Agent", qrBrowserUA)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, model.Wrap(model.CodeNetCanceled, ctx.Err(), "%s: 请求取消", op)
		}
		return nil, model.Wrap(model.CodeNetReset, err, "%s: 网络请求失败", op)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, qrMaxPNG))
	if err != nil {
		return nil, model.Wrap(model.CodeNetReset, err, "%s: 读响应失败", op)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, model.E(model.CodeCloudBusinessUnmapped,
			"%s: HTTP %d（body=%s）", op, resp.StatusCode, truncForErr(raw))
	}
	return raw, nil
}

// ---- 诊断小工具（P0：错误必须可诊断，敏感值一律脱敏）----

// redactURL 脱敏 URL：保留 scheme/host/path，query/fragment 整体隐去。
func redactURL(raw string) string {
	u, err := url.Parse(html.UnescapeString(strings.TrimSpace(raw)))
	if err != nil || u.Host == "" {
		return "(不可解析)"
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return u.Scheme + "://" + u.Host + u.Path + "?…"
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// errStrOf 错误文本（nil 为空串）。
func errStrOf(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// sortedKeys 返回 map 键的稳定排序切片（诊断日志确定性）。
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// cookieNames 返回 Cookie 的**名字**列表（值一律不外泄）。
func cookieNames(cookies map[string]string) []string {
	return sortedKeys(cookies)
}

// ---- 小工具 ----

// encodeValues 稳定编码 url.Values（Go map 遍历无序，测试断言要确定性）。
func encodeValues(v url.Values) string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sortStrings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		for _, val := range v[k] {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(val))
		}
	}
	return strings.Join(parts, "&")
}

// sortStrings 对字符串切片原地升序（避免引入 sort 大表之外的依赖）。
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func matchGroup(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// normalizeTokenMap 把 getSessionForPC 返回的原始键值对归一化为驼峰命名。
// 规则是确定性的，与 map 遍历顺序无关：
//  1. 第一遍写入原样为驼峰（不含下划线）的键；
//  2. 第二遍处理蛇形键：归一化后仅在目标驼峰键不存在时补位，
//     且蛇形键之间按字典序处理 —— 服务端同时返回 sessionKey/session_key
//     两种命名时，结果恒取驼峰值（蛇形永不覆盖已存在的驼峰键）。
func normalizeTokenMap(raw map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok && s != "" && !strings.Contains(k, "_") {
			out[k] = s
		}
	}
	snake := make([]string, 0, len(raw))
	for k := range raw {
		if strings.Contains(k, "_") {
			snake = append(snake, k)
		}
	}
	sortStrings(snake)
	for _, k := range snake {
		s, ok := raw[k].(string)
		if !ok || s == "" {
			continue
		}
		key := normalizeTokenKey(k)
		if _, exists := out[key]; !exists {
			out[key] = s
		}
	}
	return out
}

// normalizeTokenKey 蛇形 → 驼峰归一（session_key → sessionKey；无下划线保持原样）。
func normalizeTokenKey(k string) string {
	parts := strings.Split(k, "_")
	out := parts[0]
	for _, p := range parts[1:] {
		if p != "" {
			out += strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return out
}

func truncForErr(b []byte) string {
	const max = 160
	s := string(b)
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// 编译期断言：生产传输满足编排面。
var _ QRTransport = (*HTTPQRTransport)(nil)
