// handlers_test.go：账号/文件/传输三组 handler 的 API 级测试（T-09 验收）。
//
// 装配方式与生产一致但全部本地化：
//   - 真实 sqlite 索引库（modernc 纯 Go，落在 t.TempDir()）；
//   - 真实 secret.Store（DPAPI 凭证文件，落在 t.TempDir()）；
//   - mock 内存驱动（独立 Registry，不污染全局注册表）；
//   - 真实传输引擎（单线程 worker + 暂存盘），API 只发起请求，
//     验收"上传 202 → 引擎跑完 → 任务 done → 文件可见"的全链路。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	driverall "github.com/cloudsync/drive/internal/driver/all"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/store/sqlite"
	"github.com/cloudsync/drive/internal/transport"
)

// apiHarness 是一套完整装配的 API 测试环境。
type apiHarness struct {
	t     *testing.T
	s     *Server
	svc   *service.Service
	h     http.Handler
	dir   string
	alias string
	accID string
}

// harnessOptions 是装配参数。
type harnessOptions struct {
	// slowDownload 为 true 时，mock 驱动的 Download 每次先睡 3s（取消测试用）。
	slowDownload bool
	// fullCatalog 为 true 时在测试注册表上追加驱动目录候选池（T-40：
	// 76 元数据桩 + mock = 77 行目录；隔离注册表，不污染全局）。
	fullCatalog bool
	// authFlow 为 true 时注册带扫码会话的 fake 驱动（授权端点测试用）。
	authFlow bool
	// diag189 覆盖 189 深度诊断的端点（零值 = 生产地址；测试必须注入
	// httptest 地址，否则会真的打外网）。
	diag189 service.Diag189Config
}

// newHarness 构造环境并预置一个别名 acc1 的 mock 账号（经真实 CreateAccount 流程）。
func newHarness(t *testing.T, opt harnessOptions) *apiHarness {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	secrets, err := secret.Open(filepath.Join(dir, "secrets.dat"))
	if err != nil {
		t.Fatalf("打开凭证库失败: %v", err)
	}

	reg := driver.NewRegistry()
	desc := mock.Descriptor()
	if opt.slowDownload {
		desc.Factory = func() driver.Driver {
			return mock.New(mock.Options{Faults: []mock.Fault{{Method: "Download", Sleep: 3 * time.Second}}})
		}
	}
	if opt.authFlow {
		// 授权会话测试替换 mock 工厂为带扫码会话的 fake（api 包内定义）。
		desc = authFlowDescriptor()
	}
	if err := reg.RegisterDescriptor(desc); err != nil {
		t.Fatalf("注册 mock 驱动失败: %v", err)
	}
	if opt.fullCatalog {
		if err := driverall.RegisterCatalog(reg); err != nil {
			t.Fatalf("注册驱动目录候选池失败: %v", err)
		}
	}

	spool := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatalf("创建暂存目录失败: %v", err)
	}
	svc, err := service.New(service.Options{
		Store: db, Secrets: secrets, Registry: reg, SpoolDir: spool,
		Diag189: opt.diag189,
	})
	if err != nil {
		t.Fatalf("构造服务层失败: %v", err)
	}

	eng, err := transport.New(transport.Options{
		Store: db, Drivers: svc,
		ProgressTick: 50 * time.Millisecond, RetryBase: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("构造传输引擎失败: %v", err)
	}
	svc.SetEngine(eng)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("启动传输引擎失败: %v", err)
	}
	svc.EventLoop(ctx) // 消费引擎事件 + 清理暂存盘（否则事件通道会被灌满丢帧）
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })

	h := &apiHarness{t: t, svc: svc, dir: dir, alias: "acc1"}
	h.s = New(Options{Services: svc})
	h.h = h.s.Handler()

	// 预置账号（走真实 API：创建校验 → 落库 → 凭证分离）。
	rec := h.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "acc1", "credentials": map[string]string{"user": "u", "pass": "p"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置账号失败: %d %s", rec.Code, rec.Body.String())
	}
	h.accID = h.dataField(rec, "id").(string)
	return h
}

