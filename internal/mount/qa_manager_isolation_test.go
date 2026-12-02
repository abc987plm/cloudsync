// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_manager_isolation_test.go —— V3：挂载管理器在"假 Host"下的隔离性取证。
//
// 为什么另起文件：T-22 的 616 行 manager.go 有一半逻辑是"宿主真的挂了怎么办"，
// 而本机无 WinFsp、无 gcc（cgo 文件编译不了）。设计的关键点是把宿主抽象成
// `hostFactory func(fsHostOptions) (Host, error)`（manager.go:55）——正是为了
// 让这些边界能在无真机的环境下被证明。本文件的替身**独立于** manager_test.go，
// 避免"工程师改自己的假件把 QA 用例一起改绿"。
//
// 本文件只验调用顺序与状态机；**不声称**任何时延（≤2s）达标——那需要真机。
package mount

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// qaStore 是 store.MountStore 的替身，并按调用顺序记录事件（用于时序断言）。
type qaStore struct {
	mu     sync.Mutex
	rows   map[string]model.Mount
	events *[]string
	// upserts/deletes 计数用于"卸载不删行、删除才删行"的断言。
	upserts int
	deletes int
}

func newQAStore(events *[]string) *qaStore {
	return &qaStore{rows: map[string]model.Mount{}, events: events}
}

func (s *qaStore) rec(e string) {
	if s.events != nil {
		*s.events = append(*s.events, e)
	}
}

func (s *qaStore) Upsert(_ context.Context, m *model.Mount) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[m.ID] = *m
	s.upserts++
	s.rec("store.upsert")
	return nil
}

func (s *qaStore) Get(_ context.Context, id string) (*model.Mount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	if !ok {
		return nil, model.E(model.CodeStoreNotFound, "不存在: %s", id)
	}
	return &row, nil
}

func (s *qaStore) List(context.Context) ([]model.Mount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.Mount, 0, len(s.rows))
	for _, r := range s.rows {
		out = append(out, r)
	}
	return out, nil
}

func (s *qaStore) UpdateState(_ context.Context, id string, st model.MountState,
	_ string, _, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	if !ok {
		return model.E(model.CodeStoreNotFound, "不存在: %s", id)
	}
	row.State = st
	s.rows[id] = row
	s.rec("store.state=" + string(st))
	return nil
}

func (s *qaStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, id)
	s.deletes++
	s.rec("store.delete")
	return nil
}

// qaHost 是 Host 的替身；unmount 行为可注入（正常 / 卡死）。
type qaHost struct {
	letter  string
	events  *[]string
	mu      sync.Mutex
	unmount int
	// hang 为 true 时 Unmount 只等 ctx 取消，模拟"盘被占用卸不掉"。
	hang   bool
	waitCh chan struct{}
	once   sync.Once
}

func newQAHost(letter string, events *[]string, hang bool) *qaHost {
	return &qaHost{letter: letter, events: events, hang: hang, waitCh: make(chan struct{})}
}

func (h *qaHost) DriveLetter() string { return h.letter }

func (h *qaHost) Unmount(ctx context.Context) error {
	h.mu.Lock()
	h.unmount++
	h.mu.Unlock()
	if h.events != nil {
		*h.events = append(*h.events, "host.unmount:"+h.letter)
	}
	if h.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	h.once.Do(func() { close(h.waitCh) })
	return nil
}

func (h *qaHost) Wait() error {
	<-h.waitCh
	return nil
}

// qaFactory 记录每次构造宿主（用于"是否发生卸载重挂"的断言）。
type qaFactory struct {
	events *[]string
	hang   bool
	mu     sync.Mutex
	built  []*qaHost
	seq    int
}

func (f *qaFactory) build(opt fsHostOptions) (Host, error) {
	f.mu.Lock()
	f.seq++
	letter := opt.DriveLetter
	h := newQAHost(letter, f.events, f.hang)
	f.built = append(f.built, h)
	f.mu.Unlock()
	if f.events != nil {
		*f.events = append(*f.events, "factory.build:"+letter)
	}
	return h, nil
}

func (f *qaFactory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.built)
}

// qaChecker 是 WinFspChecker 的替身。
type qaChecker struct{ installed bool }

func (c qaChecker) Installed() (bool, string, error) {
	if c.installed {
		return true, "1.11.0", nil
	}
	return false, "", nil
}

// qaRig 是一套管理器 + 三个替身。
type qaRig struct {
	mgr    *Manager
	store  *qaStore
	fac    *qaFactory
	events *[]string
	cache  string // CacheRoot（Delete 的 purge 语义在这里留痕）
}

