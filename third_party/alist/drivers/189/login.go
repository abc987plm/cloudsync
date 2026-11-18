// login.go —— 天翼 189 web 协议登录。
//
// [CloudSync 本地补丁 provenance，2026-11-18，P0 三轮]
// 上游（alist v3.66.0 / drivers/189）从未读取 Addition.Cookie（meta.go 注释
// "Fill in the cookie if need captcha" 名不副实），只有用户名密码一条登录路径；
// 而本产品扫码授权拿到的凭证形态就是 Cookie 串（cfg.Credentials["cookie"] →
// alistadapter.credKeyAliases → Addition.Cookie），没有账号密码。
// 本地补丁（最小侵入，均为本文件内改动 + driver.go 一个测试标志字段）：
//  1. newLogin() 开头 installAdditionCookies()：把 Addition.Cookie 灌进 resty
//     共享 jar（Domain=.189.cn），使 loginUrl.action 直接返回已登录态；
//  2. 已登录判定从精确字符串比较改为路径包含 "/web/main"（兼容 .action 变体）；
//  3. Cookie 已注入但仍被要求账号密码且 Username 为空时，返回明确错误
//     "Cookie 已失效或不完整"，而不是笼统失败；
//  4. 登录面 base URL 提取为包级变量（httptest 覆写用，生产保持默认）。
//
// 升级 alist 时须保留以上四点（比对 upstream 文件头即可发现冲突）。
package _189

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"

	"github.com/cloudsync/drive/third_party/alist/pkg/utils"
	log "github.com/sirupsen/logrus"
)

// [CloudSync 本地补丁] 登录面 base URL（httptest 可覆写；生产用默认值）。
var (
	cloud189Base = "https://cloud.189.cn"
	open189Base  = "https://open.e.189.cn"
)

type AppConf struct {
	Data struct {
		AccountType     string `json:"accountType"`
		AgreementCheck  string `json:"agreementCheck"`
		AppKey          string `json:"appKey"`
		ClientType      int    `json:"clientType"`
		IsOauth2        bool   `json:"isOauth2"`
		LoginSort       string `json:"loginSort"`
		MailSuffix      string `json:"mailSuffix"`
		PageKey         string `json:"pageKey"`
		ParamId         string `json:"paramId"`
		RegReturnUrl    string `json:"regReturnUrl"`
		ReqId           string `json:"reqId"`
		ReturnUrl       string `json:"returnUrl"`
		ShowFeedback    string `json:"showFeedback"`
		ShowPwSaveName  string `json:"showPwSaveName"`
		ShowQrSaveName  string `json:"showQrSaveName"`
		ShowSmsSaveName string `json:"showSmsSaveName"`
		Sso             string `json:"sso"`
	} `json:"data"`
	Msg    string `json:"msg"`
	Result string `json:"result"`
}

type EncryptConf struct {
	Result int `json:"result"`
	Data   struct {
		UpSmsOn   string `json:"upSmsOn"`
		Pre       string `json:"pre"`
		PreDomain string `json:"preDomain"`
		PubKey    string `json:"pubKey"`
	} `json:"data"`
}