// do 发一个请求并返回记录器。非 GET 自动带 X-CSD-Request；body 支持
// any JSON 值 / []byte 原始体 / nil。
func (a *apiHarness) do(method, target string, body any) *httptest.ResponseRecorder {
	a.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			a.t.Fatalf("序列化请求体失败: %v", err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, rd)
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("X-CSD-Request", "1")
		req.Header.Set("Origin", "http://localhost:5244")
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec
}

// env 解析响应壳，返回 (code, data)。
func (a *apiHarness) env(rec *httptest.ResponseRecorder) (any, json.RawMessage) {
	a.t.Helper()
	e := decodeEnvelope(a.t, rec.Body.String())
	return e.Code, e.Data
}

// mustStatus 断言状态码并返回 data。
func (a *apiHarness) mustStatus(rec *httptest.ResponseRecorder, want int) json.RawMessage {
	a.t.Helper()
	if rec.Code != want {
		a.t.Fatalf("状态码 = %d，期望 %d：%s", rec.Code, want, rec.Body.String())
	}
	_, data := a.env(rec)
	return data
}

// dataField 从 data（对象）里取字段。
func (a *apiHarness) dataField(rec *httptest.ResponseRecorder, key string) any {
	a.t.Helper()
	_, data := a.env(rec)
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		a.t.Fatalf("data 不是对象: %v\n%s", err, data)
	}
	return m[key]
}

