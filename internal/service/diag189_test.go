// SPDX-License-Identifier: AGPL-3.0-or-later
// diag189_test.go：189 深度诊断判据的单测（B 组 T-41 / B6）。
//
// 全部用本地 httptest 假云端：真打 cloud.189.cn 会让 CI 依赖外网，
// 而判据本身（特征串、三态归类、IP 绑定识别）才是这里要锁的东西。
package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// diagCloud 是可编排响应的假天翼云端。
type diagCloud struct {
	srv      *httptest.Server
	mu       sync.Mutex
	webBody  string
	apiBody  string
	pcOK     bool
	pcListOK bool
	hits     int
	lastCk   string // 最后一次 getUserInfo 收到的 SessionKey（验证签名链路）
}

func newDiagCloud(t *testing.T) *diagCloud {
	t.Helper()
	c := &diagCloud{
		webBody:  "<html>网盘首页</html>",
		apiBody:  `{"sizeInfo":{"totalSize":2048,"usedSize":1024}}`,
		pcOK:     true,
		pcListOK: true,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/web/main", func(w http.ResponseWriter, r *http.Request) {
		c.count()
		_, _ = w.Write([]byte(c.webBody))
	})
	mux.HandleFunc("/api/portal/getUserSizeInfo.action", func(w http.ResponseWriter, r *http.Request) {
		c.count()
		_, _ = w.Write([]byte(c.apiBody))
	})
	mux.HandleFunc("/api/portal/loginUrl.action", func(w http.ResponseWriter, r *http.Request) {
		c.count()
		http.Redirect(w, r, "/login", http.StatusFound)
	})
	mux.HandleFunc("/getUserInfo.action", func(w http.ResponseWriter, r *http.Request) {
		c.count()
		c.mu.Lock()
		c.lastCk = r.Header.Get("SessionKey")
		ok := c.pcOK
		c.mu.Unlock()
		if !ok {
			_, _ = w.Write([]byte(`{"errorCode":"InvalidSessionKey"}`))
			return
		}
		_, _ = w.Write([]byte(`{"loginName":"1890000@189.cn"}`))
	})
	mux.HandleFunc("/listFiles.action", func(w http.ResponseWriter, r *http.Request) {
		c.count()
		c.mu.Lock()
		ok := c.pcListOK
		c.mu.Unlock()
		if !ok {
			_, _ = w.Write([]byte(`{"errorCode":"Forbidden"}`))
			return
		}
		_, _ = w.Write([]byte(`{"fileList":[]}`))
	})
	c.srv = httptest.NewServer(mux)
	t.Cleanup(c.srv.Close)
	return c
}

func (c *diagCloud) count() {
	c.mu.Lock()
	c.hits++
	c.mu.Unlock()
}

func (c *diagCloud) cfg() Diag189Config {
	return Diag189Config{Endpoints: Diag189Endpoints{
		WebMain:   c.srv.URL + "/web/main",
		APIProbe:  c.srv.URL + "/api/portal/getUserSizeInfo.action",
		LoginRef:  c.srv.URL + "/api/portal/loginUrl.action",
		PCAPIBase: c.srv.URL,
	}}
}

