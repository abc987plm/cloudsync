// qa_limit_default_test.go：**默认页大小实测**（V3 / V4 的 API 侧取证）。
//
// 为什么要发真实 HTTP 请求而不是 grep `queryInt(r, "limit", 200, 1000)`：
// handler 的默认值只是"参数解析层"的一环，真正生效的页大小还要穿过
// service 与 store 的二次钳制（store 里 `limit <= 0 { limit = 100 }` 这类兜底
// 有多处）。只有造出 **> 100 条数据**，再不带 limit 参数请求、数返回条数，
// 才能证明"默认生效值到底是 100 还是 200"。
//
// 反向对照同样必要：`/sync-roots/{id}/states` 的契约自写 default:100
// （openapi 3114 附近），本轮**不应**被顺手改成 200 —— 这条用例就是防"顺手改"。
//
// 装配：真实 SQLite + 真实 secret + 真实 service + 真实中间件栈，
// 驱动用 mock（SeedCount 生成 250 个文件，供 /files 用）。数据行直接落库
// （建盘/建行校验已有专门用例锁定，这里只测"默认页大小"这一件事）。
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// qaSeededFiles 是 /files 用例的种子文件数（必须 > 200，才能分辨 200 与"更多"）。
const qaSeededFiles = 250

// qaSeededRows 是分页用例的行数：既要 > 100（分辨 100/200），又要 < 200
// （这样"默认 200"会一次全部返回，条数恰好等于行数，最直观）。
const qaSeededRows = 150

// qaEnv 是本文件专用的最小装配（不复用 handlers_test.go 的 apiHarness：
// 那条路径不支持注入 InitialFiles / SeedCount，而 /files 用例需要 250 个文件）。
type qaEnv struct {
	t     *testing.T
	h     http.Handler
	svc   *service.Service
	db    *sqlite.DB
	dir   string
	accID string
}

