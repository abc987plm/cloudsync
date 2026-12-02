package mount

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// 测试替身直接实现 store.MountStore：挂载生命周期的断言必须落在真实方法调用上
// （卸载只改 state、删除才删行），用嵌入接口会把漏调用伪装成成功。
type fakeMountStore struct {
	mu      sync.Mutex
	rows    map[string]model.Mount
	updates int
	deletes int
}

func newFakeMountStore() *fakeMountStore {
	return &fakeMountStore{rows: make(map[string]model.Mount)}
}

func (f *fakeMountStore) Upsert(_ context.Context, m *model.Mount) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[m.ID] = *m
	return nil
}

func (f *fakeMountStore) Get(_ context.Context, id string) (*model.Mount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[id]
	if !ok {
		return nil, model.E(model.CodeStoreNotFound, "不存在: %s", id)
	}
	return &row, nil
}

func (f *fakeMountStore) List(context.Context) ([]model.Mount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.Mount, 0, len(f.rows))
	for _, row := range f.rows {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeMountStore) UpdateState(_ context.Context, id string, st model.MountState,
	_ string, _, atMs int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[id]
	if !ok {
		return model.E(model.CodeStoreNotFound, "不存在: %s", id)
	}
	row.State = st
	row.UpdatedAt = atMs
	f.rows[id] = row
	f.updates++
	return nil
}

func (f *fakeMountStore) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, id)
	f.deletes++
	return nil
}

type fakeHost struct {
	letter     string
	unmountErr error
	unmountFn  func(context.Context) error
	waitDone   chan struct{}
	once       sync.Once
}

func newFakeHost(letter string) *fakeHost {
	return &fakeHost{letter: letter, waitDone: make(chan struct{})}
}

func (h *fakeHost) DriveLetter() string { return h.letter }

func (h *fakeHost) Unmount(ctx context.Context) error {
	if h.unmountFn != nil {
		return h.unmountFn(ctx)
	}
	h.once.Do(func() { close(h.waitDone) })
	return h.unmountErr
}

func (h *fakeHost) Wait() error {
	<-h.waitDone
	return h.unmountErr
}

type fakeChecker struct{ installed bool }

func (c fakeChecker) Installed() (bool, string, error) {
	return c.installed, "1.11.0", nil
}

type fakeFactory struct {
	mu    sync.Mutex
	hosts []*fakeHost
	calls int
	err   error
	delay time.Duration
}

func (f *fakeFactory) build(opt fsHostOptions) (Host, error) {
	f.mu.Lock()
	f.calls++
	err, delay := f.err, f.delay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if err != nil {
		return nil, err
	}
	h := newFakeHost(opt.DriveLetter)
	f.mu.Lock()
	f.hosts = append(f.hosts, h)
	f.mu.Unlock()
	return h, nil
}

func newTestManager(t *testing.T, installed bool, mask uint32) (*Manager, *fakeMountStore, *fakeFactory) {
	t.Helper()
	st := newFakeMountStore()
	f := &fakeFactory{}
	mgr, err := NewManager(ManagerOptions{
		Store: st, Factory: f.build, Checker: fakeChecker{installed: installed},
		Built: true, CacheRoot: t.TempDir(),
	})
	_ = mask
	if err != nil {
		t.Fatalf("构造管理器失败: %v", err)
	}
	mgr.letters = NewDriveLetters(func() (uint32, error) { return mask, nil })
	return mgr, st, f
}

func createReq(letter string) CreateRequest {
	return CreateRequest{
		AccountID: "acc-1", CloudRelPath: "docs", DriveLetter: letter,
		VolumeLabel: "Drive", Mode: "rw",
	}
}

// TestCreateMissingWinFsp 锁定契约 9 的 424：未装 WinFsp 是可判定的业务状态，
// 不能退化成 500 或"配置成功但挂载失败"。
func TestCreateMissingWinFsp(t *testing.T) {
	mgr, _, _ := newTestManager(t, false, 1<<2)
	_, err := mgr.Create(context.Background(), createReq("Y"))
	if model.CodeOf(err) != model.CodeSysWinFspMissing {
		t.Fatalf("错误码 = %s，期望 %s", model.CodeOf(err), model.CodeSysWinFspMissing)
	}
	if model.HTTPStatusOf(err) != 424 {
		t.Fatalf("HTTP 状态 = %d，期望 424", model.HTTPStatusOf(err))
	}
}

// TestMaxMounts 锁定契约 9 的 400（Q3 裁决后的最终值）：
// 第 9 个配置必须被拒，且不能占用盘符。
func TestMaxMounts(t *testing.T) {
	mgr, st, _ := newTestManager(t, true, 1<<2)
	now := time.Now().UnixMilli()
	for i := 0; i < MaxMounts; i++ {
		id := string(rune('a' + i))
		st.rows[id] = model.Mount{
			ID: id, DriveLetter: string(rune('D' + i)),
			State: model.MountMounted, CreatedAt: now, UpdatedAt: now,
		}
	}
	_, err := mgr.Create(context.Background(), createReq("Y"))
	if model.CodeOf(err) != model.CodeSysMaxMounts {
		t.Fatalf("错误码 = %s，期望 %s", model.CodeOf(err), model.CodeSysMaxMounts)
	}
	if model.HTTPStatusOf(err) != 400 {
		t.Fatalf("HTTP 状态 = %d，期望 400", model.HTTPStatusOf(err))
	}
}

