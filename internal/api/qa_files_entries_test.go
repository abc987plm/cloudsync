// qa_files_entries_test.go：`GET /files` 空目录 entries 形状的**独立取证**（V4）。
//
// 与 engineer 的 files_entries_normalize_test.go 的差别（交叉验证，不是重复）：
//   - 他的用例只覆盖"驱动返回 Entries == nil"一条分支；
//   - 本文件额外覆盖 `res == nil`（驱动返回 (nil, nil)）这条兜底分支 ——
//     该分支经 driver.Guard 是会**透传**的（见 driver/safecall.go 的 guarded.List：
//     只把 panic 转成错误，不把 (nil,nil) 转成错误），所以它真的可达；
//     修 bug 前这条路径是 handler 里 `res.Entries` 空指针 panic → 500。
//   - 再加一条"驱动本来就返回空切片"的正常路径，证明归一化没有把正常形态改坏。
//
// 断言方式：解码真实 JSON 后看 `entries` 的**字面量形态**（[] / null），
// 不用反射 —— 反射看到的是 Go 类型声明，看不到序列化后的值，上轮病根正是 tag 名/值形态。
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

// qaNilEntriesDir / qaNilResultDir 是两条要覆盖的"异常驱动形态"目录名。
const (
	qaNilEntriesDir = "qa-nil-entries" // List 返回 &ListResult{Total:-1}，Entries 为 nil
	qaNilResultDir  = "qa-nil-result"  // List 返回 (nil, nil)
	qaEmptyDir      = "qa-empty"       // 正常形态：Entries 是空切片
)

// qaShapeDriver 在 mock 驱动之上模拟三种 List 返回形态（其余路径透传）。
type qaShapeDriver struct {
	*mock.Driver
}

// List 按目录名分派形态；其它目录走真实 mock 实现。
func (d *qaShapeDriver) List(ctx context.Context, p model.CloudPath,
	page model.Page) (*model.ListResult, error) {
	switch p.RelPath {
	case qaNilEntriesDir:
		return &model.ListResult{Total: -1}, nil // Entries 故意留 nil
	case qaNilResultDir:
		return nil, nil // 触发 handler 的 res == nil 兜底
	}
	return d.Driver.List(ctx, p, page)
}

// newQAShapeAPI 装配真实 SQLite + secret + service + 中间件栈，驱动换成 qaShapeDriver。
func newQAShapeAPI(t *testing.T) http.Handler {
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
		return &qaShapeDriver{Driver: mock.New(mock.Options{InitialFiles: []mock.SeedFile{
			{Path: qaNilEntriesDir + "/"},
			{Path: qaNilResultDir + "/"},
			{Path: qaEmptyDir + "/"},
		}})}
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
	h := New(Options{Services: svc}).Handler()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts",
		strings.NewReader(`{"driveId":"mock","alias":"acc1",`+
			`"credentials":{"user":"u","pass":"p"}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSD-Request", "1")
	req.Header.Set("Origin", "http://localhost:5244")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置账号失败: %d %s", rec.Code, rec.Body.String())
	}
	return h
}

// assertEntriesIsEmptyArray 发请求并断言响应体字面量含 `"entries":[]`。
func assertEntriesIsEmptyArray(t *testing.T, h http.Handler, dir string) {
	t.Helper()
	target := "/api/v1/files?path=" + url.QueryEscape("/mock/acc1/"+dir)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("[%s] 状态码 = %d，期望 200（兜底分支若 panic 会变 500）；响应体：%s",
			dir, rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// ① 解真实 JSON 判形态：entries 必须是数组且长度 0（null 会解成 nil 切片）。
	var env struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("[%s] 响应不是合法 JSON：%v\n%s", dir, err, body)
	}
	raw, ok := env.Data["entries"]
	if !ok {
		t.Fatalf("[%s] data 缺 entries 字段：%s", dir, body)
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("[%s] entries 不是数组（值 = %s）：%v", dir, raw, err)
	}
	if arr == nil {
		t.Fatalf("[%s] entries 是 null，契约要求空集合为 []：%s", dir, raw)
	}
	if len(arr) != 0 {
		t.Fatalf("[%s] entries 长度 = %d，期望 0：%s", dir, len(arr), raw)
	}

	// ② 字面量断言：直接看文本，避免"能解成空切片"掩盖 null。
	if !strings.Contains(body, `"entries":[]`) {
		t.Fatalf("[%s] 响应体未出现字面量 \"entries\":[]\n响应体：%s", dir, body)
	}
}

// TestQAEmptyDirEntriesIsLiteralEmptyArray 覆盖三种驱动返回形态：
// nil Entries / (nil,nil) / 正常空切片 —— 对外都必须是 `"entries":[]`。
func TestQAEmptyDirEntriesIsLiteralEmptyArray(t *testing.T) {
	h := newQAShapeAPI(t)
	for _, dir := range []string{qaNilEntriesDir, qaNilResultDir, qaEmptyDir} {
		t.Run(dir, func(t *testing.T) {
			assertEntriesIsEmptyArray(t, h, dir)
		})
	}
}