// diskMask 只给 C:（保留盘），使 D..Z 全部"空闲"，盘符断言不受本机真实盘影响。
const qaDiskMask = 1 << 2

func newQARig(t *testing.T, installed bool, hang bool) *qaRig {
	t.Helper()
	events := make([]string, 0, 8)
	st := newQAStore(&events)
	f := &qaFactory{events: &events, hang: hang}
	cache := t.TempDir()
	mgr, err := NewManager(ManagerOptions{
		Store: st, Factory: f.build, Checker: qaChecker{installed: installed},
		Built: true, CacheRoot: cache,
	})
	if err != nil {
		t.Fatalf("构造管理器失败: %v", err)
	}
	mgr.letters = NewDriveLetters(func() (uint32, error) { return qaDiskMask, nil })
	return &qaRig{mgr: mgr, store: st, fac: f, events: &events, cache: cache}
}

func (r *qaRig) req(letter string) CreateRequest {
	return CreateRequest{AccountID: "acc-1", CloudRelPath: "/docs", DriveLetter: letter,
		VolumeLabel: "QA", Mode: "rw"}
}

// seedMounted 直接在替身库里造 n 条 mounted 行。
func (r *qaRig) seedMounted(n int) {
	now := time.Now().UnixMilli()
	for i := 0; i < n; i++ {
		id := "seed-" + string(rune('a'+i))
		r.store.rows[id] = model.Mount{
			ID: id, AccountID: "acc-1", DriveLetter: string(rune('D' + i)),
			Mode: model.MountModeRW, State: model.MountMounted,
			CreatedAt: now, UpdatedAt: now,
		}
	}
}

// ---- ① MaxMounts=8 边界 ----

// TestQA_M3_V3_MaxMountsBoundary 证明"第 9 个被拒、第 8 个放行"且状态码是 400。
// 为什么必验边界：MaxMounts 是"硬上限"，off-by-one 会让用户挂上第 9 个盘后
// 无处可退（盘符只有 D..Z 共 23 个，但契约写死 8）。
func TestQA_M3_V3_MaxMountsBoundary(t *testing.T) {
	r := newQARig(t, true, false)
	r.seedMounted(MaxMounts - 1)

	// 第 8 个：放行。
	row, err := r.mgr.Create(context.Background(), r.req("Y"))
	if err != nil {
		t.Fatalf("第 %d 个映射应放行，实际失败: %v", MaxMounts, err)
	}
	if row == nil || row.ID == "" {
		t.Fatalf("第 %d 个映射未返回配置行: %+v", MaxMounts, row)
	}
	// 让它真的"已挂载"，进入满额状态（Create 只落 unmounted 配置）。
	if _, err := r.mgr.Mount(context.Background(), row.ID); err != nil {
		t.Fatalf("第 %d 个映射挂载失败: %v", MaxMounts, err)
	}

	// 第 9 个：必须被拒，且错误码/状态码与契约一致（400，不是 409）。
	_, err = r.mgr.Create(context.Background(), r.req("Z"))
	if model.CodeOf(err) != model.CodeSysMaxMounts {
		t.Fatalf("第 9 个映射错误码 = %s，期望 %s", model.CodeOf(err), model.CodeSysMaxMounts)
	}
	if got := model.HTTPStatusOf(err); got != 400 {
		t.Fatalf("第 9 个映射 HTTP 状态 = %d，期望 400（Q3 裁决；设计表旧值 409 已废弃）", got)
	}
	// 被拒时不许留下半条配置（否则下次启动会"多出一个盘"）。
	if len(r.store.rows) != MaxMounts {
		t.Fatalf("库内配置行 = %d，期望 %d（被拒的请求不得落库）", len(r.store.rows), MaxMounts)
	}

	// 同时验 Mount 侧的上限：live 会话满 8 后再挂第 9 条也必须是 400。
	// （Create 的上限看"库里 mounted 行数"，Mount 的上限看"live 会话数"，两者是不同闸门。）
	r2 := newQARig(t, true, false)
	ctx := context.Background()
	for i := 0; i < MaxMounts; i++ {
		row, cErr := r2.mgr.Create(ctx, r2.req(string(rune('D'+i))))
		if cErr != nil {
			t.Fatalf("第 %d 个映射创建失败: %v", i+1, cErr)
		}
		if _, mErr := r2.mgr.Mount(ctx, row.ID); mErr != nil {
			t.Fatalf("第 %d 个映射挂载失败: %v", i+1, mErr)
		}
	}
	// 第 9 条配置直接注入（绕过 Create 的闸门，专测 Mount 的闸门）。
	r2.store.mu.Lock()
	r2.store.rows["extra"] = model.Mount{ID: "extra", AccountID: "acc-1",
		DriveLetter: "Z", Mode: model.MountModeRW, State: model.MountUnmounted}
	r2.store.mu.Unlock()
	_, err = r2.mgr.Mount(ctx, "extra")
	if model.CodeOf(err) != model.CodeSysMaxMounts || model.HTTPStatusOf(err) != 400 {
		t.Fatalf("live 满额后 Mount = %s/%d，期望 SYS_MAX_MOUNTS/400",
			model.CodeOf(err), model.HTTPStatusOf(err))
	}
}

