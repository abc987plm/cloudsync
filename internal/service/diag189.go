// SPDX-License-Identifier: AGPL-3.0-or-later
// diag189.go：天翼云盘（189）凭证深度诊断的**唯一**实现（B 组 T-41 / B6）。
//
// 本文件是把 `cmd/diag189` 里的判据逻辑下沉到服务层的结果：
//
//	cmd/diag189          → 只做 flag 解析 + 打印 + 退出码（薄壳）
//	POST /accounts/{id}/diagnose → 只做参数与错误码映射（薄壳）
//
// 两者调用**同一组函数**，所以「CLI 说 Cookie 可用、UI 说失效」这类自相矛盾
// 从此不可能发生（以前是两套判据各自演化）。
//
// 判据（P0 四/五/八轮实证，勿随手"简化"）：
//
//	cookie 模式：
//	  1. GET /web/main                    主判据（200 且无登录页特征 = 网页会话有效）
//	  2. GET /api/portal/getUserSizeInfo  验证 API 可用性（能区分「网页可访问但
//	     API 被登录 IP 绑定拒绝」与「完全未登录」）
//	  3. GET /api/portal/loginUrl.action  仅参考（现版本无论是否登录都 302 登录页，
//	     所以它**不参与**结论）
//	token 模式（扫码产出的 PC API 通道）：
//	  1. GET /getUserInfo.action          HMAC 签名后探测
//	  2. GET /listFiles.action            同上（能区分「会话有效但 listFiles 被拒」）
//
// 安全口径：凭证只出现在**请求头**里，报告里只留 cookie 的**名字**与取值长度；
// 响应体（可能被云端回显部分会话信息）按 rune 截断，且只保留在失败的探针上。
package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// 结论三态（契约 `verdict` 枚举；与 CLI 退出码一一对应）。
const (
	// DiagVerdictOK 凭证完全可用。
	DiagVerdictOK = "ok"
	// DiagVerdictPartial 部分可用（典型：网页可访问但 API 被 IP 绑定拒绝）。
	DiagVerdictPartial = "partial"
	// DiagVerdictInvalid 凭证无效或已过期。
	DiagVerdictInvalid = "invalid"
)

// 探测模式。
const (
	diagModeCookie = "cookie"
	diagModeToken  = "token"
)

// CLI 退出码（与旧 cmd/diag189 完全一致，避免用户脚本失效）。
const (
	DiagExitOK      = 0
	DiagExitPartial = 1
	DiagExitBadArgs = 2
	DiagExitInvalid = 3
)

