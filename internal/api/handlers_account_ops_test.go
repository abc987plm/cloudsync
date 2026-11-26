// handlers_account_ops_test.go：B 组 B4–B7 四个端点（T-41）的 API 级验收。
//
// 每个用例都用真实 HTTP 栈（httptest + 真 sqlite + 真 secret.Store + mock 驱动），
// 并把"方法 路径 -> 状态码"打进测试日志——只看 `ok` 无法证明端点真被请求过。
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
)

// ---- 测试用驱动变体 ----

// noQuotaDriver 让 Quota 返回 ErrUnsupported（B4 的 501 分支）。
type noQuotaDriver struct {
	driver.Driver
}

func (noQuotaDriver) Quota(context.Context, string) (model.Quota, error) {
	return model.Quota{}, model.ErrUnsupported
}

// registerVariant 在测试注册表上注册一个基于 mock 的驱动变体。
//
// 用注册表注册而不是改 harness：Service 的注册表是注入进来的单一实例，
// 注册后 CreateAccount 走的是**真实**的注册 → 实例化 → Init 链路。
func registerVariant(t *testing.T, h *apiHarness, id string, factory func() driver.Driver) {
	t.Helper()
	desc := mock.Descriptor()
	desc.Meta.ID = id
	desc.Meta.Name = "测试变体 " + id
	desc.Factory = factory
	if err := h.svc.Registry().RegisterDescriptor(desc); err != nil {
		t.Fatalf("注册驱动变体 %s 失败: %v", id, err)
	}
}

// createAccount 经真实 API 建账号，返回账号 ID。
func createAccount(t *testing.T, h *apiHarness, driveID, alias string, creds map[string]string) string {
	t.Helper()
	rec := h.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": driveID, "alias": alias, "credentials": creds,
	})
	h.mustStatus(rec, http.StatusCreated)
	return h.dataField(rec, "id").(string)
}

// trace 打印一条真实请求轨迹（验收要求：每条端点必须真的被请求过）。
func trace(t *testing.T, rec *httptest.ResponseRecorder, method, path string) {
	t.Helper()
	t.Logf("%s %s -> %d (%dB)", method, path, rec.Code, rec.Body.Len())
}

// ---- B4 配额 ----

