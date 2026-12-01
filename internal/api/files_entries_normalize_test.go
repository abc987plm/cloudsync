// files_entries_normalize_test.go：**空目录 entries 形状锁**。
//
// 契约：`GET /files` 的 `data.entries` 是数组，空目录必须序列化为 `[]`，不得是 `null`。
// 病根：驱动层构造 `&model.ListResult{Total: ...}` 时 Entries 保持 nil（webdav 就是这样），
// 序列化出 `"entries": null`，调用方按数组解析直接炸。
//
// 修复口径：把"空集合必须是 []"的义务从各驱动收回到 handler 出口一处
// （handlers_files.go 的 handleListFiles）。本用例从 **HTTP 层**取证——只解真实 JSON
// 再判类型，不做任何 Go 结构体反射，这样才能真的抓到 `null`（反射看到的是声明，不是值）。
//
// 为什么不用现成的 mock 驱动取证：mock 的 List 用 `make([]model.CloudEntry, 0, n)`
// 构造，空目录天然是 `[]`，测不出回归。故此处包一层 nilEntriesDriver，显式模拟
// "驱动返回 Entries == nil" 这一真实形态。
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// nilEntriesDriver 在 mock 驱动之上模拟"空目录返回 Entries == nil"的驱动实现
// （webdav 等真实驱动的现有形态）。只对目标目录生效，其余路径透传，
// 避免影响账号创建流程里的任何探测调用。
type nilEntriesDriver struct {
	*mock.Driver
}

// nilEntriesRel 是返回 nil Entries 的目录（与种子保持一致）。
const nilEntriesRel = "emptydir"

// List 对目标目录返回 Entries == nil 的 ListResult，其余透传。
func (d *nilEntriesDriver) List(ctx context.Context, p model.CloudPath,
	page model.Page) (*model.ListResult, error) {
	if p.RelPath == nilEntriesRel {
		return &model.ListResult{Total: -1}, nil // Entries 故意保持 nil
	}
	return d.Driver.List(ctx, p, page)
}

// normEnvelope 是响应壳（只取 data，避免与其它测试文件的 shell 类型耦合）。
type normEnvelope struct {
	Code json.RawMessage `json:"code"`
	Data json.RawMessage `json:"data"`
}

// newNilEntriesAPI 装配一套最小环境：真实 SQLite + 真实 secret 库 + 真实 service 层 +
// 真实中间件栈，驱动换成 nilEntriesDriver。
func newNilEntriesAPI(t *testing.T) (http.Handler, string) {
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

	desc := mock.Descriptor()
	desc.Factory = func() driver.Driver {
		return &nilEntriesDriver{Driver: mock.New(mock.Options{
			InitialFiles: []mock.SeedFile{{Path: nilEntriesRel + "/"}},
		})}
	}
	reg := driver.NewRegistry()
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
	h := New(Options{Services: svc, Logger: newQALogger(&qaLogBuf{})}).Handler()

	// 预置账号（走真实 CreateAccount 流程）。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts",
		strings.NewReader(`{"driveId":"mock","alias":"acc1",`+
			`"credentials":{"user":"u","pass":"p"}}`))
	req.Header.Set("Content-Type", "application/json")
	// 写请求必须带 CSRF 头（与生产中间件栈一致，见 qaHarness.doWithHeaders）。
	req.Header.Set("X-CSD-Request", "1")
	req.Header.Set("Origin", "http://localhost:5244")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置账号失败: %d %s", rec.Code, rec.Body.String())
	}
	return h, "/mock/acc1"
}

// TestListFilesEmptyDirEntriesIsArray 断言空目录返回 `"entries": []`，而不是 `null`。
//
// 红了的含义：驱动返回 nil Entries 时 handler 没做归一化，契约（数组）被破坏。
func TestListFilesEmptyDirEntriesIsArray(t *testing.T) {
	h, root := newNilEntriesAPI(t)

	target := "/api/v1/files?path=" + url.QueryEscape(root+"/"+nilEntriesRel)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；响应体：%s", rec.Code, rec.Body.String())
	}

	var env normEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON：%v\n%s", err, rec.Body.String())
	}

	var data map[string]json.RawMessage
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("data 不是对象：%v，原始 data = %s", err, env.Data)
	}

	raw, ok := data["entries"]
	if !ok {
		t.Fatalf("data 缺 entries 字段；实际 data = %s", env.Data)
	}
	// ① 关键断言：必须是 JSON 数组，null / {} / 缺席都不合法。
	var arr []any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("entries 不是 JSON 数组（值 = %s）：%v；空集合必须是 []，不是 null", raw, err)
	}
	if arr == nil {
		t.Fatalf("entries 解出 null（原始 = %s）；空集合必须是 []，不是 null", raw)
	}
	if len(arr) != 0 {
		t.Fatalf("entries 条目数 = %d，期望 0：%s", len(arr), raw)
	}

	// ② 字面量断言：直接看 JSON 文本，避免"能解成空切片"掩盖 null。
	if body := rec.Body.String(); !strings.Contains(body, `"entries":[]`) {
		t.Fatalf("响应体未出现字面量 \"entries\":[]（契约要求空集合序列化为 []）\n响应体：%s", body)
	}
}
