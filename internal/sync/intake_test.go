package sync

// intake_test.go：管线纯逻辑测试（跨平台；假时钟驱动，不真睡）。
//
// 覆盖：验收①（单文件保存到进入「待上传」≤2s）、去抖合批、
// 目录直接判稳、FRN 索引上溯丢弃计数、风暴保护。

import (
	"context"
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/winfs/usn"
)

// fakeClock 是可手动推进的假时钟。
type fakeClock struct {
	mu stdsync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// captureSink 是 mock 消费端：收集全部 ChangeSet（验收②的上传请求数也由它计）。
type captureSink struct {
	mu   stdsync.Mutex
	sets []ChangeSet
	err  error
}

func (s *captureSink) Submit(_ context.Context, cs ChangeSet) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.sets = append(s.sets, cs)
	return nil
}

func (s *captureSink) all() []StableChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []StableChange
	for _, cs := range s.sets {
		out = append(out, cs.Changes...)
	}
	return out
}

func (s *captureSink) count(kind ChangeKind) int {
	n := 0
	for _, c := range s.all() {
		if c.Kind == kind {
			n++
		}
	}
	return n
}

// fakeResolver 是注入的路径解析器（FRN → relPath 映射）。
type fakeResolver struct {
	m map[uint64]resolvedPath
}

type resolvedPath struct {
	rootID string
	rel    string
}

func (r *fakeResolver) Resolve(volumeID, frn uint64) (string, string, bool) {
	e, ok := r.m[frn]
	if !ok {
		return "", "", false
	}
	return e.rootID, e.rel, true
}

// newTestIntake 构造带假时钟/假解析器/mock sink 的测试管线。
// 返回的 dir 是同步盘根（RootInfo.LocalPath），测试文件必须写在它下面。
func newTestIntake(t *testing.T, mutate func(*Options)) (*Intake, *fakeClock, *captureSink, string) {
	t.Helper()
	dir := t.TempDir()
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	sink := &captureSink{}
	opts := Options{
		Roots:         []RootInfo{{ID: "r1", VolumeID: 1, RootFRN: 100, LocalPath: dir}},
		Sink:          sink,
		Now:           clock.Now,
		IndexDisabled: true,
	}
	if mutate != nil {
		mutate(&opts)
	}
	in, err := New(opts)
	if err != nil {
		t.Fatalf("构造 Intake 失败: %v", err)
	}
	return in, clock, sink, dir
}

// writeTestFile 写测试文件并固定 mtime（双采样稳定的前提）。
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写测试文件失败: %v", err)
	}
	mt := time.Unix(1700000000, 0)
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatalf("固定 mtime 失败: %v", err)
	}
}

// evModify 构造一条 modify 事件。
func evModify(frn uint64, name string) RawEvent {
	return RawEvent{VolumeID: 1, USN: int64(frn) * 10, FRN: frn, ParentFRN: 100,
		Name: name, Reason: usn.ReasonDataOverwrite | usn.ReasonClose, IsDir: false}
}

// itoa 小工具（测试内拼接路径用）。
func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// TestSingleFileSaveToPendingWithin2s 对应验收①：单文件保存到进入「待上传」≤2s（P95）。
//
// 假时钟驱动：SDD 默认参数（去抖 800ms + 双采样 500ms 间隔）→ 1.3s 内产出。
func TestSingleFileSaveToPendingWithin2s(t *testing.T) {
	in, clock, sink, dir := newTestIntake(t, func(o *Options) {
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{200: {rootID: "r1", rel: "a.txt"}}}
	})
	path := filepath.Join(dir, "a.txt")
	writeTestFile(t, path, "hello")

	t0 := clock.Now()
	if err := in.FeedRaw([]RawEvent{evModify(200, "a.txt")}); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	if n := sink.count(ChangeUpsert); n != 0 {
		t.Fatalf("去抖窗口内不应产出变更，实际 %d", n)
	}
	clock.Advance(800 * time.Millisecond) // 静默窗口到期
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	if n := sink.count(ChangeUpsert); n != 0 {
		t.Fatalf("双采样未完成前不应产出变更，实际 %d", n)
	}
	clock.Advance(500 * time.Millisecond) // 第二次采样
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	elapsed := clock.Now().Sub(t0)
	ups := sink.all()
	if len(ups) != 1 || ups[0].Kind != ChangeUpsert {
		t.Fatalf("应产出 1 条 upsert，实际 %+v", ups)
	}
	if ups[0].RelPath != "a.txt" || ups[0].Size != 5 {
		t.Fatalf("upsert 内容错误: %+v", ups[0])
	}
	if elapsed > 2*time.Second {
		t.Fatalf("进入「待上传」耗时 %v > 2s（P95 验收）", elapsed)
	}
	t.Logf("验收①：保存→待上传 %v（SDD 默认参数：800ms 去抖 + 500ms 双采样）", elapsed)
}

