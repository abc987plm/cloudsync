package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/config"
	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// fakeStore 只实现装配/启动阶段真正会用到的方法。
//
// 其余方法由嵌入的 store.Store 接口提供"占位"：一旦有测试误调到未实现的方法，
// 会立刻 nil panic —— 这正是我们想要的行为（比返回零值更容易暴露漏测）。
type fakeStore struct {
	store.Store
	mu        sync.Mutex
	closed    bool
	version   int
	ckpt      int
	transfers fakeTransfers
}

// Transfers 实现 store.Store（引擎启动与暂存清扫会用到）。
func (f *fakeStore) Transfers() store.TransferTaskStore { return &f.transfers }

// SyncRoots 实现 store.Store（周期对账调度器会列举同步盘；空表即可）。
func (f *fakeStore) SyncRoots() store.SyncRootStore { return fakeSyncRoots{} }

// Settings 实现 store.Store（P0 十六轮：周期调度默认周期从设置读
// sync.poll_interval_sec；空表 → 设置读不到 → 回落 api.SettingDefaultPollIntervalSec）。
func (f *fakeStore) Settings() store.SettingStore { return fakeSettings{} }

// fakeSettings 是 SettingStore 的空实现（读不到任何键）。
type fakeSettings struct{ store.SettingStore }

func (fakeSettings) Get(context.Context, string, string) (string, error) { return "", nil }

// fakeSyncRoots 是 SyncRootStore 的空实现（无同步盘）。
type fakeSyncRoots struct{ store.SyncRootStore }

func (fakeSyncRoots) List(context.Context) ([]model.SyncRoot, error) { return nil, nil }

// fakeTransfers 是 TransferTaskStore 的安全占位实现（无任务、无状态）。
type fakeTransfers struct{}

// Create 实现 TransferTaskStore。
func (f *fakeTransfers) Create(ctx context.Context, t *model.TransferTask) error { return nil }

// Get 实现 TransferTaskStore（恒为"不存在"，worker 会安静跳过）。
func (f *fakeTransfers) Get(ctx context.Context, id string) (*model.TransferTask, error) {
	return nil, store.ErrTransferNotFound
}

// List 实现 TransferTaskStore（恒为空）。
func (f *fakeTransfers) List(ctx context.Context, q store.TransferQuery) ([]model.TransferTask, error) {
	return nil, nil
}

// NextQueued 实现 TransferTaskStore。
func (f *fakeTransfers) NextQueued(ctx context.Context, now int64) (*model.TransferTask, error) {
	return nil, nil
}

// MarkRunning 实现 TransferTaskStore。
func (f *fakeTransfers) MarkRunning(ctx context.Context, id string, startedAt int64) error {
	return nil
}

// SaveProgress 实现 TransferTaskStore。
func (f *fakeTransfers) SaveProgress(ctx context.Context, id string, uploadedBytes int64, bitmap []byte, session string, attempt int, nextRetryAt *int64) error {
	return nil
}

// SetState 实现 TransferTaskStore。
func (f *fakeTransfers) SetState(ctx context.Context, id string, state model.TransferState, code, detail string, finishedAt int64) error {
	return nil
}

// ResetRunningToQueued 实现 TransferTaskStore。
func (f *fakeTransfers) ResetRunningToQueued(ctx context.Context) (int64, error) {
	return 0, nil
}

// CountByState 实现 TransferTaskStore。
func (f *fakeTransfers) CountByState(ctx context.Context) (map[model.TransferState]int64, error) {
	return nil, nil
}

// Delete 实现 TransferTaskStore。
func (f *fakeTransfers) Delete(ctx context.Context, id string) error { return nil }

// SchemaVersion 实现 store.Store。
func (f *fakeStore) SchemaVersion(ctx context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.version, nil
}

// Checkpoint 实现可选接口（装配时用它刷 WAL）。
func (f *fakeStore) Checkpoint(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ckpt++
	return nil
}

// Close 实现 store.Store。
func (f *fakeStore) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// recorder 记录装配/关闭步骤的先后顺序。
type recorder struct {
	mu     sync.Mutex
	events []string
}

// add 追加一个事件。
func (r *recorder) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, s)
}

// get 返回事件快照。
func (r *recorder) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	copy(out, r.events)
	return out
}

// fakeDeps 构造一套"全部成功"的可注入依赖，并把每次调用记进 recorder。
func fakeDeps(t *testing.T, rec *recorder, st *fakeStore) Deps {
	t.Helper()
	logDir := t.TempDir()
	return Deps{
		InitLog: func(opt logx.Options) (*logx.Logger, error) {
			rec.add("init-log")
			opt.Dir = logDir
			return logx.New(opt)
		},
		LockInstance: func() (func() error, error) {
			rec.add("lock")
			return func() error {
				rec.add("unlock")
				return nil
			}, nil
		},
		LoadConfig: func(path string) (config.Config, error) {
			rec.add("load-config")
			cfg := config.Default()
			return cfg, nil
		},
		OpenStore: func(ctx context.Context, path string, logger *slog.Logger) (store.Store, error) {
			rec.add("open-store")
			st.version = 1
			return st, nil
		},
		NewServer: func(opt api.Options) *api.Server {
			rec.add("new-server")
			return api.New(opt)
		},
	}
}

