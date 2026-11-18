// SPDX-License-Identifier: AGPL-3.0-or-later
// cmd/diag189/main.go —— 天翼 189 Cookie 登录态一次性诊断（P0 四轮）。
//
// 用途：用户贴一份 Cookie 串即可判定"能否直接登录 web 面"，不必反复扫码。
//
//	cloudsync-diag189 --cookie "SSON=xxx; GUID=yyy"
//
// 流程：解析 Cookie 串（与生产的 url.QueryEscape 编码规则配对）→ 注入 jar →
// GET cloud.189.cn/api/portal/loginUrl.action（跟随重定向）→ 打印：
//   - HTTP 状态码 / 最终重定向 URL / 是否落在 /web/main（已登录态）；
//   - 页面首 300 字（判断是被踢回登录页还是别的问题）；
//   - 注入的 cookie 名字列表（值永不输出）。
//
// 退出码：0 = 已登录态；1 = 被重定向回登录页/其他响应；2 = 参数错误。
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"time"
)

const defaultProbeURL = "https://cloud.189.cn/api/portal/loginUrl.action" +
	"?redirectURL=https%3A%2F%2Fcloud.189.cn%2Fmain.action"

const diagUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func main() {
	cookie := flag.String("cookie", "", `Cookie 串（"k=v; k2=v2"；值支持 URL 编码态）`)
	probeURL := flag.String("url", defaultProbeURL, "登录态探测 URL（默认 loginUrl.action）")
	timeout := flag.Duration("timeout", 20*time.Second, "HTTP 超时")
	flag.Parse()

	if strings.TrimSpace(*cookie) == "" {
		fmt.Fprintln(os.Stderr, "用法: cloudsync-diag189 --cookie \"SSON=xxx; GUID=yyy\"")
		os.Exit(2)
	}
	os.Exit(run(*cookie, *probeURL, *timeout))
}

// run 执行诊断并返回退出码。
func run(cookieRaw, probeURL string, timeout time.Duration) int {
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

	req, err := http.NewRequest(http.MethodGet, probeURL, nil)
	if err != nil {
		fmt.Printf("[diag] 构造请求失败: %v\n", err)
		return 2
	}
	req.Header.Set("User-Agent", diagUA)
	req.Header.Set("Referer", "https://cloud.189.cn/")

	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("[diag] 请求失败: %v\n", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	finalURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	loggedIn := resp.Request != nil && resp.Request.URL != nil &&
		strings.Contains(resp.Request.URL.Path, "/web/main")

	fmt.Printf("[diag] HTTP 状态=%d\n", resp.StatusCode)
	fmt.Printf("[diag] 最终重定向 URL=%s\n", finalURL)
	fmt.Printf("[diag] 是否已登录态(/web/main)=%v\n", loggedIn)
	fmt.Printf("[diag] 页面首 300 字: %s\n", truncRunes(string(body), 300))

	if loggedIn {
		fmt.Println("[diag] 结论: Cookie 有效（web 面可直接登录）")
		return 0
	}
	fmt.Println("[diag] 结论: 被重定向回登录页 → Cookie 已失效、非 web 会话 Cookie，" +
		"或缺少 SSON 之外的关键键（对照 cookie 名字列表排查）")
	return 1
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