func (d *Cloud189) newLogin() error {
	// [CloudSync 本地补丁 1] Cookie/扫码接入：Addition.Cookie 注入共享 jar。
	if err := d.installAdditionCookies(); err != nil {
		return err
	}
	// [CloudSync 本地补丁 5，P0 五轮] 登录态主判据 = GET /web/main。
	// 天翼当前版本无论是否已登录，loginUrl.action 都 302 到
	// open.e.189.cn/.../unifyAccountLogin.do（登录页），该端点已不能当判据；
	// /web/main 返回 200 且页面不含登录页特征（unifyAccountLogin/loginErrorPc/_uxt）
	// 才是真登录态 —— 命中即跳过整段密码流程。
	if strings.TrimSpace(d.Addition.Cookie) != "" {
		loggedIn, perr := d.probeLoggedIn()
		if perr != nil {
			log.Warnf("189 /web/main 登录态探测失败（继续 loginUrl 兜底）: %v", perr)
		} else if loggedIn {
			return nil
		} else {
			log.Warnf("189 /web/main 未呈现登录态（继续 loginUrl 兜底）")
		}
	}
	url := cloud189Base + "/api/portal/loginUrl.action?redirectURL=" +
		url.QueryEscape(cloud189Base+"/main.action")
	res, err := d.client.R().Get(url)
	if err != nil {
		return err
	}
	// Is logged in
	redirectURL := res.RawResponse.Request.URL
	// [CloudSync 本地补丁 2] 路径包含判定（兼容 /web/main、/web/main.action、/web/main/）。
	if strings.Contains(redirectURL.Path, "/web/main") {
		return nil
	}
	// [CloudSync 本地补丁 3] Cookie 已注入但仍被要求账号密码，且没有账号密码可退：
	// 说明 Cookie 失效或不是 web 会话 Cookie——错误里带全套诊断（cookie 名列表 /
	// 最终重定向 URL / HTTP 状态 / 页面首 200 字），用户贴一份错误即可定位，
	// 不用反复扫码（P0 四轮需求③）。
	if strings.TrimSpace(d.Addition.Cookie) != "" && strings.TrimSpace(d.Addition.Username) == "" {
		status := 0
		if res.RawResponse != nil {
			status = res.RawResponse.StatusCode
		}
		names := cookieNameList(d.Addition.Cookie)
		finalURL := redirectURL.String()
		bodyPrefix := truncRunes(res.String(), 200)
		log.Warnf("189 cookie 登录失败: cookie_names=%v final_url=%s status=%d body=%s",
			names, finalURL, status, bodyPrefix)
		return fmt.Errorf("Cookie 已失效或非 web 会话 Cookie（可能需 SSON 之外的其他键）："+
			"cookie_names=%v；最终URL=%s；HTTP=%d；页面首200字=%q",
			names, finalURL, status, bodyPrefix)
	}
	lt := redirectURL.Query().Get("lt")
	reqId := redirectURL.Query().Get("reqId")
	appId := redirectURL.Query().Get("appId")
	headers := map[string]string{
		"lt":      lt,
		"reqid":   reqId,
		"referer": redirectURL.String(),
		"origin":  "https://open.e.189.cn",
	}
	// get app Conf
	var appConf AppConf
	res, err = d.client.R().SetHeaders(headers).SetFormData(map[string]string{
		"version": "2.0",
		"appKey":  appId,
	}).SetResult(&appConf).Post(open189Base + "/api/logbox/oauth2/appConf.do")
	if err != nil {
		return err
	}
	log.Debugf("189 AppConf resp body: %s", res.String())
	if appConf.Result != "0" {
		return errors.New(appConf.Msg)
	}
	// get encrypt conf
	var encryptConf EncryptConf
	res, err = d.client.R().SetHeaders(headers).SetFormData(map[string]string{
		"appId": appId,
	}).Post(open189Base + "/api/logbox/config/encryptConf.do")
	if err != nil {
		return err
	}
	err = utils.Json.Unmarshal(res.Body(), &encryptConf)
	if err != nil {
		return err
	}
	log.Debugf("189 EncryptConf resp body: %s\n%+v", res.String(), encryptConf)
	if encryptConf.Result != 0 {
		return errors.New("get EncryptConf error:" + res.String())
	}
	// TODO: getUUID? needcaptcha
	// login
	loginData := map[string]string{
		"version":         "v2.0",
		"apToken":         "",
		"appKey":          appId,
		"accountType":     appConf.Data.AccountType,
		"userName":        encryptConf.Data.Pre + RsaEncode([]byte(d.Username), encryptConf.Data.PubKey, true),
		"epd":             encryptConf.Data.Pre + RsaEncode([]byte(d.Password), encryptConf.Data.PubKey, true),
		"captchaType":     "",
		"validateCode":    "",
		"smsValidateCode": "",
		"captchaToken":    "",
		"returnUrl":       appConf.Data.ReturnUrl,
		"mailSuffix":      appConf.Data.MailSuffix,
		"dynamicCheck":    "FALSE",
		"clientType":      strconv.Itoa(appConf.Data.ClientType),
		"cb_SaveName":     "3",
		"isOauth2":        strconv.FormatBool(appConf.Data.IsOauth2),
		"state":           "",
		"paramId":         appConf.Data.ParamId,
	}
	res, err = d.client.R().SetHeaders(headers).SetFormData(loginData).Post(open189Base + "/api/logbox/oauth2/loginSubmit.do")
	if err != nil {
		return err
	}
	log.Debugf("189 login resp body: %s", res.String())
	loginResult := utils.Json.Get(res.Body(), "result").ToInt()
	if loginResult != 0 {
		return errors.New(utils.Json.Get(res.Body(), "msg").ToString())
	}
	return nil
}

