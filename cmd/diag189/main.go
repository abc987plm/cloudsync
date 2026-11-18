// SPDX-License-Identifier: AGPL-3.0-or-later
// cmd/diag189/main.go —— 天翼 189 Cookie 诊断（P0 四/五轮）。
//
// 用途：用户贴一份 Cookie 串即可判定三态，不必反复扫码：
//
//	cloudsync-diag189 --cookie "SSON=xxx; GUID=yyy"
//
// 流程（P0 五轮升级）：
//  1. GET /web/main（主判据）——200 且页面无登录页特征 = 网页会话有效；
//  2. GET /api/portal/getUserSizeInfo.action ——验证 API 是否可用，能区分
//     「网页可访问但 API 被登录 IP 绑定拒绝」与「完全未登录」；
//  3. GET /api/portal/loginUrl.action ——参考输出（天翼现版本无论是否登录都
//     302 到 unifyAccountLogin.do，仅作对照，不作判据）；
//  4. 输出三态结论：Cookie 完全可用 / 网页可访问但 API 被 IP 绑定拒绝 / Cookie 无效。
//
// 退出码：0 = 完全可用；1 = 部分可用（如 IP 绑定）；2 = 参数错误；3 = 无效。
package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	// webMainURL 是登录态主判据（P0 五轮实证：loginUrl.action 已不可用）。
	webMainURL = "https://cloud.189.cn/web/main"
	// apiProbeURL 验证 API 可用性（会触发天翼登录 IP 校验）。
	apiProbeURL = "https://cloud.189.cn/api/portal/getUserSizeInfo.action"
	// loginURLRef 仅作参考输出（现版本无论是否登录都 302 到登录页）。
	loginURLRef = "https://cloud.189.cn/api/portal/loginUrl.action" +
		"?redirectURL=https%3A%2F%2Fcloud.189.cn%2Fmain.action"
)

const diagUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func main() {
	cookie := flag.String("cookie", "", `Cookie 串（"k=v; k2=v2"；值支持 URL 编码态）`)
	sessionKey := flag.String("sessionkey", "", "扫码会话 sessionKey（与 --cookie 二选一；P0 八轮）")
	sessionSecret := flag.String("sessionsecret", "", "扫码会话 sessionSecret（配 --sessionkey）")
	loginName := flag.String("loginname", "", "登录名（可选；仅展示）")
	timeout := flag.Duration("timeout", 20*time.Second, "HTTP 超时")
	flag.Parse()

	// token 模式（P0 八轮）：直接验证 189pc PC API 通道（getUserInfo + listFiles）。
	if strings.TrimSpace(*sessionKey) != "" {
		if strings.TrimSpace(*sessionSecret) == "" {
			fmt.Fprintln(os.Stderr, "--sessionkey 需要配 --sessionsecret")
			os.Exit(2)
		}
		os.Exit(runTokenProbe(*sessionKey, *sessionSecret, *loginName, *timeout))
	}
	if strings.TrimSpace(*cookie) == "" {
		fmt.Fprintln(os.Stderr, "用法: cloudsync-diag189 --cookie \"SSON=xxx\" 或 --sessionkey SK --sessionsecret SS")
		os.Exit(2)
	}
	os.Exit(run(*cookie, *timeout))
}

// ---- token 模式（189pc PC API 直连探针）----
//
// 依赖最小签名逻辑的本地副本（cmd 不 import third_party/alist——§3.8.1 铁律：
// 只有 alistadapter 允许 import vendored 树）。与 189pc 的实现保持一致：
// SessionKey/Operate/RequestURI/Date 的 HMAC-SHA1（params 为空时不加）。
const (
	pcAPIBase  = "https://api.cloud.189.cn"
	pcClientTy = "TELEPC"
	pcVersion  = "6.2"
	pcChannel  = "web_cloud.189.cn"
)