// TestAccountQuotaEndpoint 覆盖：单空间默认空间回显 / 显式 spaceId 透传 /
// 驱动不支持 → 501（不是 200 + 全零）/ 账号不存在 → 404。
func TestAccountQuotaEndpoint(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	registerVariant(t, h, "mockq", func() driver.Driver {
		return mock.New(mock.Options{Quota: model.Quota{Total: 100 << 30, Used: 40 << 30, Free: 60 << 30}})
	})
	registerVariant(t, h, "mocknq", func() driver.Driver {
		return noQuotaDriver{Driver: mock.New(mock.Options{})}
	})
	quotaAcc := createAccount(t, h, "mockq", "q-acc", map[string]string{"user": "u", "pass": "p"})
	noQuotaAcc := createAccount(t, h, "mocknq", "nq-acc", map[string]string{"user": "u", "pass": "p"})

	// ① 默认空间：单空间驱动 → spaceId=root，defaulted=true。
	path := "/api/v1/accounts/" + quotaAcc + "/quota"
	rec := h.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	data := h.mustStatus(rec, http.StatusOK)
	var q struct {
		Total     int64  `json:"total"`
		Used      int64  `json:"used"`
		Free      int64  `json:"free"`
		SpaceID   string `json:"spaceId"`
		Defaulted bool   `json:"defaulted"`
	}
	if err := json.Unmarshal(data, &q); err != nil {
		t.Fatalf("配额响应解析失败: %v\n%s", err, data)
	}
	if q.SpaceID != "root" || !q.Defaulted {
		t.Fatalf("默认空间回显错误: %+v", q)
	}
	if q.Total != 100<<30 || q.Used != 40<<30 || q.Free != 60<<30 {
		t.Fatalf("配额数值错误: %+v", q)
	}

	// ② 显式 spaceId：原样回显且 defaulted 不出现（omitempty）。
	path = "/api/v1/accounts/" + quotaAcc + "/quota?spaceId=family"
	rec = h.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	data = h.mustStatus(rec, http.StatusOK)
	if !strings.Contains(string(data), `"spaceId":"family"`) {
		t.Fatalf("显式 spaceId 未回显: %s", data)
	}
	if strings.Contains(string(data), `"defaulted":true`) {
		t.Fatalf("显式 spaceId 不应标记 defaulted: %s", data)
	}

	// ③ 驱动不支持配额 → 501 DRIVER_UNSUPPORTED（**不是** 200 + 全零）。
	path = "/api/v1/accounts/" + noQuotaAcc + "/quota"
	rec = h.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("不支持配额的驱动应 501，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if code := h.dataCode(rec); code != string(model.CodeDriverUnsupported) {
		t.Fatalf("错误码 = %s，期望 DRIVER_UNSUPPORTED", code)
	}
	// 关键断言：响应里不能出现任何"零配额"载荷，否则前端会渲染成 0/0。
	body := rec.Body.String()
	for _, fake := range []string{`"total":0`, `"used":0`, `"free":0`, `"spaceId"`} {
		if strings.Contains(body, fake) {
			t.Fatalf("501 响应里出现了假载荷 %s: %s", fake, body)
		}
	}

	// ④ 未知账号 → 404。
	path = "/api/v1/accounts/nope/quota"
	rec = h.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号应 404，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// ---- B5 重新授权 ----

// TestReauthorizeEndpoint 覆盖：跨账号凭证替换被拒（401）/ 正常替换成功 /
// 成功后**驱动缓存已换实例**（最容易漏的一步）/ 会话单次有效（重放 401）。
func TestReauthorizeEndpoint(t *testing.T) {
	h := newHarness(t, harnessOptions{authFlow: true})
	ctx := context.Background()

	// 先让账号有一个已缓存的驱动实例，稍后比对是否被换掉。
	before, err := h.svc.Driver(ctx, h.accID)
	if err != nil {
		t.Fatalf("预取驱动实例失败: %v", err)
	}

	// ① 跨账号：会话属于别名 other-acc，却想替换 acc1 → 401。
	otherSession := authorizeSession(h, "other-acc")
	path := "/api/v1/accounts/" + h.accID + "/reauthorize"
	rec := h.do(http.MethodPost, path, map[string]any{"authSessionId": otherSession})
	trace(t, rec, http.MethodPost, path)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("跨账号替换应 401，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if code := h.dataCode(rec); code != string(model.CodeAuthInvalidGrant) {
		t.Fatalf("错误码 = %s，期望 AUTH_INVALID_GRANT", code)
	}

	// ② 正常替换：会话别名与账号一致 → 200，账号回到 normal。
	session := authorizeSession(h, h.alias)
	rec = h.do(http.MethodPost, path, map[string]any{"authSessionId": session})
	trace(t, rec, http.MethodPost, path)
	data := h.mustStatus(rec, http.StatusOK)
	var acc struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &acc); err != nil {
		t.Fatalf("重授权响应解析失败: %v\n%s", err, data)
	}
	if acc.ID != h.accID || acc.Status != string(model.AccountNormal) {
		t.Fatalf("重授权后账号状态异常: %+v", acc)
	}
	// 响应绝不能回显凭证。
	if strings.Contains(string(data), "qr-pass") || strings.Contains(string(data), `"credentials"`) {
		t.Fatalf("重授权响应泄漏凭证: %s", data)
	}

	// ③ 驱动缓存失效：同一账号必须拿到**新实例**（旧实例已 Close）。
	after, err := h.svc.Driver(ctx, h.accID)
	if err != nil {
		t.Fatalf("重授权后取驱动实例失败: %v", err)
	}
	if before == after {
		t.Fatal("驱动缓存未失效：重授权后仍是同一个实例（旧 cookie 会继续被使用）")
	}

	// ④ 会话单次有效：重放同一 sessionId → 已消费即销毁，表现为"不存在"（404）。
	// 这里刻意**不**用 401：如果重放返回 401，等于告诉调用方"这个 id 曾经有效"
	// （会话存在但授权未完成），属于不必要的信息泄露；POST /accounts 的既有
	// 收口口径也是 404，两条链路保持一致。
	rec = h.do(http.MethodPost, path, map[string]any{"authSessionId": session})
	trace(t, rec, http.MethodPost, path)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("重放已消费会话应 404（会话已销毁），实际 %d: %s", rec.Code, rec.Body.String())
	}

	// ⑤ 缺 authSessionId → 400。
	rec = h.do(http.MethodPost, path, map[string]any{})
	trace(t, rec, http.MethodPost, path)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 authSessionId 应 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// authorizeSession 启动一个扫码会话并轮询到 authorized，返回 sessionId。
func authorizeSession(h *apiHarness, alias string) string {
	h.t.Helper()
	rec := h.do(http.MethodPost, "/api/v1/auth/sessions", map[string]any{
		"driveId": "mock", "alias": alias, "extra": map[string]string{},
	})
	h.mustStatus(rec, http.StatusOK)
	id := h.dataField(rec, "sessionId").(string)
	// pending → scanned → authorized（每次 GET 推进一步）。
	for _, want := range []string{"pending", "scanned", "authorized"} {
		rec = h.do(http.MethodGet, "/api/v1/auth/sessions/"+id, nil)
		h.mustStatus(rec, http.StatusOK)
		if got := h.dataField(rec, "status"); got != want {
			h.t.Fatalf("会话状态 = %v，期望 %s", got, want)
		}
	}
	return id
}

