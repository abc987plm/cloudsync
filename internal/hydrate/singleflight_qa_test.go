// SPDX-License-Identifier: AGPL-3.0-or-later
// singleflight_qa_test.go —— QA 独立取证：T-20 ① 的"5 并发只读 1 次回源"。
//
// 为什么需要这个用例：只断言"5 个 Task 指针相同"只能证明单飞表被复用，
// 证明不了驱动真的只被调 1 次（可能 Task 复用但每个读者各自下载）。
// 这里在 Download 入口放计数器 + 闸门，强制 5 个请求重叠，
// 在驱动边界断言调用次数 = 1，并用变异验证证明这条护栏抓得住 inflight 被移除的情况。
package hydrate

import (
	"context"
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

// qaFlightDownloader 在驱动 Download 入口计数；entered/gate 用来把并发窗口钉死，
// 避免"5 个请求其实串行执行"的假绿。
type qaFlightDownloader struct {
	mu      sync.Mutex
	calls   int
	body    []byte
	entered chan struct{}
	gate    chan struct{}
}

func (d *qaFlightDownloader) Download(_ context.Context, _ model.CloudPath, w io.Writer,
	_ driver.DownloadOptions) error {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	if d.entered != nil {
		d.entered <- struct{}{}
	}
	if d.gate != nil {
		<-d.gate
	}
	_, err := w.Write(d.body)
	return err
}

func (d *qaFlightDownloader) DownloadRange(_ context.Context, _ model.CloudPath,
	offset, length int64, dst []byte) (int, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	if d.entered != nil {
		d.entered <- struct{}{}
	}
	if d.gate != nil {
		<-d.gate
	}
	if offset >= int64(len(d.body)) {
		return 0, io.EOF
	}
	n := copy(dst, d.body[offset:min(offset+length, int64(len(d.body)))])
	return n, nil
}

func (d *qaFlightDownloader) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

type qaFlightEngine struct{}

func (qaFlightEngine) Effective() string { return "l1" }

type qaFlightDrivers struct{}

func (qaFlightDrivers) Driver(context.Context, string) (driver.Driver, error) {
	return nil, model.ErrNotFound
}

type qaFlightHarness struct {
	mgr *Manager
	dl  *qaFlightDownloader
	cm  *cache.Manager
	db  *sqlite.DB
}

// qaNewFlightHarness 用真实 sqlite + 真实 cache.Manager，只替换驱动面；
// Workers=8 保证变异场景（每次新建 Task）下 5 个下载都能同时进池而不被信号量饿死。
func qaNewFlightHarness(t *testing.T) *qaFlightHarness {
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
		ID: "qa-flight-acc", DriveID: "mock", Alias: "单飞QA",
	}); err != nil {
		t.Fatalf("建账号失败: %v", err)
	}
	cm, err := cache.NewManager(db.CacheEntries(), filepath.Join(base, "cache"),
		cache.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("建缓存管理器失败: %v", err)
	}
	t.Cleanup(cm.Close)
	body := []byte("qa-single-flight-payload-0123456789")
	dl := &qaFlightDownloader{body: body}
	mgr, err := NewManager(ManagerOptions{
		Store: db, Cache: cm, Drivers: qaFlightDrivers{}, Engine: qaFlightEngine{},
		Gate: NewGate(DefaultGatePolicy(), nil), Workers: 8,
	})
	if err != nil {
		t.Fatalf("建回源管理器失败: %v", err)
	}
	mgr.Downloader = dl
	return &qaFlightHarness{mgr: mgr, dl: dl, cm: cm, db: db}
}

// TestQA_SingleFlightDriverDownloadCountIsOne 是 V3 的主取证：驱动 Download 恰好 1 次。
func TestQA_SingleFlightDriverDownloadCountIsOne(t *testing.T) {
	h := qaNewFlightHarness(t)
	h.dl.entered = make(chan struct{}, 16)
	h.dl.gate = make(chan struct{})
	req := HydrateRequest{
		Path: "/cloud/qa/file.bin", AccountID: "qa-flight-acc",
		CloudID: "qa-flight-cloud", Version: "v1",
		Size: int64(len(h.dl.body)), Critical: true, ProcessName: "explorer.exe",
	}

	const n = 5
	type result struct {
		task *Task
		err  error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := h.mgr.Hydrate(context.Background(), req)
			results <- result{task: task, err: err}
		}()
	}

	// 等第一个驱动下载真正进入，证明 worker 已启动，而不是测了个空转。
	select {
	case <-h.dl.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("并发窗口内没有任何驱动 Download，测试未覆盖回源路径")
	}
	// Hydrate 本身只入队/复用，必须全部立刻返回；否则说明闸门或池把请求串行化了。
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("5 个 Hydrate 调用未能及时返回")
	}
	close(h.dl.gate)
	close(results)

	got := make([]result, 0, n)
	for r := range results {
		got = append(got, r)
	}
	if len(got) != n {
		t.Fatalf("收到 %d 个 Hydrate 结果，期望 %d", len(got), n)
	}

	// 先等任务跑完（变异场景可能部分失败，所以错误断言放到最后）。
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waitErrs := make([]error, 0, n)
	for _, r := range got {
		if r.task != nil {
			waitErrs = append(waitErrs, r.task.Wait(waitCtx))
		}
	}

	// ① 核心断言：在驱动 Download 入口计数，必须恰好 1 次。
	if calls := h.dl.count(); calls != 1 {
		t.Fatalf("驱动 Download 调用次数 = %d，期望 1（单飞失效：%d 个并发各自回源）", calls, n)
	}
	// ② 辅助断言：5 个读者拿到同一任务。
	for i := 1; i < len(got); i++ {
		if got[i].task != got[0].task {
			t.Fatalf("第 %d 个读者未复用单飞任务", i)
		}
	}
	// ③ 落盘内容必须是真实字节，不是全 0。
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	data, err := os.ReadFile(h.cm.Layout().DataPath(key))
	if err != nil || string(data) != string(h.dl.body) {
		t.Fatalf("回源内容 = %q，期望 %q（err=%v）", data, h.dl.body, err)
	}
	for _, err := range waitErrs {
		if err != nil {
			t.Fatalf("任务等待失败: %v", err)
		}
	}
	for _, r := range got {
		if r.err != nil {
			t.Fatalf("Hydrate 返回错误: %v", r.err)
		}
	}
}