// newQAEnv 装配一套完整环境并预置一个 mock 账号。
func newQAEnv(t *testing.T) *qaEnv {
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
	desc.Factory = func() driver.Driver {
		return mock.New(mock.Options{SeedCount: qaSeededFiles})
	}
	if err := reg.RegisterDescriptor(desc); err != nil {
		t.Fatalf("注册驱动失败: %v", err)
	}

	spool := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatalf("创建暂存目录失败: %v", err)
	}
	svc, err := service.New(service.Options{Store: db, Secrets: secrets, Registry: reg, SpoolDir: spool})
	if err != nil {
		t.Fatalf("构造服务层失败: %v", err)
	}
	h := New(Options{Services: svc}).Handler()

	// 预置账号（走真实 CreateAccount 流程）。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts",
		strings.NewReader(`{"driveId":"mock","alias":"acc1","credentials":{"user":"u","pass":"p"}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSD-Request", "1")
	req.Header.Set("Origin", "http://localhost:5244")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置账号失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("账号响应不是合法 JSON: %v", err)
	}
	if created.Data.ID == "" {
		t.Fatalf("账号 ID 为空：%s", rec.Body.String())
	}
	return &qaEnv{t: t, h: h, svc: svc, db: db, dir: dir, accID: created.Data.ID}
}

// get 发一个 GET 并返回 (状态码, data 原始 JSON)。
func (e *qaEnv) get(target string) (int, json.RawMessage) {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET %s 状态码 = %d，期望 200；响应体：%s", target, rec.Code, rec.Body.String())
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		e.t.Fatalf("GET %s 响应不是合法 JSON：%v\n%s", target, err, rec.Body.String())
	}
	return rec.Code, env.Data
}

// countKey 解析 data 对象里的数组字段并返回其长度（解码真实 JSON，不用反射）。
func countKey(t *testing.T, data json.RawMessage, key string) int {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatalf("data 不是对象：%v，原始 data = %s", err, data)
	}
	raw, ok := obj[key]
	if !ok {
		t.Fatalf("data 缺字段 %q；实际 data = %s", key, data)
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("字段 %q 不是数组（值 = %s）：%v", key, raw, err)
	}
	if arr == nil {
		t.Fatalf("字段 %q 是 null，应为数组：%s", key, raw)
	}
	return len(arr)
}

// countArray 解析 data 本身就是数组的情形（/transfers）。
func countArray(t *testing.T, data json.RawMessage) int {
	t.Helper()
	var arr []json.RawMessage
	if err := json.Unmarshal(data, &arr); err != nil {
		t.Fatalf("data 不是数组：%v，原始 data = %s", err, data)
	}
	if arr == nil {
		t.Fatalf("data 是 null，应为数组：%s", data)
	}
	return len(arr)
}

// seedQARoot 直接落库一个同步盘（建盘校验由专门用例锁定，这里只提供分页所需的 row owner）。
func (e *qaEnv) seedQARoot(id string) {
	e.t.Helper()
	local := filepath.Join(e.dir, "qa-local-"+id)
	if err := os.MkdirAll(local, 0o755); err != nil {
		e.t.Fatalf("建本地目录失败: %v", err)
	}
	root := &model.SyncRoot{
		ID: id, AccountID: e.accID, CloudRelPath: "qa",
		LocalPath: local, Direction: model.DirBidir,
		DeletePolicy: model.DeleteMirror, State: model.SyncRootActive,
	}
	if err := e.db.SyncRoots().Create(context.Background(), root); err != nil {
		e.t.Fatalf("落库同步盘 %s 失败: %v", id, err)
	}
}

// TestQALimitDefaultsAreTwoHundred 断言 4 个"复用 openapi Limit(default:200)"端点的
// 默认页大小实际生效值是 200，并反向对照 /states 仍是 100。
//
// 每条端点都用"显式 limit=100 → 100 条"做了一次自证：如果数据没造够（<101 条），
// 显式 100 与默认值会给出同样的条数，用例就分不清 100 和 200 —— 那一步是必需的。
func TestQALimitDefaultsAreTwoHundred(t *testing.T) {
	e := newQAEnv(t)
	const rootID = "qa-root-1"
	e.seedQARoot(rootID)
	ctx := context.Background()

	// ---- 造数据 ----
	// ① sync_state 150 行（/sync-entries 与 /states 共用）。
	for i := 0; i < qaSeededRows; i++ {
		row := &model.SyncStateRow{
			SyncRootID: rootID, RelPath: fmt.Sprintf("f%03d.txt", i),
			SyncState: model.StateSynced, TransferState: model.SubIdle,
			CacheState: model.CacheCached, UpdatedAt: 1700000000000,
		}
		if err := e.db.SyncStates().Upsert(ctx, row); err != nil {
			t.Fatalf("落库状态行失败: %v", err)
		}
	}
	// ② conflicts 150 行（全部 open，created_at 递增保证游标可翻）。
	for i := 0; i < qaSeededRows; i++ {
		rec := &model.ConflictRecord{
			SyncRootID: rootID, RelPath: fmt.Sprintf("cf%03d.txt", i),
			GroupID: "g1", CreatedAt: int64(1700000000000 + i),
		}
		if err := e.db.Conflicts().Create(ctx, rec); err != nil {
			t.Fatalf("落库冲突行失败: %v", err)
		}
	}
	// ③ transfer_tasks 150 行（done：不会被引擎当成待执行任务捡走）。
	for i := 0; i < qaSeededRows; i++ {
		task := &model.TransferTask{
			ID: fmt.Sprintf("qa-task-%03d", i), Kind: model.TransferDownload,
			AccountID: e.accID, DriveID: mock.DriverID,
			SrcPath: "/mock/acc1/f.txt", DstPath: "f.txt",
			State: model.TransferDone, CreatedAt: int64(1700000000000 + i),
		}
		if err := e.db.Transfers().Create(ctx, task); err != nil {
			t.Fatalf("落库传输任务失败: %v", err)
		}
	}

	// ---- ① /files：默认 200（本轮未改，防回归）----
	// mock SeedCount 生成了 seed/file00000..file00249.txt 共 250 个。
	// 路径段用**别名**而不是账号 ID（CloudPath 的第二段是 alias，见 harness 里
	// 的 "/mock/acc1"）。
	filesPath := "/api/v1/files?path=" + "/mock/acc1/seed"
	_, data := e.get(filesPath)
	if n := countKey(t, data, "entries"); n != 200 {
		t.Fatalf("/files 不带 limit 时 entries = %d，期望 200（契约 default:200）", n)
	}
	_, data = e.get(filesPath + "&limit=100")
	if n := countKey(t, data, "entries"); n != 100 {
		t.Fatalf("/files?limit=100 时 entries = %d，期望 100（自证：数据充足、分页生效）", n)
	}

	// ---- ② /transfers：默认 200（本轮由 100 改为 200）----
	_, data = e.get("/api/v1/transfers")
	if n := countArray(t, data); n != qaSeededRows {
		t.Fatalf("/transfers 不带 limit 时返回 %d 条，期望 %d（默认页大小应为 200；"+
			"若得到 100 说明默认值仍是旧的 100）", n, qaSeededRows)
	}
	_, data = e.get("/api/v1/transfers?limit=100")
	if n := countArray(t, data); n != 100 {
		t.Fatalf("/transfers?limit=100 返回 %d 条，期望 100（自证）", n)
	}

	// ---- ③ /conflicts：默认 200（本轮由 100 改为 200）----
	_, data = e.get("/api/v1/conflicts")
	if n := countKey(t, data, "items"); n != qaSeededRows {
		t.Fatalf("/conflicts 不带 limit 时 items = %d，期望 %d（默认页大小应为 200）", n, qaSeededRows)
	}
	_, data = e.get("/api/v1/conflicts?limit=100")
	if n := countKey(t, data, "items"); n != 100 {
		t.Fatalf("/conflicts?limit=100 items = %d，期望 100（自证）", n)
	}

	// ---- ④ /sync-entries：默认 200（本轮由 100 改为 200）----
	// 形态 2（单盘）与形态 3（跨盘合并）都走同一个 limit，两条都验。
	_, data = e.get("/api/v1/sync-entries?syncRootId=" + rootID)
	if n := countKey(t, data, "items"); n != qaSeededRows {
		t.Fatalf("/sync-entries(单盘) 不带 limit 时 items = %d，期望 %d（默认页大小应为 200）",
			n, qaSeededRows)
	}
	_, data = e.get("/api/v1/sync-entries")
	if n := countKey(t, data, "items"); n != qaSeededRows {
		t.Fatalf("/sync-entries(跨盘) 不带 limit 时 items = %d，期望 %d（默认页大小应为 200）",
			n, qaSeededRows)
	}
	_, data = e.get("/api/v1/sync-entries?syncRootId=" + rootID + "&limit=100")
	if n := countKey(t, data, "items"); n != 100 {
		t.Fatalf("/sync-entries?limit=100 items = %d，期望 100（自证）", n)
	}

	// ---- ⑤ 反向对照 /sync-roots/{id}/states：必须仍是 100 ----
	// 该端点契约自写 default:100（openapi 3114 附近），不属于本轮 200 的口径。
	_, data = e.get("/api/v1/sync-roots/" + rootID + "/states")
	if n := countKey(t, data, "entries"); n != 100 {
		t.Fatalf("/sync-roots/{id}/states 不带 limit 时 entries = %d，期望 100"+
			"（契约自写 default:100，本轮不应被改成 200）", n)
	}
}