// ---- B6 深度诊断 ----

// TestDiagnoseEndpoint 覆盖：189 账号真实探针链路（本地 fake 云端）/ 凭证不外泄 /
// 同账号 30s 内第二次 → 429 + Retry-After / 非 189 驱动 → 501。
func TestDiagnoseEndpoint(t *testing.T) {
	cloud := newFake189Cloud(t)
	defer cloud.Close()

	h := newHarness(t, harnessOptions{diag189: service.Diag189Config{Endpoints: cloud.Endpoints()}})
	registerVariant(t, h, "189", func() driver.Driver { return mock.New(mock.Options{}) })

	// 天翼 Web 接入：凭证就是 cookie 串。
	acc189 := createAccount(t, h, "189", "ty-acc", map[string]string{"cookie": "SSON=SECRET-SSON; GUID=SECRET-GUID"})

	path := "/api/v1/accounts/" + acc189 + "/diagnose"
	rec := h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	data := h.mustStatus(rec, http.StatusOK)

	var out struct {
		AccountID string              `json:"accountId"`
		Verdict   string              `json:"verdict"`
		ExitCode  int                 `json:"exitCode"`
		Report    *service.DiagReport `json:"report"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("诊断响应解析失败: %v\n%s", err, data)
	}
	if out.AccountID != acc189 || out.Verdict != service.DiagVerdictOK || out.ExitCode != service.DiagExitOK {
		t.Fatalf("诊断结论异常: %+v", out)
	}
	if out.Report == nil || len(out.Report.Checks) != 3 {
		t.Fatalf("诊断探针数异常: %+v", out.Report)
	}
	if !out.Report.Checks[2].Reference {
		t.Fatal("login_url_reference 必须标记为 reference（不参与结论）")
	}
	if got := out.Report.CredentialNames; len(got) != 2 || got[0] != "SSON" || got[1] != "GUID" {
		t.Fatalf("凭证键名 = %v，期望 [SSON GUID]", got)
	}
	// 报告里绝不能出现凭证**值**。
	for _, secret := range []string{"SECRET-SSON", "SECRET-GUID"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("诊断响应泄漏凭证值 %s: %s", secret, data)
		}
	}
	// 三次探针必须真的打到 fake 云端。
	if got := cloud.hits(); got != 3 {
		t.Fatalf("云端收到 %d 次探针，期望 3 次（web_main / api / login_ref）", got)
	}

	// ② 同账号立刻再诊断 → 429 + Retry-After。
	rec = h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("第二次诊断应 429，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if hdr := rec.Header().Get("Retry-After"); hdr == "" {
		t.Fatal("429 响应缺少 Retry-After 头")
	}
	if code := h.dataCode(rec); code != string(model.CodeLimitRate429) {
		t.Fatalf("错误码 = %s，期望 LIMIT_RATE_429", code)
	}

	// ③ 非天翼驱动 → 501（深度诊断判据是 189 专有的）。
	path = "/api/v1/accounts/" + h.accID + "/diagnose"
	rec = h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("非 189 驱动应 501，实际 %d: %s", rec.Code, rec.Body.String())
	}
	// ③' 这类失败**没有请求云端**，不该吃掉 30 秒配额：
	// 立刻再点一次仍应是 501（而不是 429 把真正的原因盖掉）。
	rec = h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("未请求云端的失败不应占用限流额度，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// fake189Cloud 是本地假天翼云端（三个探针端点）。
type fake189Cloud struct {
	srv *httptest.Server
	mu  sync.Mutex
	n   int
}

// newFake189Cloud 起一个"一切正常"的假云端。
func newFake189Cloud(t *testing.T) *fake189Cloud {
	t.Helper()
	c := &fake189Cloud{}
	mux := http.NewServeMux()
	count := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			c.mu.Lock()
			c.n++
			c.mu.Unlock()
			next(w, r)
		}
	}
	// 主判据：200 且页面不含登录页特征。
	mux.HandleFunc("/web/main", count(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html><body>网盘首页</body></html>"))
	}))
	// API 判据：必须含 sizeInfo 且不含 InvalidSessionKey。
	mux.HandleFunc("/api/portal/getUserSizeInfo.action", count(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"sizeInfo":{"totalSize":1024,"usedSize":512}}`))
	}))
	// 参考项：现版本无论是否登录都 302。
	mux.HandleFunc("/api/portal/loginUrl.action", count(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/login", http.StatusFound)
	}))
	c.srv = httptest.NewServer(mux)
	t.Cleanup(c.srv.Close)
	return c
}