func runTokenProbe(sessionKey, sessionSecret, loginName string, timeout time.Duration) int {
	fmt.Printf("[diag] token 模式: sessionKey=%s sessionSecret=%s loginName=%q\n",
		maskSecret(sessionKey), maskSecret(sessionSecret), loginName)
	client := &http.Client{Timeout: timeout}

	// 探针 1：getUserInfo（无 params，与 Init 的 isLogin 等价）。
	u1 := pcAPIBase + "/getUserInfo.action"
	st1, body1, err := signedGet(client, u1, sessionKey, sessionSecret)
	if err != nil {
		fmt.Printf("[diag] getUserInfo 请求失败: %v\n", err)
		return 3
	}
	fmt.Printf("[diag] getUserInfo: HTTP=%d body=%.500s\n", st1, body1)
	userInfoOK := st1 == http.StatusOK && !strings.Contains(body1, "errorCode")

	// 探针 2：listFiles（root，与 189pc getFilesWithPage 的 query 一致）。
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
	u2 := pcAPIBase + "/listFiles.action?" + q2.Encode() + "&" + clientSuffix189PC()
	st2, body2, err := signedGet(client, u2, sessionKey, sessionSecret)
	if err != nil {
		fmt.Printf("[diag] listFiles 请求失败: %v\n", err)
		return 3
	}
	fmt.Printf("[diag] listFiles: HTTP=%d body=%.500s\n", st2, body2)
	listOK := st2 == http.StatusOK && !strings.Contains(body2, "errorCode")

	switch {
	case userInfoOK && listOK:
		fmt.Println("[diag] 结论: token 完全可用（getUserInfo + listFiles 均通过）")
		return 0
	case userInfoOK && !listOK:
		fmt.Println("[diag] 结论: 会话有效但 listFiles 被拒（PC API 权限/端点问题）—— 把上面两行 body 贴给开发，\n" +
			"        并对照密码登录同账号是否同样失败：密码登录正常 → 扫码会话权限形态差异；同样失败 → 189pc 驱动需适配当前天翼 API")
		return 1
	default:
		fmt.Println("[diag] 结论: token 无效或已过期（getUserInfo 未通过）")
		return 3
	}
}

// signedGet 发一次带 189pc 签名的 GET（无加密 params 的接口专用）。
func signedGet(client *http.Client, target, sessionKey, sessionSecret string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return 0, "", err
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	req.Header.Set("Date", date)
	req.Header.Set("SessionKey", sessionKey)
	req.Header.Set("X-Request-ID", fmt.Sprintf("%d", time.Now().UnixNano()))
	req.Header.Set("Signature", signHMAC189PC(sessionSecret, sessionKey, http.MethodGet, target, date, ""))
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", "https://cloud.189.cn")
	req.Header.Set("User-Agent", diagUA)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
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
	data := fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s", sessionKey, operate, path, date)
	if params != "" {
		data += "&params=" + params
	}
	mac.Write([]byte(data))
	return strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
}

// clientSuffix189PC 复刻 189pc clientSuffix（clientType/version/channelId/rand）。
func clientSuffix189PC() string {
	return fmt.Sprintf("clientType=%s&version=%s&channelId=%s&rand=%d_%d",
		pcClientTy, pcVersion, pcChannel, rand.Int63n(1e5), rand.Int63n(1e10))
}

// maskSecret 脱敏：前 8 位 + 长度。
func maskSecret(s string) string {
	if len(s) <= 8 {
		return fmt.Sprintf("****（len=%d）", len(s))
	}
	return fmt.Sprintf("%s****（len=%d）", s[:8], len(s))
}