const (
	// diagDefaultTimeout 是单次探测的默认 HTTP 超时（旧 CLI 的 -timeout 默认值）。
	diagDefaultTimeout = 20 * time.Second
	// diagMaxTimeout 是超时上限：诊断是同步请求，不能让 HTTP 请求挂 10 分钟。
	diagMaxTimeout = 30 * time.Second
	// diagBodyLimit 是读取响应体的上限（诊断只判特征串，不需要全文）。
	diagBodyLimit = 4096
	// diagDetailRunes 是报告里回显响应体的 rune 上限。
	diagDetailRunes = 200
	// diagUA 与浏览器一致（189 对陌生 UA 会直接给登录页，导致误判）。
	diagUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// 189pc PC API 通道常量（与 189pc 驱动实现保持一致）。
const (
	pcAPIBase  = "https://api.cloud.189.cn"
	pcClientTy = "TELEPC"
	pcVersion  = "6.2"
	pcChannel  = "web_cloud.189.cn"
)

// Diag189Endpoints 是探针目标地址（默认生产地址；测试注入 httptest 地址）。
//
// 做成显式字段而不是包级 var：包级可变全局会让并发测试互相串地址，
// 而诊断本身是要在并发请求下安全的。
type Diag189Endpoints struct {
	// WebMain 是登录态主判据。
	WebMain string
	// APIProbe 是 API 可用性判据（会触发天翼登录 IP 校验）。
	APIProbe string
	// LoginRef 仅作参考输出（不参与结论）。
	LoginRef string
	// PCAPIBase 是 token 模式的 API 根。
	PCAPIBase string
}

// DefaultDiag189Endpoints 返回生产环境的 189 端点。
func DefaultDiag189Endpoints() Diag189Endpoints {
	return Diag189Endpoints{
		WebMain:   "https://cloud.189.cn/web/main",
		APIProbe:  "https://cloud.189.cn/api/portal/getUserSizeInfo.action",
		LoginRef:  "https://cloud.189.cn/api/portal/loginUrl.action?redirectURL=https%3A%2F%2Fcloud.189.cn%2Fmain.action",
		PCAPIBase: pcAPIBase,
	}
}

// Diag189Config 是一次诊断的注入面（零值 = 生产默认）。
type Diag189Config struct {
	// Endpoints 是探针地址；零值字段按 DefaultDiag189Endpoints 补齐。
	Endpoints Diag189Endpoints
	// Timeout 是单次 HTTP 超时（0 = diagDefaultTimeout，> diagMaxTimeout 会被夹住）。
	Timeout time.Duration
	// HTTPClient 覆盖默认客户端（测试用；非 nil 时 Timeout 仍会被套上）。
	HTTPClient *http.Client
}

// withDefaults 补齐零值字段（不改动接收者）。
func (c Diag189Config) withDefaults() Diag189Config {
	def := DefaultDiag189Endpoints()
	if c.Endpoints.WebMain == "" {
		c.Endpoints.WebMain = def.WebMain
	}
	if c.Endpoints.APIProbe == "" {
		c.Endpoints.APIProbe = def.APIProbe
	}
	if c.Endpoints.LoginRef == "" {
		c.Endpoints.LoginRef = def.LoginRef
	}
	if c.Endpoints.PCAPIBase == "" {
		c.Endpoints.PCAPIBase = def.PCAPIBase
	}
	if c.Timeout <= 0 {
		c.Timeout = diagDefaultTimeout
	}
	if c.Timeout > diagMaxTimeout {
		c.Timeout = diagMaxTimeout
	}
	return c
}

// DiagCheck 是单项探针结果。
type DiagCheck struct {
	// Name 是探针标识（web_main / api_get_user_size_info / pc_get_user_info …）。
	Name string `json:"name"`
	// OK 表示该探针通过。
	OK bool `json:"ok"`
	// HTTPStatus 是本次响应的状态码（0 = 请求本身失败，看 Detail）。
	HTTPStatus int `json:"httpStatus"`
	// Reference 为 true 表示该探针**不参与**结论（如 loginUrl.action）。
	Reference bool `json:"reference,omitempty"`
	// Detail 是失败时的可读线索（响应体截断；绝不含请求凭证）。
	Detail string `json:"detail,omitempty"`
}

// DiagReport 是一次诊断的完整结论（API 与 CLI 共用）。
type DiagReport struct {
	// Mode 是本次使用的探测模式（cookie / token）。
	Mode string `json:"mode"`
	// Verdict 是三态结论（ok / partial / invalid）。
	Verdict string `json:"verdict"`
	// Message 是给人看的结论句（含下一步动作）。
	Message string `json:"message"`
	// Checks 是逐项探针结果（顺序即执行顺序）。
	Checks []DiagCheck `json:"checks"`
	// IPBound 表示 API 被登录 IP 绑定拒绝（最常见的"看起来失效"）。
	IPBound bool `json:"ipBound,omitempty"`
	// CurIP / CookiesIP 是 IP 绑定时的两个 IP（脱敏由调用方决定是否展示）。
	CurIP     string `json:"curIp,omitempty"`
	CookiesIP string `json:"cookiesIp,omitempty"`
	// CredentialNames 是本次使用的凭证**键名**（值永不出现）。
	CredentialNames []string `json:"credentialNames,omitempty"`
	// ElapsedMs 是总耗时。
	ElapsedMs int64 `json:"elapsedMs"`
}

// ExitCode 把结论折成 CLI 退出码（与旧 cmd/diag189 一致）。
func (r *DiagReport) ExitCode() int {
	if r == nil {
		return DiagExitBadArgs
	}
	switch r.Verdict {
	case DiagVerdictOK:
		return DiagExitOK
	case DiagVerdictPartial:
		return DiagExitPartial
	default:
		return DiagExitInvalid
	}
}

// ---- cookie 模式 ----

// Probe189Cookie 用 Cookie 串做三探针诊断（无状态，CLI 与 API 共用）。
//
// cookieRaw 形如 "SSON=xxx; GUID=yyy"，值可能是 URL 编码态（与生产
// SerializeCookieString 配对）。解析失败的片段被丢弃并计入报告。
func Probe189Cookie(ctx context.Context, cfg Diag189Config, cookieRaw string) *DiagReport {
	start := time.Now()
	cfg = cfg.withDefaults()
	cookies := parse189CookieString(cookieRaw)
	rep := &DiagReport{Mode: diagModeCookie, Checks: make([]DiagCheck, 0, 3)}
	for _, c := range cookies {
		rep.CredentialNames = append(rep.CredentialNames, c.Name)
	}
	if len(cookies) == 0 {
		rep.Verdict = DiagVerdictInvalid
		rep.Message = "Cookie 串为空或格式不可识别（应为 \"k=v; k2=v2\"）"
		rep.ElapsedMs = time.Since(start).Milliseconds()
		return rep
	}

	client := new189DiagClient(cfg, cookies)

	// ---- 探针 1：/web/main（登录态主判据）----
	webMarkers := []string{"unifyAccountLogin", "loginErrorPc", "_uxt"}
	webStatus, webFinalURL, webBody, webErr := diagGet(ctx, client, cfg.Endpoints.WebMain, "https://cloud.189.cn/")
	webHits := containsAnyMarker(webBody, webMarkers)
	webOK := webErr == nil && webStatus == http.StatusOK && !webHits
	webCheck := DiagCheck{Name: "web_main", OK: webOK, HTTPStatus: webStatus}
	if webErr != nil {
		webCheck.Detail = "请求失败: " + webErr.Error()
	} else {
		webCheck.Detail = "最终URL=" + webFinalURL + " 登录页特征=" + boolWord(webHits)
		if !webOK {
			webCheck.Detail += " 首段=" + truncRunes189(webBody, diagDetailRunes)
		}
	}
	rep.Checks = append(rep.Checks, webCheck)

	// ---- 探针 2：getUserSizeInfo.action（API 可用性 / IP 绑定）----
	apiStatus, _, apiBody, apiErr := diagGet(ctx, client, cfg.Endpoints.APIProbe, "https://cloud.189.cn/")
	apiOK := apiErr == nil && apiStatus == http.StatusOK &&
		strings.Contains(apiBody, "sizeInfo") && !strings.Contains(apiBody, "InvalidSessionKey")
	if apiErr == nil && strings.Contains(apiBody, "check ip error") {
		rep.IPBound = true
		rep.CurIP = extractKV189(apiBody, "curIp")
		rep.CookiesIP = extractKV189(apiBody, "cookiesIp")
	}
	apiCheck := DiagCheck{Name: "api_get_user_size_info", OK: apiOK, HTTPStatus: apiStatus}
	if apiErr != nil {
		apiCheck.Detail = "请求失败: " + apiErr.Error()
	} else if !apiOK {
		apiCheck.Detail = "首段=" + truncRunes189(apiBody, diagDetailRunes)
	}
	rep.Checks = append(rep.Checks, apiCheck)

	// ---- 探针 3：loginUrl.action（仅参考，不参与结论）----
	refStatus, refFinalURL, _, refErr := diagGet(ctx, client, cfg.Endpoints.LoginRef, "https://cloud.189.cn/")
	refCheck := DiagCheck{Name: "login_url_reference", Reference: true, HTTPStatus: refStatus,
		OK: refErr == nil && (refStatus == http.StatusOK || refStatus == http.StatusFound)}
	if refErr != nil {
		refCheck.Detail = "请求失败（不影响结论）: " + refErr.Error()
	} else {
		refCheck.Detail = "最终URL=" + refFinalURL + "（现版本无论是否登录都跳登录页，仅作对照）"
	}
	rep.Checks = append(rep.Checks, refCheck)

	// ---- 三态结论 ----
	switch {
	case webOK && apiOK:
		rep.Verdict, rep.Message = DiagVerdictOK, "Cookie 完全可用（网页会话有效且 API 可用）"
	case rep.IPBound:
		rep.Verdict = DiagVerdictPartial
		rep.Message = "网页可访问但 API 被登录 IP 绑定拒绝（cookiesIp=" + rep.CookiesIP +
			", curIp=" + rep.CurIP + "）：关闭代理/VPN 后在同一网络下重新授权，或改用账号密码登录"
	case webOK && !apiOK:
		rep.Verdict, rep.Message = DiagVerdictPartial, "网页可访问但 API 不可用（非 IP 绑定；见 checks 里的响应线索）"
	default:
		rep.Verdict, rep.Message = DiagVerdictInvalid, "Cookie 无效或已过期（/web/main 未呈现登录态）"
	}
	rep.ElapsedMs = time.Since(start).Milliseconds()
	return rep
}

// ---- token 模式 ----

// Probe189Token 用扫码产出的 sessionKey/sessionSecret 做双探针诊断。
//
// 签名算法与 189pc 驱动一致（HMAC-SHA1 over
// "SessionKey=..&Operate=..&RequestURI=..&Date=.."，params 为空时不加）；
// 这里刻意不 import third_party/alist —— §3.8.1 铁律只有 alistadapter 可以。
func Probe189Token(ctx context.Context, cfg Diag189Config, sessionKey, sessionSecret, loginName string) *DiagReport {
	start := time.Now()
	cfg = cfg.withDefaults()
	rep := &DiagReport{Mode: diagModeToken, Checks: make([]DiagCheck, 0, 2),
		CredentialNames: []string{"sessionKey", "sessionSecret"}}
	if loginName != "" {
		rep.CredentialNames = append(rep.CredentialNames, "loginName")
	}
	if strings.TrimSpace(sessionKey) == "" || strings.TrimSpace(sessionSecret) == "" {
		rep.Verdict = DiagVerdictInvalid
		rep.Message = "缺少 sessionKey 或 sessionSecret"
		rep.ElapsedMs = time.Since(start).Milliseconds()
		return rep
	}
	client := new189DiagClient(cfg, nil)
	base := strings.TrimRight(cfg.Endpoints.PCAPIBase, "/")

	// ---- 探针 1：getUserInfo（无 params，与 Init 的 isLogin 等价）----
	u1 := base + "/getUserInfo.action"
	s1, b1, e1 := diagSignedGet(ctx, client, u1, sessionKey, sessionSecret)
	userInfoOK := e1 == nil && s1 == http.StatusOK && !strings.Contains(b1, "errorCode")
	check1 := DiagCheck{Name: "pc_get_user_info", OK: userInfoOK, HTTPStatus: s1}
	if e1 != nil {
		check1.Detail = "请求失败: " + e1.Error()
	} else if !userInfoOK {
		check1.Detail = "首段=" + truncRunes189(b1, diagDetailRunes)
	}
	rep.Checks = append(rep.Checks, check1)

	// ---- 探针 2：listFiles（root；与 189pc getFilesWithPage 的 query 一致）----
	q2 := url.Values{
		"folderId":   {"-11"},
		"fileType":   {"0"},
		"mediaAttr":  {"0"},
		"iconOption": {"5"},
		"pageNum":    {"1"},
		"pageSize":   {"1"},
		"recursive":  {"0"},
		"orderBy":    {"filename"},
		"descending": {"false"},
	}
	u2 := base + "/listFiles.action?" + q2.Encode() + "&" + clientSuffix189()
	s2, b2, e2 := diagSignedGet(ctx, client, u2, sessionKey, sessionSecret)
	listOK := e2 == nil && s2 == http.StatusOK && !strings.Contains(b2, "errorCode")
	check2 := DiagCheck{Name: "pc_list_files", OK: listOK, HTTPStatus: s2}
	if e2 != nil {
		check2.Detail = "请求失败: " + e2.Error()
	} else if !listOK {
		check2.Detail = "首段=" + truncRunes189(b2, diagDetailRunes)
	}
	rep.Checks = append(rep.Checks, check2)

	switch {
	case userInfoOK && listOK:
		rep.Verdict, rep.Message = DiagVerdictOK, "token 完全可用（getUserInfo + listFiles 均通过）"
	case userInfoOK && !listOK:
		rep.Verdict = DiagVerdictPartial
		rep.Message = "会话有效但 listFiles 被拒（PC API 权限/端点问题）：对照同账号密码登录是否同样失败，" +
			"密码登录正常 → 扫码会话权限形态差异；同样失败 → 189pc 驱动需适配当前 API"
	default:
		rep.Verdict, rep.Message = DiagVerdictInvalid, "token 无效或已过期（getUserInfo 未通过）"
	}
	rep.ElapsedMs = time.Since(start).Milliseconds()
	return rep
}

// ---- 服务层入口 ----

// diag189DriveIDs 是支持深度诊断的驱动（天翼 Web / PC 两个接入形态）。
var diag189DriveIDs = map[string]bool{"189": true, "189pc": true}

// DiagnoseAccount 对指定账号做 189 凭证深度诊断（B6）。
//
// 驱动不支持（非天翼）→ DRIVER_UNSUPPORTED（API 层映射 501）：
// 深度诊断的判据是 189 专有的，对其它驱动假装能诊断等于给假结论。
//
// 凭证选择顺序按**账号实际的授权形态**：189pc 优先 token（扫码会话），
// 189 只能 cookie；两者都有时以驱动形态为准，因为诊断要验的是"这条链路"。
func (s *Service) DiagnoseAccount(ctx context.Context, accountID string) (*DiagReport, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, model.E(model.CodeParamInvalid, "缺少账号 ID")
	}
	acc, err := s.opt.Store.Accounts().Get(ctx, accountID)
	if err != nil {
		return nil, err // 404 STORE_NOT_FOUND
	}
	if !diag189DriveIDs[acc.DriveID] {
		return nil, model.E(model.CodeDriverUnsupported,
			"驱动 %s 不支持 189 深度诊断（当前仅 189 / 189pc）", acc.DriveID)
	}
	creds := s.opt.Secrets.Get(accountID)
	cookie := strings.TrimSpace(creds["cookie"])
	sessionKey := strings.TrimSpace(creds["sessionKey"])
	sessionSecret := strings.TrimSpace(creds["sessionSecret"])

	if acc.DriveID == "189pc" && sessionKey != "" && sessionSecret != "" {
		return Probe189Token(ctx, s.diagCfg(), sessionKey, sessionSecret,
			strings.TrimSpace(creds["loginName"])), nil
	}
	if cookie != "" {
		return Probe189Cookie(ctx, s.diagCfg(), cookie), nil
	}
	if sessionKey != "" && sessionSecret != "" {
		return Probe189Token(ctx, s.diagCfg(), sessionKey, sessionSecret,
			strings.TrimSpace(creds["loginName"])), nil
	}
	// 有账号但没有任何可诊断的凭证：这是"授权没走完"的状态，不是驱动不支持。
	return nil, model.E(model.CodeAuthFailed,
		"账号 %s 未持有可诊断的 189 凭证（cookie 或 sessionKey/sessionSecret）", accountID)
}