// Endpoints 把假云端地址映射成诊断端点（PC 通道留空 → 用默认值，本用例不走）。
func (c *fake189Cloud) Endpoints() service.Diag189Endpoints {
	return service.Diag189Endpoints{
		WebMain:  c.srv.URL + "/web/main",
		APIProbe: c.srv.URL + "/api/portal/getUserSizeInfo.action",
		LoginRef: c.srv.URL + "/api/portal/loginUrl.action",
	}
}

// hits 返回累计探针请求数。
func (c *fake189Cloud) hits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// Close 关闭假云端。
func (c *fake189Cloud) Close() { c.srv.Close() }

// ---- B7 重置熔断 ----

// TestResetBreakerEndpoint 覆盖：有实例时 reset=1 且清掉连击 / 云控驱动无实例
// 时 reset=0 仍 200 / 未知 driveId → 404。
func TestResetBreakerEndpoint(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	ctx := context.Background()

	// 变体：Stat 必 panic，用来把熔断连击涨到 1。
	registerVariant(t, h, "mockpanic", func() driver.Driver {
		return mock.New(mock.Options{Faults: []mock.Fault{{Method: "Stat", Panic: true}}})
	})
	// 变体：只存在于目录，永不实例化 → reset=0 分支。
	registerVariant(t, h, "mockidle", func() driver.Driver { return mock.New(mock.Options{}) })

	panicAcc := createAccount(t, h, "mockpanic", "panic-acc", map[string]string{"user": "u", "pass": "p"})
	d, err := h.svc.Driver(ctx, panicAcc)
	if err != nil {
		t.Fatalf("取驱动实例失败: %v", err)
	}
	// 触发一次 panic（被 Guard 兜住 → 连击 +1，进程不死）。
	if _, statErr := d.Stat(ctx, model.CloudPath{Drive: "mockpanic", Account: panicAcc, RelPath: "a.txt"}); statErr == nil {
		t.Fatal("预期 Stat 触发 DRIVER_PANIC，实际成功")
	} else if code := model.CodeOf(statErr); code != model.CodeDriverPanic {
		t.Fatalf("Stat 错误码 = %s，期望 DRIVER_PANIC", code)
	}
	if st, streak, ok := driver.BreakerState(d); !ok || streak != 1 || st == "closed" {
		t.Fatalf("触发后熔断状态异常: state=%s streak=%d ok=%v", st, streak, ok)
	}

	// ① 有实例：reset=1，连击归零，状态回到 closed。
	path := "/api/v1/drivers/mockpanic/reset-breaker"
	rec := h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	data := h.mustStatus(rec, http.StatusOK)
	var res struct {
		DriveID      string `json:"driveId"`
		Reset        int    `json:"reset"`
		PanicCount   int    `json:"panicCount"`
		BreakerState string `json:"breakerState"`
		Note         string `json:"note"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("重置响应解析失败: %v\n%s", err, data)
	}
	if res.DriveID != "mockpanic" || res.Reset != 1 || res.PanicCount != 1 || res.BreakerState != "closed" {
		t.Fatalf("重置结果异常: %+v", res)
	}
	// 真的清掉了：实例上的连击归零。
	if st, streak, ok := driver.BreakerState(d); !ok || streak != 0 || st != "closed" {
		t.Fatalf("重置后熔断未清零: state=%s streak=%d ok=%v", st, streak, ok)
	}

	// ② 目录里有但无实例：reset=0 仍是 200（不是失败、不是 404）。
	path = "/api/v1/drivers/mockidle/reset-breaker"
	rec = h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	data = h.mustStatus(rec, http.StatusOK)
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("重置响应解析失败: %v\n%s", err, data)
	}
	if res.Reset != 0 || res.Note == "" {
		t.Fatalf("无实例时应 reset=0 且带解释: %+v", res)
	}

	// ③ 未知驱动 → 404。
	path = "/api/v1/drivers/nope/reset-breaker"
	rec = h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知驱动应 404，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// ④ GET 方法不被接受（只注册了 POST）。
	path = "/api/v1/drivers/mockpanic/reset-breaker"
	rec = h.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应 405，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// dataCode 取错误响应壳里的 code 字段（成功响应时返回空串）。
func (a *apiHarness) dataCode(rec *httptest.ResponseRecorder) string {
	a.t.Helper()
	code, _ := a.env(rec)
	if s, ok := code.(string); ok {
		return s
	}
	return ""
}