// ---- ② 盘符占用 ----

// TestQA_M3_V3_LetterInUse 验证"系统已占用"与"本程序已挂载"两条占用来源都会被拒。
// 为什么：盘符冲突是 Windows 上唯一的硬失败点，静默换成别的盘符会让用户找不到盘。
func TestQA_M3_V3_LetterInUse(t *testing.T) {
	r := newQARig(t, true, false)
	// 系统占用 D:（掩码 C+D），并让本程序已挂 E:。
	r.mgr.letters = NewDriveLetters(func() (uint32, error) { return qaDiskMask | 1<<3, nil })
	now := time.Now().UnixMilli()
	r.store.rows["m-e"] = model.Mount{ID: "m-e", DriveLetter: "E",
		State: model.MountMounted, CreatedAt: now, UpdatedAt: now}

	for _, letter := range []string{"D", "E", "C", "A"} {
		_, err := r.mgr.Create(context.Background(), r.req(letter))
		if model.CodeOf(err) != model.CodeParamLetterInUse {
			t.Fatalf("盘符 %s 应被拒（PARAM_LETTER_IN_USE），实际 %s", letter, model.CodeOf(err))
		}
		if got := model.HTTPStatusOf(err); got != 400 {
			t.Fatalf("盘符 %s 的 HTTP 状态 = %d，期望 400", letter, got)
		}
	}
	if len(r.store.rows) != 1 {
		t.Fatalf("盘符冲突的请求落库了：共 %d 行（期望 1）", len(r.store.rows))
	}
}

// ---- ③ Unmount 超时：500 + 配置行仍在 + 会话不被"假装清掉" ----

// TestQA_M3_V3_UnmountStuckKeepsRow 证明卸载卡死时既不删行也不丢会话。
// 为什么：若超时后把 live 会话删掉，程序会认为"已卸载"，可实际上盘还挂着——
// 用户再次挂载同一盘符才会发现幽灵盘，属于最难排查的一类缺陷。
func TestQA_M3_V3_UnmountStuckKeepsRow(t *testing.T) {
	r := newQARig(t, true, true) // hang=true：Unmount 只等 ctx
	r.mgr.unmountBudget = 30 * time.Millisecond

	row, err := r.mgr.Create(context.Background(), r.req("Y"))
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if _, err := r.mgr.Mount(context.Background(), row.ID); err != nil {
		t.Fatalf("挂载失败: %v", err)
	}

	start := time.Now()
	_, err = r.mgr.Unmount(context.Background(), row.ID)
	if model.CodeOf(err) != model.CodeSysUnmountStuck {
		t.Fatalf("错误码 = %s，期望 SYS_UNMOUNT_STUCK", model.CodeOf(err))
	}
	if got := model.HTTPStatusOf(err); got != 500 {
		t.Fatalf("HTTP 状态 = %d，期望 500", got)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("超时预算未生效：耗时 %s（budget=30ms）", time.Since(start))
	}

	// 配置行仍在，且状态**没有**被改成 unmounted（宁可报错，不可谎报已卸载）。
	got, err := r.store.Get(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("卸载超时后配置行被删了: %v", err)
	}
	if got.State == model.MountUnmounted {
		t.Fatal("卸载超时却把状态改成 unmounted（谎报成功）")
	}
	r.mgr.mu.Lock()
	_, live := r.mgr.live[row.ID]
	r.mgr.mu.Unlock()
	if !live {
		t.Fatal("卸载超时后 live 会话被清掉了（盘实际仍挂着，会留下幽灵盘）")
	}
}

// ---- ④ Delete 的 purgeCache 分工 ----