// TestProbe189CookieVerdicts 覆盖 cookie 模式的三态：可用 / IP 绑定（partial）/
// 无效；并锁死"参考项不参与结论"。
func TestProbe189CookieVerdicts(t *testing.T) {
	cloud := newDiagCloud(t)
	ctx := context.Background()
	const cookie = "SSON=secret-sson; GUID=secret-guid"

	// ① 一切正常 → ok。探针数必须为 3（三探针都真的打了）。
	rep := Probe189Cookie(ctx, cloud.cfg(), cookie)
	if rep.Verdict != DiagVerdictOK || rep.ExitCode() != DiagExitOK {
		t.Fatalf("正常态判据错误: verdict=%s msg=%s", rep.Verdict, rep.Message)
	}
	if len(rep.Checks) != 3 {
		t.Fatalf("探针数 = %d，期望 3", len(rep.Checks))
	}
	if !rep.Checks[2].Reference {
		t.Fatal("login_url_reference 必须标记 reference")
	}
	if !strings.EqualFold(strings.Join(rep.CredentialNames, ","), "SSON,GUID") {
		t.Fatalf("凭证键名 = %v", rep.CredentialNames)
	}
	// 报告里不能出现凭证值。
	for _, secret := range []string{"secret-sson", "secret-guid"} {
		if strings.Contains(rep.Message, secret) {
			t.Fatalf("报告泄漏凭证值: %s", rep.Message)
		}
		for _, c := range rep.Checks {
			if strings.Contains(c.Detail, secret) {
				t.Fatalf("探针详情泄漏凭证值: %s", c.Detail)
			}
		}
	}

	// ② 网页可访问但 API 被 IP 绑定 → partial，并带出两个 IP。
	cloud.mu.Lock()
	cloud.apiBody = `{"errorCode":"check ip error","cookiesIp":"1.2.3.4","curIp":"5.6.7.8"}`
	cloud.mu.Unlock()
	rep = Probe189Cookie(ctx, cloud.cfg(), cookie)
	if rep.Verdict != DiagVerdictPartial || rep.ExitCode() != DiagExitPartial {
		t.Fatalf("IP 绑定应判 partial: verdict=%s msg=%s", rep.Verdict, rep.Message)
	}
	if !rep.IPBound || rep.CookiesIP != "1.2.3.4" || rep.CurIP != "5.6.7.8" {
		t.Fatalf("IP 绑定信息缺失: bound=%v cookies=%s cur=%s", rep.IPBound, rep.CookiesIP, rep.CurIP)
	}
	if !strings.Contains(rep.Message, "1.2.3.4") || !strings.Contains(rep.Message, "5.6.7.8") {
		t.Fatalf("结论句应给出两个 IP，便于用户判断: %s", rep.Message)
	}

	// ③ 登录页特征出现 → invalid。
	cloud.mu.Lock()
	cloud.webBody = `<html><a href="/unifyAccountLogin.do">登录</a></html>`
	cloud.apiBody = `{"errorCode":"InvalidSessionKey"}`
	cloud.mu.Unlock()
	rep = Probe189Cookie(ctx, cloud.cfg(), cookie)
	if rep.Verdict != DiagVerdictInvalid || rep.ExitCode() != DiagExitInvalid {
		t.Fatalf("登录页应判 invalid: verdict=%s msg=%s", rep.Verdict, rep.Message)
	}

	// ④ 空 cookie 串 → invalid，且不发任何请求。
	before := cloud.hits
	rep = Probe189Cookie(ctx, cloud.cfg(), "   ")
	if rep.Verdict != DiagVerdictInvalid {
		t.Fatalf("空 cookie 应 invalid，实际 %s", rep.Verdict)
	}
	if cloud.hits != before {
		t.Fatalf("空 cookie 不应发请求（多发了 %d 次）", cloud.hits-before)
	}
}

// TestProbe189TokenVerdicts 覆盖 token 模式的三种组合与签名头。
func TestProbe189TokenVerdicts(t *testing.T) {
	cloud := newDiagCloud(t)
	ctx := context.Background()

	// ① 两个探针都过 → ok，且 SessionKey 确实随请求头送到。
	rep := Probe189Token(ctx, cloud.cfg(), "SK-1", "SS-1", "1890000")
	if rep.Verdict != DiagVerdictOK || rep.ExitCode() != DiagExitOK {
		t.Fatalf("token 正常态判据错误: %s %s", rep.Verdict, rep.Message)
	}
	if cloud.lastCk != "SK-1" {
		t.Fatalf("SessionKey 未正确随请求头发送: %q", cloud.lastCk)
	}
	if len(rep.Checks) != 2 {
		t.Fatalf("token 模式探针数 = %d，期望 2", len(rep.Checks))
	}

	// ② getUserInfo 过但 listFiles 被拒 → partial（会话有效，权限形态异常）。
	cloud.mu.Lock()
	cloud.pcListOK = false
	cloud.mu.Unlock()
	rep = Probe189Token(ctx, cloud.cfg(), "SK-1", "SS-1", "")
	if rep.Verdict != DiagVerdictPartial || rep.ExitCode() != DiagExitPartial {
		t.Fatalf("listFiles 被理应判 partial: %s %s", rep.Verdict, rep.Message)
	}

	// ③ getUserInfo 被拒 → invalid。
	cloud.mu.Lock()
	cloud.pcOK = false
	cloud.mu.Unlock()
	rep = Probe189Token(ctx, cloud.cfg(), "SK-1", "SS-1", "")
	if rep.Verdict != DiagVerdictInvalid || rep.ExitCode() != DiagExitInvalid {
		t.Fatalf("getUserInfo 被拒应判 invalid: %s %s", rep.Verdict, rep.Message)
	}

	// ④ 缺任一半 → invalid，且不发请求。
	before := cloud.hits
	rep = Probe189Token(ctx, cloud.cfg(), "SK-1", "", "")
	if rep.Verdict != DiagVerdictInvalid {
		t.Fatalf("缺 sessionSecret 应 invalid，实际 %s", rep.Verdict)
	}
	if cloud.hits != before {
		t.Fatal("缺凭证不应发请求")
	}
}