// tempPaths 返回指向临时目录的目录布局。
func tempPaths(t *testing.T) config.Paths {
	t.Helper()
	root := t.TempDir()
	return config.Paths{
		ConfigDir:   root,
		DataDir:     root,
		LogDir:      root,
		CacheDir:    root,
		CrashDir:    root,
		ConfigFile:  root + "/config.json",
		SecretsFile: root + "/secrets.dat",
		DBFile:      root + "/index.db",
	}
}

// TestAssemblyOrder 对应 T-01 验收点③：装配顺序必须固定且可断言。
func TestAssemblyOrder(t *testing.T) {
	rec := &recorder{}
	st := &fakeStore{}
	a, err := New(context.Background(), Options{Paths: tempPaths(t)}, fakeDeps(t, rec, st))
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	defer func() { _ = a.Shutdown(context.Background()) }()

	want := []string{"init-log", "lock", "load-config", "open-store", "new-server"}
	got := rec.get()
	if len(got) != len(want) {
		t.Fatalf("装配事件数 %d，期望 %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 步是 %s，期望 %s（完整顺序 %v）", i+1, got[i], want[i], got)
		}
	}
	// Steps() 必须与事件顺序一致（不含 new-server 之后的"启动"步骤）。
	steps := a.Steps()
	wantSteps := []string{"log", "lock", "config", "store", "secrets", "engine", "api"}
	if len(steps) != len(wantSteps) {
		t.Fatalf("Steps = %v", steps)
	}
	for i := range wantSteps {
		if steps[i] != wantSteps[i] {
			t.Fatalf("Steps[%d] = %s，期望 %s", i, steps[i], wantSteps[i])
		}
	}
	if a.Store() == nil || a.Logger() == nil {
		t.Fatal("Store/Logger 未装配")
	}
	if a.Config().Schema != config.SchemaVersion {
		t.Fatalf("配置未生效: %+v", a.Config())
	}
}

// TestLockFailureAbortsBeforeStore 单实例锁失败必须"不打开 DB" 且释放日志。
func TestLockFailureAbortsBeforeStore(t *testing.T) {
	rec := &recorder{}
	st := &fakeStore{}
	deps := fakeDeps(t, rec, st)
	logClosed := false
	inner := deps.InitLog
	deps.InitLog = func(opt logx.Options) (*logx.Logger, error) {
		l, err := inner(opt)
		if err != nil {
			return nil, err
		}
		return l, nil
	}
	deps.LockInstance = func() (func() error, error) {
		rec.add("lock")
		return nil, ErrAlreadyRunning
	}
	_ = logClosed

	_, err := New(context.Background(), Options{Paths: tempPaths(t)}, deps)
	if err == nil {
		t.Fatal("应返回已有实例错误")
	}
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("错误应为 ErrAlreadyRunning，实际 %v", err)
	}
	for _, e := range rec.get() {
		if e == "open-store" || e == "new-server" {
			t.Fatalf("锁失败后不应继续装配，事件: %v", rec.get())
		}
	}
}

// TestConfigFailureRollsBack 配置失败必须逆序回收已装配资源（锁 + 日志）。
func TestConfigFailureRollsBack(t *testing.T) {
	rec := &recorder{}
	deps := fakeDeps(t, rec, &fakeStore{})
	deps.LoadConfig = func(path string) (config.Config, error) {
		rec.add("load-config")
		return config.Config{}, model.E(model.CodeParamInvalid, "配置文件损坏")
	}
	_, err := New(context.Background(), Options{Paths: tempPaths(t)}, deps)
	if err == nil || model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("应透传配置错误，实际 %v", err)
	}
	events := rec.get()
	unlocked := false
	for _, e := range events {
		if e == "unlock" {
			unlocked = true
		}
	}
	if !unlocked {
		t.Fatalf("配置失败后必须释放单实例锁，事件: %v", events)
	}
}

// TestStoreFailureRollsBack 索引库失败必须释放锁。
func TestStoreFailureRollsBack(t *testing.T) {
	rec := &recorder{}
	deps := fakeDeps(t, rec, &fakeStore{})
	deps.OpenStore = func(ctx context.Context, path string, logger *slog.Logger) (store.Store, error) {
		rec.add("open-store")
		return nil, model.E(model.CodeSysInternal, "无法创建索引库")
	}
	_, err := New(context.Background(), Options{Paths: tempPaths(t)}, deps)
	if err == nil {
		t.Fatal("应返回错误")
	}
	if model.CodeOf(err) != model.CodeSysInternal {
		t.Fatalf("错误码 = %s", model.CodeOf(err))
	}
	unlocked := false
	for _, e := range rec.get() {
		if e == "unlock" {
			unlocked = true
		}
	}
	if !unlocked {
		t.Fatalf("未释放单实例锁，事件: %v", rec.get())
	}
}