// diagCfg 返回服务层装配的诊断配置（零值 = 生产默认）。
func (s *Service) diagCfg() Diag189Config { return s.opt.Diag189 }

// ---- 探针底层工具 ----

// new189DiagClient 构造带 cookie 作用域的客户端（cookies 为 nil 时不建 jar）。
func new189DiagClient(cfg Diag189Config, cookies []*http.Cookie) *http.Client {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	// 复制一份再改超时，避免污染调用方传进来的客户端。
	cp := *client
	cp.Timeout = cfg.Timeout
	if len(cookies) == 0 {
		return &cp
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return &cp // 无 jar 也能发请求，只是不继承 Set-Cookie
	}
	cp.Jar = jar
	// Domain 作用域：*.189.cn 用 .189.cn 跨子域；非 189 主机（测试/自建）host-only。
	for _, base := range []string{"https://cloud.189.cn", "https://api.cloud.189.cn"} {
		u, perr := url.Parse(base)
		if perr != nil {
			continue
		}
		scoped := make([]*http.Cookie, 0, len(cookies))
		for _, c := range cookies {
			cc := *c
			if !strings.HasSuffix(u.Hostname(), "189.cn") {
				cc.Domain = ""
			}
			scoped = append(scoped, &cc)
		}
		jar.SetCookies(u, scoped)
	}
	return &cp
}