// waitTransferState 轮询任务直到进入期望终态（单线程引擎 + 200ms 攒批提交，需轮询）。
func (a *apiHarness) waitTransferState(id string, want model.TransferState, timeout time.Duration) *model.TransferTask {
	a.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		rec := a.do(http.MethodGet, "/api/v1/transfers/"+id, nil)
		if rec.Code == http.StatusOK {
			var task model.TransferTask
			_, data := a.env(rec)
			if err := json.Unmarshal(data, &task); err == nil && task.State == want {
				return &task
			}
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("等待任务 %s 进入 %s 超时（最后一次: %d %s）", id, want, rec.Code, rec.Body.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// vpath 构造虚拟路径 "/mock/<alias>/<rel>"。
func (a *apiHarness) vpath(rel string) string {
	return "/mock/" + a.alias + "/" + rel
}

// ---- 账号组 ----

// TestAccountCRUD 覆盖：列表驱动 → 创建 → 别名重复 400 → 查 → 改 → 改成重复别名 →
// 连通性测试 → 删除 → 404。凭证绝不回显。
func TestAccountCRUD(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	// GET /drivers：驱动目录里有 mock。
	data := a.mustStatus(a.do(http.MethodGet, "/api/v1/drivers", nil), http.StatusOK)
	if !strings.Contains(string(data), `"mock"`) {
		t.Fatalf("驱动目录缺 mock: %s", data)
	}

	// GET /accounts：预置的 acc1 在列。
	data = a.mustStatus(a.do(http.MethodGet, "/api/v1/accounts", nil), http.StatusOK)
	if !strings.Contains(string(data), `"acc1"`) {
		t.Fatalf("账号列表缺 acc1: %s", data)
	}

	// 创建第二个账号。
	rec := a.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "acc2",
	})
	data = a.mustStatus(rec, http.StatusCreated)
	if !strings.Contains(string(data), `"id"`) {
		t.Fatalf("创建响应缺 id: %s", data)
	}
	acc2ID := a.dataField(rec, "id").(string)

	// 别名重复 → 400 PARAM_ALIAS_DUPLICATE。
	rec = a.do(http.MethodPost, "/api/v1/accounts", map[string]any{"driveId": "mock", "alias": "acc2"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("别名重复状态码 = %d", rec.Code)
	}
	if code, _ := a.env(rec); code != string(model.CodeParamAliasDuplicate) {
		t.Fatalf("别名重复 code = %v", code)
	}

	// 未知驱动 → 拒绝（不允许落一个连不上的死账号）。
	rec = a.do(http.MethodPost, "/api/v1/accounts", map[string]any{"driveId": "no-such", "alias": "acc3"})
	if rec.Code == http.StatusCreated {
		t.Fatalf("未知驱动不应创建成功: %s", rec.Body.String())
	}
	if code, _ := a.env(rec); code != string(model.CodeDriverUnsupported) {
		t.Fatalf("未知驱动 code = %v", code)
	}

	// GET 单个账号；响应里绝不能出现凭证字段。
	rec = a.do(http.MethodGet, "/api/v1/accounts/"+a.accID, nil)
	data = a.mustStatus(rec, http.StatusOK)
	if strings.Contains(string(data), `"credentials"`) || strings.Contains(string(data), `"pass"`) {
		t.Fatalf("账号响应泄漏凭证: %s", data)
	}

	// GET 不存在的账号 → 404。
	if rec = a.do(http.MethodGet, "/api/v1/accounts/no-such-id", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号状态码 = %d", rec.Code)
	}

	// PATCH 改别名。
	rec = a.do(http.MethodPatch, "/api/v1/accounts/"+acc2ID, map[string]any{"alias": "acc2b"})
	data = a.mustStatus(rec, http.StatusOK)
	if !strings.Contains(string(data), `"acc2b"`) {
		t.Fatalf("改名未生效: %s", data)
	}
	// PATCH 改成已被占用的别名 → 400。
	rec = a.do(http.MethodPatch, "/api/v1/accounts/"+acc2ID, map[string]any{"alias": "acc1"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("改成重复别名状态码 = %d", rec.Code)
	}
	if code, _ := a.env(rec); code != string(model.CodeParamAliasDuplicate) {
		t.Fatalf("改成重复别名 code = %v", code)
	}

	// POST /accounts/{id}/test 连通性测试（mock Probe 必成功）。
	a.mustStatus(a.do(http.MethodPost, "/api/v1/accounts/"+acc2ID+"/test", nil), http.StatusOK)

	// DELETE → 204 → 再 GET 404。
	if rec = a.do(http.MethodDelete, "/api/v1/accounts/"+acc2ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("删除状态码 = %d", rec.Code)
	}
	if rec = a.do(http.MethodGet, "/api/v1/accounts/"+acc2ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("删除后 GET 状态码 = %d", rec.Code)
	}
}

// ---- 文件组 ----

// TestFilesMkdirListCursor 覆盖：建目录（含中文+空格名）→ 列目录 → 游标分页 → 非法路径 400。
func TestFilesMkdirListCursor(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	// mkdir：中文名 + 空格必须原样可用。
	rec := a.do(http.MethodPost, "/api/v1/files/mkdir", map[string]string{
		"path": a.vpath("中文 目录"),
	})
	data := a.mustStatus(rec, http.StatusCreated)
	if !strings.Contains(string(data), `"中文 目录"`) {
		t.Fatalf("mkdir 响应缺目录名: %s", data)
	}

	// mkdir 再建 4 个目录供分页测试。
	for _, n := range []string{"dir-a", "dir-b", "dir-c", "dir-d"} {
		a.mustStatus(a.do(http.MethodPost, "/api/v1/files/mkdir", map[string]string{
			"path": a.vpath(n),
		}), http.StatusCreated)
	}

	// 非法路径（只有 1 段）→ 400 PARAM_INVALID。
	rec = a.do(http.MethodGet, "/api/v1/files?path="+url.QueryEscape("/acc1"), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法路径状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	if code, _ := a.env(rec); code != string(model.CodeParamInvalid) {
		t.Fatalf("非法路径 code = %v", code)
	}

	// 列根目录，limit=2 → 2 条 + nextCursor + hasMore。
	rec = a.do(http.MethodGet, "/api/v1/files?path="+url.QueryEscape("/mock/acc1")+"&limit=2", nil)
	data = a.mustStatus(rec, http.StatusOK)
	var page1 struct {
		Entries    []model.CloudEntry `json:"entries"`
		NextCursor string             `json:"nextCursor"`
		HasMore    bool               `json:"hasMore"`
	}
	if err := json.Unmarshal(data, &page1); err != nil {
		t.Fatalf("列表响应解析失败: %v\n%s", err, data)
	}
	if len(page1.Entries) != 2 || page1.NextCursor == "" || !page1.HasMore {
		t.Fatalf("第一页异常: %+v", page1)
	}

	// 翻第二页：cursor 之后仍有条目，且没有重复。
	rec = a.do(http.MethodGet,
		"/api/v1/files?path="+url.QueryEscape("/mock/acc1")+"&limit=2&cursor="+url.QueryEscape(page1.NextCursor), nil)
	data = a.mustStatus(rec, http.StatusOK)
	var page2 struct {
		Entries []model.CloudEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &page2); err != nil {
		t.Fatalf("第二页解析失败: %v", err)
	}
	if len(page2.Entries) == 0 {
		t.Fatal("第二页为空")
	}
	for _, e1 := range page1.Entries {
		for _, e2 := range page2.Entries {
			if e1.Name == e2.Name {
				t.Fatalf("分页重复条目: %s", e1.Name)
			}
		}
	}

	// stat 中文目录 → isDir=true。
	rec = a.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(a.vpath("中文 目录")), nil)
	data = a.mustStatus(rec, http.StatusOK)
	if !strings.Contains(string(data), `"isDir":true`) {
		t.Fatalf("stat 响应异常: %s", data)
	}
}

// TestFilesUpload202 覆盖：raw body 上传 → 202 + taskId → 引擎跑完 → done → 文件可见。
func TestFilesUpload202(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	a.mustStatus(a.do(http.MethodPost, "/api/v1/files/mkdir", map[string]string{
		"path": a.vpath("docs"),
	}), http.StatusCreated)

	// 上传：0 字节体 + Content-Length=0 也必须受理（边界：空文件）。
	rec := a.do(http.MethodPost, "/api/v1/files/upload?path="+url.QueryEscape(a.vpath("docs/empty.txt")), []byte{})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("空文件上传状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	taskID := a.dataField(rec, "taskId")
	if taskID == nil || taskID.(string) == "" {
		t.Fatalf("上传响应缺 taskId: %s", rec.Body.String())
	}
	task := a.waitTransferState(taskID.(string), model.TransferDone, 10*time.Second)
	if task.Size != 0 {
		t.Fatalf("空文件任务 size = %d", task.Size)
	}

	// 常规上传。
	rec = a.do(http.MethodPost, "/api/v1/files/upload?path="+url.QueryEscape(a.vpath("docs/hello.txt")),
		[]byte("hello world"))
	data := a.mustStatus(rec, http.StatusAccepted)
	var resp struct {
		TaskID string `json:"taskId"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.TaskID == "" {
		t.Fatalf("上传响应异常: %v %s", err, data)
	}
	if resp.Status != "queued" {
		t.Fatalf("status = %q, 期望 queued", resp.Status)
	}
	a.waitTransferState(resp.TaskID, model.TransferDone, 10*time.Second)

	// 上传完成后文件必须在目录里可见。
	rec = a.do(http.MethodGet, "/api/v1/files?path="+url.QueryEscape(a.vpath("docs")), nil)
	data = a.mustStatus(rec, http.StatusOK)
	if !strings.Contains(string(data), `"hello.txt"`) || !strings.Contains(string(data), `"empty.txt"`) {
		t.Fatalf("目录列表缺上传文件: %s", data)
	}

	// 内容长度不符（声明与实际不一致）→ 拒绝。
	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/files/upload?path="+url.QueryEscape(a.vpath("docs/bad.txt")), bytes.NewReader([]byte("abc")))
	req.Header.Set("X-CSD-Request", "1")
	req.ContentLength = 99 // 谎报长度
	rec2 := httptest.NewRecorder()
	a.h.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("谎报长度状态码 = %d：%s", rec2.Code, rec2.Body.String())
	}

	// 缺 path → 400。
	if rec = a.do(http.MethodPost, "/api/v1/files/upload", []byte("abc")); rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 path 状态码 = %d", rec.Code)
	}
}

// ---- 传输组 ----

// TestTransfersListDetailCancel 覆盖：POST /transfers 建下载任务 → 列表/详情 →
// 取消排队任务 → canceled；未知任务 404；非法 kind 400。
func TestTransfersListDetailCancel(t *testing.T) {
	a := newHarness(t, harnessOptions{slowDownload: true})

	// 先上传一个文件供下载任务用（Upload 无故障注入，能正常跑完）。
	// 必须等待上传任务完成——下载依赖云端文件存在（原实现不等待，
	// 全量负载下引擎排队慢时下载任务会拿不到源文件，这是本次 flaky 的根因）。
	rec := a.do(http.MethodPost, "/api/v1/files/upload?path="+url.QueryEscape(a.vpath("src.bin")), []byte("download-me"))
	a.mustStatus(rec, http.StatusAccepted)
	upID := a.dataField(rec, "taskId").(string)
	a.waitTransferState(upID, model.TransferDone, 30*time.Second)

	// 非法 kind → 400（M1 只受理 download）。
	rec = a.do(http.MethodPost, "/api/v1/transfers", map[string]string{"kind": "upload", "path": a.vpath("src.bin"), "dstPath": filepath.Join(a.dir, "x.bin")})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 kind 状态码 = %d", rec.Code)
	}

	// 建下载任务 → 202 + taskId。
	dst := filepath.Join(a.dir, "out.bin")
	rec = a.do(http.MethodPost, "/api/v1/transfers", map[string]string{
		"kind": string(model.TransferDownload), "path": a.vpath("src.bin"), "dstPath": dst,
	})
	data := a.mustStatus(rec, http.StatusAccepted)
	var created struct {
		TaskID string `json:"taskId"`
	}
	if err := json.Unmarshal(data, &created); err != nil || created.TaskID == "" {
		t.Fatalf("建任务响应异常: %v %s", err, data)
	}

	// GET /transfers 列表含该任务。
	rec = a.do(http.MethodGet, "/api/v1/transfers?limit=10", nil)
	data = a.mustStatus(rec, http.StatusOK)
	if !strings.Contains(string(data), created.TaskID) {
		t.Fatalf("任务列表缺 %s: %s", created.TaskID, data)
	}

	// 未知任务 → 404。
	if rec = a.do(http.MethodGet, "/api/v1/transfers/no-such-task", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知任务状态码 = %d", rec.Code)
	}
	if rec = a.do(http.MethodPost, "/api/v1/transfers/no-such-task/cancel", nil); rec.Code == http.StatusOK {
		t.Fatal("取消未知任务不应成功")
	}

	// 取消任务：Download 有 3s 故障注入，任务必然还在跑/排队 → 取消成功 →
	// 终态 canceled（用户取消不可重试，避免"幽灵任务"复活）。
	// 等待预算 30s（T-16 flaky 加固：waitTransferState 本就是 deadline 轮询、
	// 条件满足即返回；全量负载下 3s 故障注入 + 引擎调度可能超出 10s 窗口）。
	a.mustStatus(a.do(http.MethodPost, "/api/v1/transfers/"+created.TaskID+"/cancel", nil), http.StatusOK)
	task := a.waitTransferState(created.TaskID, model.TransferCanceled, 30*time.Second)
	if task.ErrorCode != string(model.CodeNetCanceled) {
		t.Fatalf("取消任务错误码 = %q, 期望 %s", task.ErrorCode, model.CodeNetCanceled)
	}

	// 已结束的任务再取消 → 报错（不允许把终态任务复活）。
	if rec = a.do(http.MethodPost, "/api/v1/transfers/"+created.TaskID+"/cancel", nil); rec.Code == http.StatusOK {
		t.Fatal("重复取消已结束任务不应成功")
	}

	// 正常下载任务能跑完且落盘内容一致（验证 POST /transfers 的快乐路径）。
	dst2 := filepath.Join(a.dir, "out2.bin")
	rec = a.do(http.MethodPost, "/api/v1/transfers", map[string]string{
		"kind": string(model.TransferDownload), "path": a.vpath("src.bin"), "dstPath": dst2,
	})
	a.mustStatus(rec, http.StatusAccepted)
	id2 := a.dataField(rec, "taskId").(string)
	a.waitTransferState(id2, model.TransferDone, 30*time.Second)
	raw, err := os.ReadFile(dst2)
	if err != nil {
		t.Fatalf("下载产物缺失: %v", err)
	}
	if string(raw) != "download-me" {
		t.Fatalf("下载内容不符: %q", raw)
	}
}