// TestDebounceMergesRapidSaves 一次保存触发多次写入事件 → 合并为 1 条待上传。
func TestDebounceMergesRapidSaves(t *testing.T) {
	in, clock, sink, dir := newTestIntake(t, func(o *Options) {
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{201: {rootID: "r1", rel: "b.txt"}}}
	})
	path := filepath.Join(dir, "b.txt")
	writeTestFile(t, path, "data")

	// 3 次事件（模拟 Office 保存的中间态），窗口内全部合并。
	for i := 0; i < 3; i++ {
		if err := in.FeedRaw([]RawEvent{evModify(201, "b.txt")}); err != nil {
			t.Fatalf("Feed 失败: %v", err)
		}
	}
	clock.Advance(800 * time.Millisecond)
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	clock.Advance(500 * time.Millisecond)
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	if n := sink.count(ChangeUpsert); n != 1 {
		t.Fatalf("3 次保存事件应合并为 1 条待上传，实际 %d", n)
	}
	if got := in.Stats()["debounce_merged"]; got != 2 {
		t.Fatalf("debounce_merged = %d，期望 2", got)
	}
}

// TestDirectoryChangeSkipsStability 对目录：跳过 A/B 直接判稳（SDD §4.2.4）。
func TestDirectoryChangeSkipsStability(t *testing.T) {
	in, clock, sink, dir := newTestIntake(t, func(o *Options) {
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{300: {rootID: "r1", rel: "sub"}}}
	})
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := in.FeedRaw([]RawEvent{{VolumeID: 1, USN: 1, FRN: 300, ParentFRN: 100,
		Name: "sub", Reason: usn.ReasonFileCreate, IsDir: true}}); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	clock.Advance(800 * time.Millisecond)
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	if n := sink.count(ChangeUpsert); n != 1 {
		t.Fatalf("目录变更应跳过稳定判定直接产出，实际 %d", n)
	}
	ups := sink.all()
	if !ups[0].IsDir {
		t.Fatalf("目录标志丢失: %+v", ups[0])
	}
}

// TestEventsOutsideRootDropped 不属于任何同步盘的事件被丢弃并计数（快路径）。
func TestEventsOutsideRootDropped(t *testing.T) {
	in, _, sink, _ := newTestIntake(t, func(o *Options) {
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{200: {rootID: "r1", rel: "a.txt"}}}
	})
	events := make([]RawEvent, 0, 64)
	for frn := uint64(5000); frn < 5064; frn++ {
		events = append(events, evModify(frn, "other.dat"))
	}
	if err := in.FeedRaw(events); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	if got := in.Stats()["events_dropped_no_root"]; got != 64 {
		t.Fatalf("丢弃计数 = %d，期望 64", got)
	}
	if n := sink.count(ChangeUpsert); n != 0 {
		t.Fatalf("盘外事件不应产出变更，实际 %d", n)
	}
}

// TestStormProtectionMarksDirtySubtree pending 超上限 → 顶层目录转脏子树。
func TestStormProtectionMarksDirtySubtree(t *testing.T) {
	res := &fakeResolver{m: map[uint64]resolvedPath{}}
	for frn := uint64(1000); frn < 1200; frn++ {
		res.m[frn] = resolvedPath{rootID: "r1", rel: "big/" + itoa(frn) + ".dat"}
	}
	in, _, sink, _ := newTestIntake(t, func(o *Options) {
		o.Resolver = res
		o.Debounce = DebounceOptions{MaxPending: 100}
	})
	events := make([]RawEvent, 0, 200)
	for frn := uint64(1000); frn < 1200; frn++ {
		events = append(events, evModify(frn, itoa(frn)+".dat"))
	}
	if err := in.FeedRaw(events); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	// 风暴标记在 Pump 的 DrainDirty 时产出（真实驱动节奏）。
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	if got := in.Stats()["storm_subtree_marked"]; got != 1 {
		t.Fatalf("风暴标记 = %d，期望 1", got)
	}
	if n := sink.count(ChangeSubtree); n != 1 {
		t.Fatalf("应产出 1 条子树对账提示，实际 %d", n)
	}
	if n := sink.count(ChangeUpsert); n != 0 {
		t.Fatalf("脏子树覆盖范围内的细粒度事件不应产出，实际 %d", n)
	}
}