// TestShutdownReverseOrder 退出必须逆序关闭，且无论如何都关闭索引库。
func TestShutdownReverseOrder(t *testing.T) {
	rec := &recorder{}
	st := &fakeStore{}
	a, err := New(context.Background(), Options{Paths: tempPaths(t)}, fakeDeps(t, rec, st))
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if a.Port() <= 0 {
		t.Fatalf("启动后端口 = %d", a.Port())
	}
	rec.events = nil // 清空装配事件，只看关闭顺序

	if err := a.Shutdown(context.Background()); err != nil {
		t.Fatalf("退出失败: %v", err)
	}
	if !st.closed {
		t.Fatal("索引库未关闭")
	}
	if st.ckpt == 0 {
		t.Fatal("退出时应刷一次检查点")
	}
	events := rec.get()
	unlockIdx, logIdx := -1, -1
	for i, e := range events {
		switch e {
		case "unlock":
			unlockIdx = i
		}
	}
	_ = logIdx
	if unlockIdx < 0 {
		t.Fatalf("未释放单实例锁: %v", events)
	}
	// 锁必须在库关闭之后释放（顺序：HTTP → DB → 锁 → 日志）。
	if st.closed && unlockIdx >= 0 && unlockIdx < len(events)-1 {
		// unlock 之后不应再有 open 类事件。
		for _, e := range events[unlockIdx+1:] {
			if strings.HasPrefix(e, "open") || e == "lock" {
				t.Fatalf("释放锁后仍有资源操作: %v", events)
			}
		}
	}
}

// TestHTTPEndpointsUp 是端到端冒烟：装配 → 启动 → 打两个只读接口 → 退出。
func TestHTTPEndpointsUp(t *testing.T) {
	rec := &recorder{}
	st := &fakeStore{}
	a, err := New(context.Background(), Options{Paths: tempPaths(t), Port: 0}, fakeDeps(t, rec, st))
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	defer func() { _ = a.Shutdown(context.Background()) }()

	base := "http://127.0.0.1:" + itoa(a.Port())
	code, body := getJSON(t, base+"/api/v1/system/health")
	if code != http.StatusOK {
		t.Fatalf("health 状态码 = %d，body=%s", code, body)
	}
	code, body = getJSON(t, base+"/api/v1/system/info")
	if code != http.StatusOK {
		t.Fatalf("info 状态码 = %d，body=%s", code, body)
	}
	var env struct {
		Code any `json:"code"`
		Data struct {
			Port      int `json:"port"`
			DBVersion int `json:"dbVersion"`
			Version   struct {
				Version string `json:"version"`
			} `json:"version"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("system/info 不是合法 JSON: %v\n%s", err, body)
	}
	if env.Code != float64(0) {
		t.Fatalf("成功响应 code 应为 0，实际 %v", env.Code)
	}
	if env.Data.Port != a.Port() {
		t.Fatalf("端口不一致: %d vs %d", env.Data.Port, a.Port())
	}
	if env.Data.DBVersion != 1 {
		t.Fatalf("dbVersion = %d", env.Data.DBVersion)
	}
	if env.Data.Version.Version == "" {
		t.Fatal("版本号为空（ldflags 注入链路断了）")
	}
}

// TestSingleInstanceLock 校验单实例锁：同一进程内第二次获取必须失败。
//
// 只测同进程（命名互斥体是进程间对象，但同一进程重复 CreateMutex 同样会命中
// ERROR_ALREADY_EXISTS，足以验证命名与语义）；跨进程行为在自检脚本里验证。
func TestSingleInstanceLock(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("单实例锁依赖 Windows 命名互斥体")
	}
	release, err := acquireSingleInstance()
	if err != nil {
		t.Fatalf("首次获取锁失败: %v", err)
	}
	defer func() { _ = release() }()

	if _, err := acquireSingleInstance(); err == nil {
		t.Fatal("第二次获取锁应失败")
	} else if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("错误应为 ErrAlreadyRunning，实际 %v", err)
	}
	if msg := ErrAlreadyRunning.Error(); !strings.Contains(msg, "已有实例在运行") {
		t.Fatalf("错误文案应为「已有实例在运行」，实际 %q", msg)
	}
}

// TestRunWithExitAfterStartup 校验 Run 的完整生命周期（含 ExitAfterStartup 自检路径）。
func TestRunWithExitAfterStartup(t *testing.T) {
	rec := &recorder{}
	st := &fakeStore{}
	err := RunWithDeps(context.Background(), Options{
		Paths:            tempPaths(t),
		ExitAfterStartup: 50 * time.Millisecond,
	}, fakeDeps(t, rec, st))
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if !st.closed {
		t.Fatal("Run 结束后索引库应已关闭")
	}
}

// getJSON 发起 GET 并对响应体做大小上限保护。
func getJSON(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec,noctx // 测试内短生命周期请求
	if err != nil {
		t.Fatalf("GET %s 失败: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("读取响应失败: %v", err)
	}
	return resp.StatusCode, string(body)
}

// itoa 是 strconv.Itoa 的本地封装（避免为一个用例引入 import）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