// TestDiagnoseAccountDispatch 覆盖服务层的驱动/凭证分派与错误码。
func TestDiagnoseAccountDispatch(t *testing.T) {
	cloud := newDiagCloud(t)
	dir := t.TempDir()
	db, err := openTestStore(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	secrets := openTestSecrets(t, dir)
	reg := driver.NewRegistry()
	for _, id := range []string{"189", "189pc", "mock"} {
		desc := mock.Descriptor()
		desc.Meta.ID = id
		desc.Meta.Name = "变体 " + id
		desc.Factory = func() driver.Driver { return mock.New(mock.Options{}) }
		if err := reg.RegisterDescriptor(desc); err != nil {
			t.Fatalf("注册 %s 失败: %v", id, err)
		}
	}
	svc, err := New(Options{Store: db, Secrets: secrets, Registry: reg, SpoolDir: dir, Diag189: cloud.cfg()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	mk := func(driveID, alias string, creds map[string]string) string {
		t.Helper()
		acc, err := svc.CreateAccount(ctx, AccountRequest{DriveID: driveID, Alias: alias, Credentials: creds})
		if err != nil {
			t.Fatalf("建账号 %s 失败: %v", alias, err)
		}
		return acc.ID
	}

	// ① 189（Web 接入，cookie）→ cookie 模式。
	webAcc := mk("189", "web-189", map[string]string{"cookie": "SSON=a; GUID=b"})
	rep, err := svc.DiagnoseAccount(ctx, webAcc)
	if err != nil {
		t.Fatalf("189 诊断失败: %v", err)
	}
	if rep.Mode != "cookie" || rep.Verdict != DiagVerdictOK {
		t.Fatalf("189 应按 cookie 模式: mode=%s verdict=%s", rep.Mode, rep.Verdict)
	}

	// ② 189pc（扫码接入，sessionKey/Secret）→ token 模式（优先于 cookie）。
	pcAcc := mk("189pc", "pc-189", map[string]string{
		"sessionKey": "SK-2", "sessionSecret": "SS-2", "cookie": "SSON=c",
	})
	rep, err = svc.DiagnoseAccount(ctx, pcAcc)
	if err != nil {
		t.Fatalf("189pc 诊断失败: %v", err)
	}
	if rep.Mode != "token" {
		t.Fatalf("189pc 应优先 token 模式，实际 %s", rep.Mode)
	}

	// ③ 189 但没有任何可诊断凭证 → AUTH_FAILED（不是"驱动不支持"）。
	bareAcc := mk("189", "bare-189", map[string]string{"user": "u"})
	if _, err := svc.DiagnoseAccount(ctx, bareAcc); model.CodeOf(err) != model.CodeAuthFailed {
		t.Fatalf("无凭证应 AUTH_FAILED，实际 %v", err)
	}

	// ④ 非天翼驱动 → DRIVER_UNSUPPORTED（API 层映射 501）。
	mockAcc := mk("mock", "plain", map[string]string{"user": "u", "pass": "p"})
	if _, err := svc.DiagnoseAccount(ctx, mockAcc); model.CodeOf(err) != model.CodeDriverUnsupported {
		t.Fatalf("非天翼驱动应 DRIVER_UNSUPPORTED，实际 %v", err)
	}

	// ⑤ 未知账号 → 404 族。
	if _, err := svc.DiagnoseAccount(ctx, "nope"); model.CodeOf(err) != model.CodeStoreNotFound {
		t.Fatalf("未知账号应 STORE_NOT_FOUND，实际 %v", err)
	}
}