// diagGet 执行一次 GET（跟随重定向），返回状态码/最终 URL/响应体/错误。
func diagGet(ctx context.Context, client *http.Client, target, referer string) (int, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("User-Agent", diagUA)
	req.Header.Set("Referer", referer)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, diagBodyLimit))
	final := ""
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL.String()
	}
	return resp.StatusCode, final, string(body), nil
}

// diagSignedGet 发一次带 189pc 签名的 GET（无加密 params 的接口专用）。
func diagSignedGet(ctx context.Context, client *http.Client, target, sessionKey, sessionSecret string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, "", err
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	req.Header.Set("Date", date)
	req.Header.Set("SessionKey", sessionKey)
	req.Header.Set("X-Request-ID", time.Now().Format("150405.000000"))
	req.Header.Set("Signature", signHMAC189PC(sessionSecret, sessionKey, http.MethodGet, target, date, ""))
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", "https://cloud.189.cn")
	req.Header.Set("User-Agent", diagUA)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, diagBodyLimit))
	return resp.StatusCode, string(body), nil
}

// signHMAC189PC 复刻 189pc signatureOfHmac（RequestURI 取 path 部分）。
func signHMAC189PC(sessionSecret, sessionKey, operate, fullURL, date, params string) string {
	m := regexp.MustCompile(`://[^/]+((/[^/\s?#]+)*)`).FindStringSubmatch(fullURL)
	path := ""
	if len(m) > 1 {
		path = m[1]
	}
	mac := hmac.New(sha1.New, []byte(sessionSecret))
	data := "SessionKey=" + sessionKey + "&Operate=" + operate +
		"&RequestURI=" + path + "&Date=" + date
	if params != "" {
		data += "&params=" + params
	}
	mac.Write([]byte(data))
	return strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
}

