package l1

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/hydrate"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

type dlStub struct {
	mu    sync.Mutex
	calls int
	body  []byte
}

func (d *dlStub) Download(_ context.Context, _ model.CloudPath, w io.Writer,
	_ driver.DownloadOptions) error {
	d.mu.Lock()
	d.calls++
	body := append([]byte(nil), d.body...)
	d.mu.Unlock()
	_, err := w.Write(body)
	return err
}

func (d *dlStub) DownloadRange(_ context.Context, _ model.CloudPath,
	_, _ int64, dst []byte) (int, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return copy(dst, d.body), nil
}

func (d *dlStub) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

type engineStub struct{}

func (engineStub) Effective() string { return "l1" }

type driversStub struct{}

func (driversStub) Driver(context.Context, string) (driver.Driver, error) {
	return nil, model.ErrNotFound
}

func newGateFixture(t *testing.T) (*OpenGate, *dlStub, string) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(base, "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0",
		model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()); err != nil {
		t.Fatalf("写驱动失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{
		ID: "acc", DriveID: "mock", Alias: "gate",
	}); err != nil {
		t.Fatalf("建账号失败: %v", err)
	}
	cm, err := cache.NewManager(db.CacheEntries(), filepath.Join(base, "cache"),
		cache.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("建缓存失败: %v", err)
	}
	t.Cleanup(cm.Close)
	dl := &dlStub{body: []byte("hydrated-content")}
	mgr, err := hydrate.NewManager(hydrate.ManagerOptions{
		Store: db, Cache: cm, Drivers: driversStub{}, Engine: engineStub{},
		Gate: hydrate.NewGate(hydrate.DefaultGatePolicy(), nil), Workers: 2,
	})
	if err != nil {
		t.Fatalf("建回源管理器失败: %v", err)
	}
	mgr.Downloader = dl

	path := filepath.Join(base, "placeholder.bin")
	if err := os.WriteFile(path, []byte("original-content"), 0o600); err != nil {
		t.Fatalf("写占位文件失败: %v", err)
	}
	var released int
	gate := &OpenGate{
		Hydrator: mgr, Gate: hydrate.NewGate(hydrate.DefaultGatePolicy(), nil),
		ProcessName: func(uint32) (string, error) { return "explorer.exe", nil },
		Exclusive: func(string) (func() error, error) {
			return func() error { released++; return nil }, nil
		},
	}
	return gate, dl, path
}

// TestOpenGateSequence 断言提示 → 回源 → 可重开的顺序；
// FR-43-L1 的"≤2s 提示 / ≤5s 可读"在本环境只能验证打点顺序，真机计时尚未完成。
func TestOpenGateSequence(t *testing.T) {
	gate, dl, path := newGateFixture(t)
	req := hydrate.HydrateRequest{
		AccountID: "acc", CloudID: "cloud-1", Version: "v1", Size: int64(len(dl.body)),
	}
	if err := gate.Open(context.Background(), path, 4242, req); err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	events := gate.Events()
	if len(events) == 0 || events[0].Kind != "prompt" {
		t.Fatalf("首个打点必须为 prompt，实际 %+v", events)
	}
	for i, e := range events {
		if e.Kind == "hydrate_started" && i == 0 {
			t.Fatal("提示必须先于回源开始")
		}
		if e.Kind == "ready" && i != len(events)-1 {
			t.Fatal("ready 必须是最后一个打点")
		}
	}
	if dl.count() != 1 {
		t.Fatalf("回源次数 = %d，期望 1", dl.count())
	}
}

// TestOpenGateSuppressedLeavesFileUntouched 对应 T-20 ③：
// 杀软进程打开占位文件必须拿到失败，且不能留下一个"全 0 但大小正确"的文件。
func TestOpenGateSuppressedLeavesFileUntouched(t *testing.T) {
	gate, dl, path := newGateFixture(t)
	gate.ProcessName = func(uint32) (string, error) { return `C:\tools\MsMpEng.exe`, nil }
	gate.Gate.SetPolicy(hydrate.GatePolicy{
		QPS: 2, BytesPerHour: 200 << 20, DenyList: []string{"msmpeng.exe"},
	})
	req := hydrate.HydrateRequest{
		AccountID: "acc", CloudID: "cloud-2", Version: "v1", Size: int64(len(dl.body)),
	}
	err := gate.Open(context.Background(), path, 77, req)
	if err == nil {
		t.Fatal("黑名单进程被错误放行")
	}
	events := gate.Events()
	if len(events) != 1 || events[0].Kind != "suppressed" {
		t.Fatalf("打点 = %+v，期望仅 suppressed", events)
	}
	if dl.count() != 0 {
		t.Fatalf("黑名单触发了 %d 次回源", dl.count())
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "original-content" {
		t.Fatalf("被抑制的打开修改了文件内容: %q err=%v", content, err)
	}
}

// TestOpenGateExclusiveFailureIsExplicit 独占失败必须明确失败，
// 不能退化成"直接读稀疏文件"——那正是全 0 泄漏场景。
func TestOpenGateExclusiveFailureIsExplicit(t *testing.T) {
	gate, dl, path := newGateFixture(t)
	gate.Exclusive = func(string) (func() error, error) {
		return nil, os.ErrPermission
	}
	req := hydrate.HydrateRequest{
		AccountID: "acc", CloudID: "cloud-3", Version: "v1", Size: int64(len(dl.body)),
	}
	if err := gate.Open(context.Background(), path, 88, req); err == nil {
		t.Fatal("独占失败却返回成功")
	}
	if dl.count() != 0 {
		t.Fatalf("独占失败后仍回源 %d 次", dl.count())
	}
}
