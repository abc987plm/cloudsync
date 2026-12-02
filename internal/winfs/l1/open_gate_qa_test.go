// SPDX-License-Identifier: AGPL-3.0-or-later
// open_gate_qa_test.go —— QA 独立取证：V6 L1 打开闸门的"先提示、后回源、拒绝明确失败、不泄漏全 0"。
//
// 为什么需要这个用例：现有 open_gate_test.go 只验打点顺序与占位文件不变，
// 没有验"白名单走完后真的拿到云端真实字节"，也没有验"被拒时连缓存数据文件都没生成"
// （那正是全 0 假数据可能出现的地方）。这里两条都取证。
//
// 边界声明：本闸门只覆盖 Shell/托盘可触达路径 + 短暂独占句柄，
// 纯 Go 无法拦截任意进程 CreateFile——open_gate.go:4-6 已明确写明，测试不声称全覆盖。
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

type qaGateDownloader struct {
	mu    sync.Mutex
	calls int
	body  []byte
}

func (d *qaGateDownloader) Download(_ context.Context, _ model.CloudPath, w io.Writer,
	_ driver.DownloadOptions) error {
	d.mu.Lock()
	d.calls++
	body := append([]byte(nil), d.body...)
	d.mu.Unlock()
	_, err := w.Write(body)
	return err
}

func (d *qaGateDownloader) DownloadRange(_ context.Context, _ model.CloudPath,
	_, _ int64, dst []byte) (int, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return copy(dst, d.body), nil
}

func (d *qaGateDownloader) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

type qaGateEngine struct{}

func (qaGateEngine) Effective() string { return "l1" }

type qaGateDrivers struct{}

func (qaGateDrivers) Driver(context.Context, string) (driver.Driver, error) {
	return nil, model.ErrNotFound
}

type qaGateFixture struct {
	gate *OpenGate
	dl   *qaGateDownloader
	cm   *cache.Manager
	path string
	body []byte
}

func qaNewGateFixture(t *testing.T) *qaGateFixture {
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
		ID: "qa-gate-acc", DriveID: "mock", Alias: "闸门QA",
	}); err != nil {
		t.Fatalf("建账号失败: %v", err)
	}
	cm, err := cache.NewManager(db.CacheEntries(), filepath.Join(base, "cache"),
		cache.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("建缓存失败: %v", err)
	}
	t.Cleanup(cm.Close)
	body := []byte("qa-gate-real-cloud-content-9876543210")
	dl := &qaGateDownloader{body: body}
	mgr, err := hydrate.NewManager(hydrate.ManagerOptions{
		Store: db, Cache: cm, Drivers: qaGateDrivers{}, Engine: qaGateEngine{},
		Gate: hydrate.NewGate(hydrate.DefaultGatePolicy(), nil), Workers: 4,
	})
	if err != nil {
		t.Fatalf("建回源管理器失败: %v", err)
	}
	mgr.Downloader = dl
	path := filepath.Join(base, "placeholder.bin")
	if err := os.WriteFile(path, []byte("original-placeholder-bytes"), 0o600); err != nil {
		t.Fatalf("写占位文件失败: %v", err)
	}
	gate := &OpenGate{
		Hydrator: mgr, Gate: hydrate.NewGate(hydrate.DefaultGatePolicy(), nil),
		ProcessName: func(uint32) (string, error) { return "explorer.exe", nil },
		Exclusive:   func(string) (func() error, error) { return func() error { return nil }, nil },
	}
	return &qaGateFixture{gate: gate, dl: dl, cm: cm, path: path, body: body}
}

// TestQA_OpenGateWhitelistGetsRealContent 断言白名单走完流程后拿到真实字节（不是全 0）。
func TestQA_OpenGateWhitelistGetsRealContent(t *testing.T) {
	f := qaNewGateFixture(t)
	f.gate.Gate.SetPolicy(hydrate.GatePolicy{
		QPS: 2, BytesPerHour: 200 << 20, AllowList: []string{"explorer.exe"},
	})
	req := hydrate.HydrateRequest{
		AccountID: "qa-gate-acc", CloudID: "qa-gate-cloud", Version: "v1",
		Size: int64(len(f.body)),
	}
	if err := f.gate.Open(context.Background(), f.path, 4242, req); err != nil {
		t.Fatalf("白名单打开失败: %v", err)
	}
	events := f.gate.Events()
	if len(events) == 0 || events[0].Kind != "prompt" {
		t.Fatalf("首个打点必须是 prompt（先提示）: %+v", events)
	}
	if events[len(events)-1].Kind != "ready" {
		t.Fatalf("最后打点必须是 ready（可重开）: %+v", events)
	}
	promptIdx, hydrateIdx := -1, -1
	for i, e := range events {
		if e.Kind == "prompt" && promptIdx < 0 {
			promptIdx = i
		}
		if e.Kind == "hydrate_started" && hydrateIdx < 0 {
			hydrateIdx = i
		}
	}
	if promptIdx < 0 || hydrateIdx < 0 || promptIdx >= hydrateIdx {
		t.Fatalf("必须先提示后回源: prompt=%d hydrate=%d events=%+v", promptIdx, hydrateIdx, events)
	}
	if got := f.dl.count(); got != 1 {
		t.Fatalf("驱动 Download 次数 = %d，期望 1", got)
	}
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	data, err := os.ReadFile(f.cm.Layout().DataPath(key))
	if err != nil || string(data) != string(f.body) {
		t.Fatalf("回源内容 = %q，期望真实内容 %q err=%v", data, f.body, err)
	}
	allZero := true
	for _, b := range data {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		t.Fatal("回源结果竟是全 0 数据")
	}
}

// TestQA_OpenGateBlacklistFailsExplicitlyWithoutZeroLeak 断言黑名单拿到明确失败且没有任何全 0 数据落盘。
func TestQA_OpenGateBlacklistFailsExplicitlyWithoutZeroLeak(t *testing.T) {
	f := qaNewGateFixture(t)
	f.gate.ProcessName = func(uint32) (string, error) { return `C:\tools\MsMpEng.exe`, nil }
	f.gate.Gate.SetPolicy(hydrate.GatePolicy{
		QPS: 2, BytesPerHour: 200 << 20, DenyList: []string{"msmpeng.exe"},
	})
	req := hydrate.HydrateRequest{
		AccountID: "qa-gate-acc", CloudID: "qa-deny-cloud", Version: "v1",
		Size: int64(len(f.body)),
	}
	err := f.gate.Open(context.Background(), f.path, 77, req)
	if err == nil {
		t.Fatal("黑名单进程被错误放行")
	}
	if code := model.CodeOf(err); code != model.CodePermDenied {
		t.Fatalf("失败错误码 = %s，期望 %s（明确失败）: %v", code, model.CodePermDenied, err)
	}
	events := f.gate.Events()
	if len(events) != 1 || events[0].Kind != "suppressed" {
		t.Fatalf("打点 = %+v，期望仅 suppressed", events)
	}
	if got := f.dl.count(); got != 0 {
		t.Fatalf("黑名单触发了 %d 次回源", got)
	}
	// 占位文件字节不能被改写。
	content, err := os.ReadFile(f.path)
	if err != nil || string(content) != "original-placeholder-bytes" {
		t.Fatalf("被拒打开修改了占位文件: %q err=%v", content, err)
	}
	// 关键：连缓存数据文件都不应生成，否则下次直读会拿到全 0。
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	for _, p := range []string{f.cm.Layout().DataPath(key), f.cm.Layout().PartPath(key)} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Fatalf("被拒打开却生成了文件 %s（可能全 0）: stat=%v", p, statErr)
		}
	}
}
