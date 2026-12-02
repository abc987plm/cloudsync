package hydrate

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// 测试替身：Downloader 只需 Download/DownloadRange 两个方法，
// 这样"5 并发只读 1 次"可以用计数器精确断言，而不依赖真实云端驱动。
type fakeDownloader struct {
	mu    sync.Mutex
	calls int
	body  []byte
	err   error
	delay time.Duration
}

func (f *fakeDownloader) Download(_ context.Context, _ model.CloudPath, w io.Writer,
	_ driver.DownloadOptions) error {
	f.mu.Lock()
	f.calls++
	body, err, delay := append([]byte(nil), f.body...), f.err, f.delay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if err != nil {
		return err
	}
	_, wErr := w.Write(body)
	return wErr
}

func (f *fakeDownloader) DownloadRange(_ context.Context, _ model.CloudPath,
	offset, length int64, dst []byte) (int, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if int(offset) >= len(f.body) {
		return 0, io.EOF
	}
	n := copy(dst, f.body[offset:min(offset+length, int64(len(f.body)))])
	return n, nil
}

func (f *fakeDownloader) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type stubEngine struct{ value string }

func (s stubEngine) Effective() string { return s.value }

type stubDrivers struct{}

func (stubDrivers) Driver(context.Context, string) (driver.Driver, error) {
	return nil, model.ErrNotFound
}

// hydrateHarness 用真实 sqlite + 真实 cache.Manager，只替换驱动面。
// 为什么不用纯 fake store：Reserve/Upsert 的原子换名必须与真实布局一致，
// 否则"失败不毁 .data"的断言会变成对假文件的空话。
type hydrateHarness struct {
	mgr  *Manager
	dl   *fakeDownloader
	db   *sqlite.DB
	cm   *cache.Manager
	root string
}

func newHydrateHarness(t *testing.T, engine string) *hydrateHarness {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(base, "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	caps := model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0", caps); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	acc := &model.Account{ID: "acc-hydrate", DriveID: "mock", Alias: "回源测试"}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	cm, err := cache.NewManager(db.CacheEntries(), filepath.Join(base, "cache"),
		cache.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("创建缓存管理器失败: %v", err)
	}
	t.Cleanup(cm.Close)
	dl := &fakeDownloader{body: []byte("hello-cloud-content")}
	mgr, err := NewManager(ManagerOptions{
		Store: db, Cache: cm, Drivers: stubDrivers{}, Engine: stubEngine{value: engine},
		Gate: NewGate(DefaultGatePolicy(), nil), Workers: 4,
	})
	if err != nil {
		t.Fatalf("创建 hydrate.Manager 失败: %v", err)
	}
	mgr.Downloader = dl
	return &hydrateHarness{mgr: mgr, dl: dl, db: db, cm: cm, root: base}
}

func testRequest(body []byte) HydrateRequest {
	return HydrateRequest{
		Path: "/cloud/acc/file.bin", AccountID: "acc-hydrate",
		CloudID: "file-1", Version: "v1", Size: int64(len(body)), Critical: true,
	}
}

// TestSingleFlightFiveReadersOneDownload 是 T-20 ①的硬判据：
// 5 个并发读者必须共享同一任务，云端只被回源 1 次；否则窄带宽场景会被放大 5 倍。
func TestSingleFlightFiveReadersOneDownload(t *testing.T) {
	h := newHydrateHarness(t, "l1")
	req := testRequest(h.dl.body)
	req.ProcessName = "explorer.exe"
	// 加一点延迟放大并发窗口，确保测试真的覆盖到重叠请求而不是串行侥幸。
	h.dl.delay = 20 * time.Millisecond

	const n = 5
	tasks := make([]*Task, n)
	errs := make([]error, n)
	wg := sync.WaitGroup{}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tasks[i], errs[i] = h.mgr.Hydrate(context.Background(), req)
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("第 %d 个读者 Hydrate 失败: %v", i, errs[i])
		}
		if tasks[i] != tasks[0] {
			t.Fatalf("第 %d 个读者没有复用单飞任务", i)
		}
	}
	for i := 0; i < n; i++ {
		if err := tasks[i].Wait(context.Background()); err != nil {
			t.Fatalf("第 %d 个读者等待失败: %v", i, err)
		}
	}
	if got := h.dl.count(); got != 1 {
		t.Fatalf("回源次数 = %d，期望 1（单飞失效）", got)
	}
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	data, err := os.ReadFile(h.cm.Layout().DataPath(key))
	if err != nil {
		t.Fatalf("读取回源结果失败: %v", err)
	}
	if string(data) != string(h.dl.body) {
		t.Fatalf("回源内容 = %q，期望 %q", data, h.dl.body)
	}
}

// TestGateBlacklistFailsWithoutZeros 对应 T-20 ③：
// 黑名单进程必须拿到明确失败，且绝不能产生一个"全 0 大小正确"的假占位文件。
func TestGateBlacklistFailsWithoutZeros(t *testing.T) {
	h := newHydrateHarness(t, "l1")
	req := testRequest(h.dl.body)
	req.Critical = true // 即使用户显式打开，黑名单也不放行
	req.ProcessName = `C:\tools\SCAN.EXE`
	h.mgr.gate.SetPolicy(GatePolicy{
		QPS: 2, BytesPerHour: 200 << 20, DenyList: []string{"scan.exe"},
	})
	task, err := h.mgr.Hydrate(context.Background(), req)
	if err == nil {
		t.Fatal("黑名单进程居然被放行")
	}
	if task == nil || task.Snapshot().State != TaskFailed {
		t.Fatalf("任务状态 = %+v，期望 failed", task)
	}
	if got := h.dl.count(); got != 0 {
		t.Fatalf("黑名单触发了 %d 次回源", got)
	}
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	for _, p := range []string{h.cm.Layout().DataPath(key), h.cm.Layout().PartPath(key)} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Fatalf("失败路径不应留下文件 %s（stat=%v）", p, statErr)
		}
	}
}

// TestFailedHydrateDoesNotDestroyExistingData 防止"下载失败把旧缓存删掉"：
// 旧 .data 是用户仍可读的内容，失败只能清理 .part。
func TestFailedHydrateDoesNotDestroyExistingData(t *testing.T) {
	h := newHydrateHarness(t, "l1")
	req := testRequest(h.dl.body)
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	dataPath := h.cm.Layout().DataPath(key)
	if err := os.MkdirAll(filepath.Dir(dataPath), 0o750); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(dataPath, []byte("old-valid-content"), 0o600); err != nil {
		t.Fatalf("写旧内容失败: %v", err)
	}
	now := time.Now().UnixMilli()
	if err := h.db.CacheEntries().Upsert(context.Background(), &model.CacheEntry{
		KeyHash: key, AccountID: req.AccountID, CloudID: req.CloudID, Version: req.Version,
		Size: 17, State: model.CacheUncached, StorePath: dataPath,
		BlockSize: model.DefaultBlockSize, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("写缓存条目失败: %v", err)
	}
	h.dl.err = fmt.Errorf("云端断开")
	task, err := h.mgr.Hydrate(context.Background(), req)
	if err != nil {
		t.Fatalf("Hydrate 返回错误: %v", err)
	}
	if err := task.Wait(context.Background()); err == nil {
		t.Fatal("下载失败的任务却成功了")
	}
	got, err := os.ReadFile(dataPath)
	if err != nil || string(got) != "old-valid-content" {
		t.Fatalf("旧内容被破坏: %q err=%v", got, err)
	}
}