// clientSuffix189 复刻 189pc clientSuffix（clientType/version/channelId/rand）。
func clientSuffix189() string {
	return "clientType=" + pcClientTy + "&version=" + pcVersion +
		"&channelId=" + pcChannel +
		"&rand=" + strconv.FormatInt(rand.Int63n(1e5), 10) +
		"_" + strconv.FormatInt(rand.Int63n(1e10), 10)
}

// extractKV189 从响应文本里取一个字段值。
//
// 天翼同一个语义会以三种形态出现（都实测过）：
//
//	JSON：      {"errorCode":"check ip error","curIp":"5.6.7.8"}
//	查询串式：  ...&curIp=5.6.7.8&cookiesIp=1.2.3.4
//	裸 key：    curIp: 5.6.7.8
//
// 所以按"带引号 → 带 = → 裸 key"的顺序找，避免只用 `key=` 一种形态导致
// JSON 响应里永远取不到 IP（旧 CLI 就是这么漏的）。
func extractKV189(text, key string) string {
	for _, sep := range []string{`"` + key + `":"`, key + `=`, `"` + key + `":`} {
		if idx := strings.Index(text, sep); idx >= 0 {
			return trimValue189(text[idx+len(sep):])
		}
	}
	if idx := strings.Index(text, key+":"); idx >= 0 {
		return trimValue189(text[idx+len(key)+1:])
	}
	return ""
}

// trimValue189 截到第一个分隔符（引号/逗号/括号/空白等）。
func trimValue189(rest string) string {
	rest = strings.TrimLeft(rest, " \"'")
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case ',', ' ', ')', ';', '"', '\'', '}', ']':
			return rest[:i]
		}
	}
	return rest
}

// parse189CookieString 解析 Cookie 串（与生产 SerializeCookieString 配对：
// 值可能是 url.QueryEscape 编码态，解码失败保留原文）。
func parse189CookieString(raw string) []*http.Cookie {
	out := make([]*http.Cookie, 0, 8)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if uv, uerr := url.QueryUnescape(v); uerr == nil {
			v = uv
		}
		out = append(out, &http.Cookie{Name: k, Value: v, Domain: ".189.cn", Path: "/"})
	}
	return out
}

// containsAnyMarker 判断 body 是否含任一标记。
func containsAnyMarker(body string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(body, m) {
			return true
		}
	}
	return false
}

// truncRunes189 按 rune 截断（不切坏多字节字符）。
func truncRunes189(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}

// boolWord 把布尔折成中文（报告里直接给人看）。
func boolWord(b bool) string {
	if b {
		return "是"
	}
	return "否"
}