// run 执行诊断并返回退出码。
func run(cookieRaw string, timeout time.Duration) int {
	cookies := parseCookieString(cookieRaw)
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		names = append(names, c.Name)
	}
	fmt.Printf("[diag] 注入 cookie 名字=%v（值不输出）\n", names)

	jar, err := cookiejar.New(nil)
	if err != nil {
		fmt.Printf("[diag] cookiejar 创建失败: %v\n", err)
		return 2
	}
	client := &http.Client{Timeout: timeout, Jar: jar}
	for _, base := range []string{"https://cloud.189.cn", "https://api.cloud.189.cn"} {
		u, perr := url.Parse(base)
		if perr != nil {
			continue
		}
		// Domain 作用域：*.189.cn 用 .189.cn 跨子域；非 189 主机（自建测试）host-only。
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

	// ---- 探针 1：/web/main（登录态主判据）----
	webStatus, webFinalURL, webBody, webErr := get(client, webMainURL)
	if webErr != nil {
		fmt.Printf("[diag] web/main 请求失败: %v\n", webErr)
		return 3
	}
	webMarkers := []string{"unifyAccountLogin", "loginErrorPc", "_uxt"}
	webOK := webStatus == http.StatusOK && !containsAny(webBody, webMarkers)
	fmt.Printf("[diag] web/main: HTTP=%d 最终URL=%s 登录页特征=%v → 网页会话%s\n",
		webStatus, webFinalURL, containsAny(webBody, webMarkers), verdictWord(webOK, "有效", "无效"))
	if !webOK {
		fmt.Printf("[diag] web/main 页面首 300 字: %s\n", truncRunes(webBody, 300))
	}

	// ---- 探针 2：getUserSizeInfo.action（API 可用性 / 登录 IP 校验）----
	apiStatus, _, apiBody, apiErr := get(client, apiProbeURL)
	ipBound := false
	curIP, cookiesIP := "", ""
	apiOK := false
	if apiErr != nil {
		fmt.Printf("[diag] getUserSizeInfo 请求失败: %v\n", apiErr)
	} else {
		apiOK = apiStatus == http.StatusOK && strings.Contains(apiBody, "sizeInfo") &&
			!strings.Contains(apiBody, "InvalidSessionKey")
		if strings.Contains(apiBody, "check ip error") {
			ipBound = true
			curIP = extractKV(apiBody, "curIp")
			cookiesIP = extractKV(apiBody, "cookiesIp")
		}
		fmt.Printf("[diag] getUserSizeInfo: HTTP=%d api可用=%v ip绑定=%v\n", apiStatus, apiOK, ipBound)
		if !apiOK {
			fmt.Printf("[diag] getUserSizeInfo 响应首 300 字: %s\n", truncRunes(apiBody, 300))
		}
	}

	// ---- 探针 3：loginUrl.action（参考输出；现版本无论是否登录都 302 登录页）----
	refStatus, refFinalURL, _, refErr := get(client, loginURLRef)
	if refErr == nil {
		fmt.Printf("[diag] loginUrl.action（参考）: HTTP=%d 最终URL=%s\n", refStatus, refFinalURL)
	}

	// ---- 三态结论 ----
	switch {
	case webOK && apiOK:
		fmt.Println("[diag] 结论: Cookie 完全可用（网页会话有效且 API 可用）")
		return 0
	case ipBound:
		fmt.Printf("[diag] 结论: 网页可访问但 API 被登录 IP 绑定拒绝（cookiesIp=%s, curIp=%s）→ "+
			"关闭代理/VPN 后在同一网络下重新授权，或改为用户名密码登录\n", cookiesIP, curIP)
		return 1
	case webOK && !apiOK:
		fmt.Println("[diag] 结论: 网页可访问但 API 不可用（非 IP 绑定；见上方响应内容）")
		return 1
	default:
		fmt.Println("[diag] 结论: Cookie 无效或已过期（web/main 未呈现登录态）")
		return 3
	}
}

// get 执行一次 GET（跟随重定向），返回状态码/最终 URL/响应体/错误。
func get(client *http.Client, target string) (int, string, string, error) {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("User-Agent", diagUA)
	req.Header.Set("Referer", "https://cloud.189.cn/")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	finalURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return resp.StatusCode, finalURL, string(body), nil
}

// containsAny 判断 body 是否含任一标记。
func containsAny(body string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(body, m) {
			return true
		}
	}
	return false
}

// verdictWord 二选一词。
func verdictWord(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

// extractKV 从文本提取 key=value（value 到 ,/空白/)/; 为止）。
func extractKV(text, key string) string {
	idx := strings.Index(text, key+"=")
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(key)+1:]
	for i := 0; i < len(rest); i++ {
		if rest[i] == ',' || rest[i] == ' ' || rest[i] == ')' || rest[i] == ';' || rest[i] == '"' {
			return rest[:i]
		}
	}
	return rest
}

// parseCookieString 解析 Cookie 串（与生产 SerializeCookieString 配对：
// 值可能为 url.QueryEscape 编码态，解码失败保留原文）。
func parseCookieString(raw string) []*http.Cookie {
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

// truncRunes 按 rune 截断（不切坏多字节字符）。
func truncRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}
