// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_proxy.go：代理连通性测试（openapi GET /proxy/test）。
//
// 端点面：
//
//	GET /proxy/test?mode=system|custom|direct&url=<目标>&proxy=<代理地址>
//
// 为什么需要这个端点：代理配错时产品侧的表现为"所有云盘都连不上"，
// 用户无从判断是账号失效、云盘故障还是代理不通。一次真实请求把"网络层"
// 从"业务层"里切出来，是排障路径上最省时间的一步。
//
// 为什么 `proxy` 是契约外扩展参数：契约只给了 mode + url，但 mode=custom
// 必须知道代理地址。账号行里虽然有 proxyUrl，可本端点要测的是"这个代理
// 通不通"，而不是"某个账号通不通"——让调用方显式传，语义才不歧义。
// 契约不删不改，只是多认一个可选参数（缺省时 custom 模式 400 说明原因）。
package api

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

const (
	// proxyTestTimeout 是单次探测的总超时。
	//
	// 8 秒的取法：代理不通时常见表现是 TCP 握手挂死（不是立刻 RST），
	// 太短会把"慢但可用"的代理误判为不可用；太长则前端转圈到用户放弃。
	proxyTestTimeout = 8 * time.Second
	// proxyTestDefaultTarget 是未指定 url 时的探测目标。
	//
	// 选一个国内可直连、响应极小且稳定的地址：本端点的目的是"验证代理
	// 链路能出去"，不是测某个云盘——用云盘地址会让"云盘在维护"被误读成
	// "代理坏了"。
	proxyTestDefaultTarget = "https://www.baidu.com/"
)

// handleProxyTest 实现 GET /proxy/test。
//
// 返回语义：`ok = 请求成功且状态码 < 400`。**代理本身不可用也回 200**
// （`ok=false` + `statusCode=0`），因为"测试失败"是本端点的正常业务结果，
// 不是接口错误；用 5xx 表达会让前端难以区分"测试没跑起来"和"测试结果是不通"。
func (s *Server) handleProxyTest(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(queryParam(r, "url"))
	if target == "" {
		target = proxyTestDefaultTarget
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"url 必须是 http/https 绝对地址（当前 %q）", target))
		return
	}

	modeRaw := strings.TrimSpace(queryParam(r, "mode"))
	if modeRaw == "" {
		modeRaw = string(model.ProxySystem)
	}
	mode := model.ProxyMode(modeRaw)
	if !mode.IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"非法代理模式: %s（合法值 system/custom/direct）", modeRaw))
		return
	}

	tr := &http.Transport{
		// 探测请求必须**每次都新建连接**：复用连接池会把"上一次成功的连接"
		// 算成这一次的成功，代理已挂也测不出来。
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
	}
	switch mode {
	case model.ProxyDirect:
		tr.Proxy = nil
	case model.ProxyCustom:
		raw := strings.TrimSpace(queryParam(r, "proxy"))
		if raw == "" {
			WriteError(w, r, model.E(model.CodeParamInvalid,
				"mode=custom 时必须提供 proxy 参数（如 http://127.0.0.1:7890）"))
			return
		}
		pu, perr := url.Parse(raw)
		if perr != nil || pu.Host == "" {
			WriteError(w, r, model.E(model.CodeParamInvalid, "非法代理地址: %s", raw))
			return
		}
		switch pu.Scheme {
		case "http", "https":
			tr.Proxy = http.ProxyURL(pu)
		case "socks5", "socks5h":
			// 不静默降级成直连：那会让"配了 socks5 但没生效"表现成"代理可用"，
			// 是最坏的一种假阳性。
			WriteError(w, r, model.E(model.CodeDriverUnsupported,
				"暂不支持 socks5 代理探测（驱动侧支持，本端点未接）"))
			return
		default:
			WriteError(w, r, model.E(model.CodeParamInvalid,
				"代理地址协议必须是 http/https（当前 %s）", pu.Scheme))
			return
		}
	default: // system
		tr.Proxy = http.ProxyFromEnvironment
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   proxyTestTimeout,
		// 不跟随跳转：代理劫持常见形态就是 302 到广告页，跟随会把
		// "被劫持"测成"ok=true"。
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		WriteError(w, r, model.E(model.CodeParamInvalid, "构造请求失败: %v", err))
		return
	}
	req.Header.Set("User-Agent", "CloudSync-Drive/proxy-test")

	start := time.Now()
	resp, doErr := client.Do(req)
	durMs := time.Since(start).Milliseconds()

	res := map[string]any{
		"target": target,
		"mode":   string(mode),
		"durMs":  durMs,
	}
	if doErr != nil {
		// 失败原因原样带上：用户排障最需要的就是"dial tcp ... connectex:
		// No connection could be made"，而不是一句"测试失败"。
		res["ok"] = false
		res["statusCode"] = 0
		res["error"] = doErr.Error()
		WriteOK(w, r, res)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	res["ok"] = resp.StatusCode < 400
	res["statusCode"] = resp.StatusCode
	if loc := resp.Header.Get("Location"); loc != "" {
		// 3xx 不跟随但要把目标暴露出来（劫持判据）。
		res["location"] = loc
	}
	WriteOK(w, r, res)
}