// probeLoggedIn 用 GET /web/main 判断 Cookie 是否已是登录态（P0 五轮，主判据）。
//
// 200 且页面**不含**登录页特征（unifyAccountLogin / loginErrorPc / _uxt）→ 已登录；
// 非 200、或出现任一登录页标记 → 未登录（交给 loginUrl 流程兜底/诊断）。
// 注意：/web/main 200 只是「网页会话有效」，不代表 API 可用——天翼 API 还会做
// 登录 IP 校验（InvalidSessionKey "check ip error"），那层由 request() 报错透出。
func (d *Cloud189) probeLoggedIn() (bool, error) {
	res, err := d.client.R().Get(cloud189Base + "/web/main")
	if err != nil {
		return false, err
	}
	if res.StatusCode() != http.StatusOK {
		return false, nil
	}
	body := res.String()
	for _, marker := range []string{"unifyAccountLogin", "loginErrorPc", "_uxt"} {
		if strings.Contains(body, marker) {
			return false, nil
		}
	}
	return true, nil
}

// installAdditionCookies 把 Addition.Cookie（"k1=v1; k2=v2"）灌进 resty 共享 jar。
// [CloudSync 本地补丁 1 的实现] 幂等；Cookie 为空直接返回 nil（纯账号密码路径不变）。
func (d *Cloud189) installAdditionCookies() error {
	raw := strings.TrimSpace(d.Addition.Cookie)
	if raw == "" {
		return nil
	}
	cookies := parseCookieHeader(raw)
	if len(cookies) == 0 {
		return errors.New("Cookie 串格式非法（应为 k1=v1; k2=v2）")
	}
	httpClient := d.client.GetClient()
	if httpClient.Jar == nil {
		jar, err := cookiejar.New(nil)
		if err != nil {
			return err
		}
		httpClient.Jar = jar
	}
	for _, base := range []string{cloud189Base, "https://api.cloud.189.cn"} {
		u, err := url.Parse(base)
		if err != nil {
			continue
		}
		// Domain 作用域：生产主机（*.189.cn）用 .189.cn 跨子域共享；
		// 非 189.cn 主机（httptest）必须 host-only，否则 jar 拒绝该 Cookie。
		scoped := make([]*http.Cookie, 0, len(cookies))
		for _, c := range cookies {
			cc := *c
			if strings.HasSuffix(u.Hostname(), ".189.cn") {
				cc.Domain = ".189.cn"
			}
			scoped = append(scoped, &cc)
		}
		httpClient.Jar.SetCookies(u, scoped)
	}
	d.additionCookieUsed = true
	return nil
}

// parseCookieHeader 解析 Cookie 串为 []*http.Cookie（Domain=.189.cn，Path=/）。
// 宽松容错：空段/无 '=' 段跳过；键值去空白。
func parseCookieHeader(raw string) []*http.Cookie {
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
		// 与 alist189dual.SerializeCookieString 配对：值是 url.QueryEscape 编码态，
		// 解码失败保留原文（兼容历史未编码串）。
		if uv, uerr := url.QueryUnescape(v); uerr == nil {
			v = uv
		}
		out = append(out, &http.Cookie{Name: k, Value: v, Path: "/"})
	}
	return out
}

// cookieNameList 返回 Cookie 串里的键名列表（值不出现；诊断用）。
func cookieNameList(raw string) []string {
	cookies := parseCookieHeader(raw)
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		names = append(names, c.Name)
	}
	return names
}

// truncRunes 按 rune 截断（诊断文本用，不会切坏多字节字符）。
func truncRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}