// TestLetterInUse 验证 GetLogicalDrives 位掩码 + 保留盘过滤真的生效
// （只把主盘符判占用不够，fallback 也必须能接上）。
func TestLetterInUse(t *testing.T) {
	mgr, _, _ := newTestManager(t, true, 1<<2|1<<3) // C: + D: 占用
	_, err := mgr.Create(context.Background(), createReq("D"))
	if model.CodeOf(err) != model.CodeParamLetterInUse {
		t.Fatalf("错误码 = %s，期望 %s", model.CodeOf(err), model.CodeParamLetterInUse)
	}
	req := createReq("D")
	req.FallbackLetters = "y,z"
	row, err := mgr.Create(context.Background(), req)
	if err != nil {
		t.Fatalf("fallback 盘符应该可用: %v", err)
	}
	if row.DriveLetter != "Y" {
		t.Fatalf("选中盘符 = %s，期望 Y", row.DriveLetter)
	}
}

// TestUnmountKeepsConfig 是契约 14 的核心：卸载只改 state，
// 删行会让用户下次打开控制台时"配置消失"。
func TestUnmountKeepsConfig(t *testing.T) {
	mgr, st, _ := newTestManager(t, true, 1<<2)
	row, err := mgr.Create(context.Background(), createReq("Y"))
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if _, err := mgr.Mount(context.Background(), row.ID); err != nil {
		t.Fatalf("挂载失败: %v", err)
	}
	if _, err := mgr.Unmount(context.Background(), row.ID); err != nil {
		t.Fatalf("卸载失败: %v", err)
	}
	got, err := st.Get(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("卸载后配置行被删除: %v", err)
	}
	if got.State != model.MountUnmounted {
		t.Fatalf("卸载后状态 = %s，期望 unmounted", got.State)
	}
	if st.deletes != 0 {
		t.Fatalf("卸载调用了 %d 次 Delete", st.deletes)
	}
}

// TestUnmountStuck 锁定契约 12/14 的 500：5s 预算超时必须上抛，
// 不能静默把 live 会话删掉（那会留下一个实际仍挂载的盘）。
func TestUnmountStuck(t *testing.T) {
	mgr, _, f := newTestManager(t, true, 1<<2)
	mgr.unmountBudget = 30 * time.Millisecond
	row, err := mgr.Create(context.Background(), createReq("Z"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Mount(context.Background(), row.ID); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	host := f.hosts[0]
	f.mu.Unlock()
	host.unmountFn = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	_, err = mgr.Unmount(context.Background(), row.ID)
	if model.CodeOf(err) != model.CodeSysUnmountStuck {
		t.Fatalf("错误码 = %s，期望 %s", model.CodeOf(err), model.CodeSysUnmountStuck)
	}
	if model.HTTPStatusOf(err) != 500 {
		t.Fatalf("HTTP 状态 = %d，期望 500", model.HTTPStatusOf(err))
	}
}

// TestPatchWithinTwoSeconds 锁定模式切换 ≤2s 的预算分解（1.5s 卸载 + 0.5s 挂载）。
func TestPatchWithinTwoSeconds(t *testing.T) {
	mgr, st, f := newTestManager(t, true, 1<<2)
	f.delay = 5 * time.Millisecond
	row, err := mgr.Create(context.Background(), createReq("Y"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Mount(context.Background(), row.ID); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	mode := "ro"
	patched, err := mgr.Patch(context.Background(), row.ID, PatchRequest{Mode: mode})
	if err != nil {
		t.Fatalf("切换失败: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("切换耗时 %s 超过 2s", time.Since(start))
	}
	if patched.Mode != model.MountModeRO {
		t.Fatalf("模式 = %s，期望 ro", patched.Mode)
	}
	got, _ := st.Get(context.Background(), row.ID)
	if got.State != model.MountMounted {
		t.Fatalf("切换后状态 = %s，期望 mounted", got.State)
	}
}

// TestDeletePurgesAndRemoves 验证 DELETE 才删行，且 purgeCache 钩子真的被调用。
func TestDeletePurgesAndRemoves(t *testing.T) {
	mgr, st, _ := newTestManager(t, true, 1<<2)
	purged := 0
	mgr.purgeCache = func(context.Context, *model.Mount) error { purged++; return nil }
	row, err := mgr.Create(context.Background(), createReq("Y"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Delete(context.Background(), row.ID, true)
	if err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if purged != 1 || !res.PurgeCache {
		t.Fatalf("purge 钩子调用 %d 次，结果 %+v", purged, res)
	}
	if _, err := st.Get(context.Background(), row.ID); model.CodeOf(err) != model.CodeStoreNotFound {
		t.Fatalf("删除后仍可查到配置: %v", err)
	}
}

// TestNoCgoBuildIsExplicit 保证 CGO_ENABLED=0 报 ERR_NOT_BUILT，
// 而不是"挂载成功但没有文件系统"的空盘符。
func TestNoCgoBuildIsExplicit(t *testing.T) {
	mgr, _, _ := newTestManager(t, true, 1<<2)
	mgr.built = false
	_, err := mgr.Mount(context.Background(), "any")
	if !errors.Is(err, model.ErrNotBuilt) && model.CodeOf(err) != model.CodeSysNotBuilt {
		t.Fatalf("错误 = %v，期望 SYS_NOT_BUILT", err)
	}
}