// TestQA_M3_V3_DeletePurgeSemantics 证明 purgeCache=false 不碰缓存、true 才清缓存、两者都删行。
// 为什么：purgeCache 是"删映射"时唯一的破坏性选项，写反的后果是用户缓存被无声清空。
func TestQA_M3_V3_DeletePurgeSemantics(t *testing.T) {
	t.Run("purgeCache=false：删行但不删缓存", func(t *testing.T) {
		r := newQARig(t, true, false)
		cacheFile := filepath.Join(r.cache, "keep.bin")
		if err := os.WriteFile(cacheFile, []byte("cache"), 0o600); err != nil {
			t.Fatalf("准备缓存文件失败: %v", err)
		}
		var purged int
		r.mgr.purgeCache = func(_ context.Context, m *model.Mount) error {
			purged++
			return os.RemoveAll(filepath.Join(r.cache, m.AccountID))
		}
		row, err := r.mgr.Create(context.Background(), r.req("Y"))
		if err != nil {
			t.Fatalf("创建失败: %v", err)
		}
		res, err := r.mgr.Delete(context.Background(), row.ID, false)
		if err != nil {
			t.Fatalf("删除失败: %v", err)
		}
		if purged != 0 {
			t.Fatalf("purgeCache=false 却调用了 %d 次补缓存钩子", purged)
		}
		if res.PurgeCache {
			t.Fatal("purgeCache=false 的返回却标记 PurgeCache=true")
		}
		if _, err := os.Stat(cacheFile); err != nil {
			t.Fatalf("purgeCache=false 却把缓存删了: %v", err)
		}
		if _, err := r.store.Get(context.Background(), row.ID); model.CodeOf(err) != model.CodeStoreNotFound {
			t.Fatalf("删除后配置行仍在: %v", err)
		}
		if res.ReleasedLetter != row.DriveLetter {
			t.Fatalf("releasedLetter = %q，期望 %q（契约 12 的响应字段）", res.ReleasedLetter, row.DriveLetter)
		}
	})

	t.Run("purgeCache=true：清缓存并删行", func(t *testing.T) {
		r := newQARig(t, true, false)
		accDir := filepath.Join(r.cache, "acc-1")
		if err := os.MkdirAll(accDir, 0o700); err != nil {
			t.Fatalf("准备缓存目录失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(accDir, "a.bin"), []byte("x"), 0o600); err != nil {
			t.Fatalf("准备缓存文件失败: %v", err)
		}
		var purged int
		r.mgr.purgeCache = func(_ context.Context, m *model.Mount) error {
			purged++
			return os.RemoveAll(filepath.Join(r.cache, m.AccountID))
		}
		row, err := r.mgr.Create(context.Background(), r.req("Y"))
		if err != nil {
			t.Fatalf("创建失败: %v", err)
		}
		res, err := r.mgr.Delete(context.Background(), row.ID, true)
		if err != nil {
			t.Fatalf("删除失败: %v", err)
		}
		if purged != 1 || !res.PurgeCache {
			t.Fatalf("purge 钩子 %d 次 / 结果 %+v，期望 1 次且 PurgeCache=true", purged, res)
		}
		if _, err := os.Stat(accDir); !os.IsNotExist(err) {
			t.Fatalf("purgeCache=true 却残留缓存目录: %v", err)
		}
		if _, err := r.store.Get(context.Background(), row.ID); model.CodeOf(err) != model.CodeStoreNotFound {
			t.Fatalf("删除后配置行仍在: %v", err)
		}
	})

	t.Run("删除正在挂载的行：先 Unmount 再删行", func(t *testing.T) {
		r := newQARig(t, true, false)
		row, err := r.mgr.Create(context.Background(), r.req("Y"))
		if err != nil {
			t.Fatalf("创建失败: %v", err)
		}
		if _, err := r.mgr.Mount(context.Background(), row.ID); err != nil {
			t.Fatalf("挂载失败: %v", err)
		}
		*r.events = (*r.events)[:0]
		if _, err := r.mgr.Delete(context.Background(), row.ID, false); err != nil {
			t.Fatalf("删除失败: %v", err)
		}
		seq := strings.Join(*r.events, " → ")
		want := "host.unmount:Y → store.state=unmounted → store.delete"
		if seq != want {
			t.Fatalf("调用顺序 = %q，期望 %q（删除前必须先卸载）", seq, want)
		}
	})
}

// ---- ⑤ Patch 的卸载重挂时序 ----

// TestQA_M3_V3_PatchUnmountMountSequence 只验调用顺序与状态机，**不验时延**。
// 为什么不能验时延：设计写"≤2s"是真机指标（含 WinFsp 卸载/挂载实际耗时），
// 假 Host 下测出来的数字毫无意义，声称达标就是造假。
func TestQA_M3_V3_PatchUnmountMountSequence(t *testing.T) {
	r := newQARig(t, true, false)
	row, err := r.mgr.Create(context.Background(), r.req("Y"))
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if _, err := r.mgr.Mount(context.Background(), row.ID); err != nil {
		t.Fatalf("挂载失败: %v", err)
	}
	*r.events = (*r.events)[:0]

	patched, err := r.mgr.Patch(context.Background(), row.ID, PatchRequest{Mode: "ro"})
	if err != nil {
		t.Fatalf("切换失败: %v", err)
	}
	seq := strings.Join(*r.events, " → ")
	want := "host.unmount:Y → store.state=unmounted → store.upsert → factory.build:Y → store.state=mounted"
	if seq != want {
		t.Fatalf("切换时序 = %q\n期望 = %q", seq, want)
	}
	if patched.Mode != model.MountModeRO {
		t.Fatalf("模式 = %s，期望 ro", patched.Mode)
	}
	if r.fac.count() != 2 { // 首次挂载 1 次 + 切换重挂 1 次
		t.Fatalf("宿主构造 %d 次，期望 2（切换必须真的重挂）", r.fac.count())
	}
	got, _ := r.store.Get(context.Background(), row.ID)
	if got.State != model.MountMounted {
		t.Fatalf("切换后 state = %s，期望 mounted", got.State)
	}
}

// TestQA_M3_V3_PatchUnmountedRowDoesNotRemount 未挂载的行改配置不应产生挂载动作。
// 为什么：否则用户"只想改个只读标记"会意外把盘挂起来。
func TestQA_M3_V3_PatchUnmountedRowDoesNotRemount(t *testing.T) {
	r := newQARig(t, true, false)
	row, err := r.mgr.Create(context.Background(), r.req("Y"))
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	*r.events = (*r.events)[:0]
	if _, err := r.mgr.Patch(context.Background(), row.ID, PatchRequest{Mode: "ro"}); err != nil {
		t.Fatalf("改配置失败: %v", err)
	}
	if seq := strings.Join(*r.events, " → "); seq != "store.upsert" {
		t.Fatalf("调用序列 = %q，期望只有 store.upsert（未挂载不该重挂）", seq)
	}
	if r.fac.count() != 0 {
		t.Fatalf("未挂载的行被挂载了：宿主构造 %d 次", r.fac.count())
	}
}

// ---- 构建能力 vs 安装状态的分辨 ----

// TestQA_M3_V3_NotBuiltIsNotWinFspMissing 区分"构建没能力（500）"与"机器没装 WinFsp（424）"。
// 为什么：二者用户处置完全不同（换 cgo 构建 vs 装 WinFsp），混成同一个码会误导。
func TestQA_M3_V3_NotBuiltIsNotWinFspMissing(t *testing.T) {
	// 未装 WinFsp：424。
	r := newQARig(t, false, false)
	if _, err := r.mgr.Create(context.Background(), r.req("Y")); model.CodeOf(err) != model.CodeSysWinFspMissing {
		t.Fatalf("未装 WinFsp 的错误码 = %s，期望 SYS_WINFSP_MISSING", model.CodeOf(err))
	}
	if _, err := r.mgr.Mount(context.Background(), "any"); model.CodeOf(err) != model.CodeSysWinFspMissing {
		t.Fatalf("未装 WinFsp 时 Mount 的错误码 = %s，期望 SYS_WINFSP_MISSING", model.CodeOf(err))
	}

	// 构建不含能力：500 SYS_NOT_BUILT（且**不是** 424）。
	r2 := newQARig(t, true, false)
	r2.mgr.built = false
	_, err := r2.mgr.Create(context.Background(), r2.req("Y"))
	if model.CodeOf(err) != model.CodeSysNotBuilt || model.HTTPStatusOf(err) != 500 {
		t.Fatalf("CGO_ENABLED=0 构建 = %s/%d，期望 SYS_NOT_BUILT/500",
			model.CodeOf(err), model.HTTPStatusOf(err))
	}
}

// TestQA_M3_V3_ListAndLettersNeverNil 空集合必须是 []（NUL 会变成 JSON null）。
func TestQA_M3_V3_ListAndLettersNeverNil(t *testing.T) {
	r := newQARig(t, true, false)
	rows, err := r.mgr.List(context.Background())
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if rows == nil {
		t.Fatal("List 返回 nil（JSON 会变成 null，契约要求 []）")
	}
	view, err := r.mgr.Letters(context.Background())
	if err != nil {
		t.Fatalf("Letters 失败: %v", err)
	}
	if view == nil || view.Used == nil || view.Available == nil {
		t.Fatalf("Letters 返回 nil 集合: %+v", view)
	}
}
