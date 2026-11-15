package sync

// selfwrite_test.go：② 回环抑制（WriteTicket）的规则与持久化测试（SDD §4.2.2）。
//
// 覆盖：R1/R2/R3、self_suppressed_total==回源次数（验收④的计数语义）、
// 期望值校验、USN 水位、GC、sqlite 落库与重启恢复。

import (
	stdsync "sync"

	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/store/sqlite"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// fakeUSN 是可推进的假卷 NextUSN 计数器。
type fakeUSN struct {
	mu stdsync.Mutex
	v  int64
}

func (f *fakeUSN) Next() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v, nil
}

func (f *fakeUSN) Set(v int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.v = v
}

func newTestSuppressor(t *testing.T, mutate func(*SuppressorOptions)) (*Suppressor, *fakeUSN, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	usp := &fakeUSN{v: 100}
	opts := SuppressorOptions{NextUSN: usp.Next, Now: clock.Now}
	if mutate != nil {
		mutate(&opts)
	}
	s, err := NewSuppressor(opts)
	if err != nil {
		t.Fatalf("构造 Suppressor 失败: %v", err)
	}
	return s, usp, clock
}

// normEv 构造用于抑制判定的事件。
func normEv(frn uint64, usnV int64, rel string) NormEvent {
	return NormEvent{SyncRootID: "r1", RelPath: rel, Op: OpModify, FRN: frn, USN: usnV,
		Size: -1, Mtime: -1}
}

// TestSuppressorR1DropsSelfWritesWithinWindow R1：票据窗口内的事件被吞。
func TestSuppressorR1DropsSelfWritesWithinWindow(t *testing.T) {
	s, usp, _ := newTestSuppressor(t, nil)
	tk, err := s.Begin(context.Background(), TicketSpec{
		VolumeID: 1, FRN: 42, RelPath: "自写.dat", Kind: TK_Hydrate})
	if err != nil {
		t.Fatalf("Begin 失败: %v", err)
	}
	// 写盘期间产生 3 条事件（全部在 [Floor, ∞) 窗口内，未封票）。
	for _, u := range []int64{101, 102, 103} {
		drop, counted := s.ShouldDrop(normEv(42, u, "自写.dat"), -1, -1)
		if !drop {
			t.Fatalf("USN=%d 应被抑制", u)
		}
		if counted && u != 101 {
			t.Fatalf("只有第一张票第一条事件计数（USN=%d 不应再计数）", u)
		}
	}
	usp.Set(105)
	tk.Close() // 封票：SealUSN=105
	if got := s.SuppressedTotal(); got != 1 {
		t.Fatalf("self_suppressed_total = %d，期望 1（一次回源只计一次）", got)
	}
	// 封票后窗口外的事件（USN > SealUSN）→ 放行（这是用户的真实修改）。
	drop, _ := s.ShouldDrop(normEv(42, 200, "自写.dat"), -1, -1)
	if drop {
		t.Fatal("封票后窗口外事件不应被抑制（用户修改不能吞）")
	}
	// 封票后窗口内的事件 → 继续吞但不重复计数。
	drop, counted := s.ShouldDrop(normEv(42, 104, "自写.dat"), -1, -1)
	if !drop || counted {
		t.Fatalf("封票后窗口内事件应吞但不计数（drop=%v counted=%v）", drop, counted)
	}
}

// TestSuppressorR1ExpectationCheck 期望值校验：size/mtime 不匹配 → 放行（防误吞）。
func TestSuppressorR1ExpectationCheck(t *testing.T) {
	s, usp, _ := newTestSuppressor(t, nil)
	tk, err := s.Begin(context.Background(), TicketSpec{
		VolumeID: 1, FRN: 43, RelPath: "x.db", Kind: TK_Download,
		ExpectSize: 1000, ExpectMtime: 1700000000000})
	if err != nil {
		t.Fatal(err)
	}
	// size 不匹配（用户在我们回源时改了文件）→ 放行，不计入回环。
	drop, counted := s.ShouldDrop(normEv(43, 101, "x.db"), 2000, 1700000000000)
	if drop || counted {
		t.Fatalf("期望值不匹配应放行（drop=%v counted=%v）", drop, counted)
	}
	// mtime 超容差 → 放行。
	drop, _ = s.ShouldDrop(normEv(43, 102, "x.db"), 1000, 1700000100000)
	if drop {
		t.Fatal("mtime 偏差 >2000ms 应放行")
	}
	// 匹配 → 吞。
	usp.Set(110)
	tk.Close()
	drop, _ = s.ShouldDrop(normEv(43, 103, "x.db"), 1000, 1700000000500)
	if !drop {
		t.Fatal("期望值匹配（±2000ms 容差内）应吞")
	}
}

// TestSuppressorR2CloudMatchFallback R2：无票据但内容与云端一致 → 吞且不计数。
func TestSuppressorR2CloudMatchFallback(t *testing.T) {
	s, _, _ := newTestSuppressor(t, func(o *SuppressorOptions) {
		o.CloudMatch = func(relPath string, size, mtime int64) bool {
			return relPath == "cached.dat"
		}
	})
	drop, counted := s.ShouldDrop(normEv(999, 500, "cached.dat"), 100, 1700000000000)
	if !drop || counted {
		t.Fatalf("R2 应吞且不计数（drop=%v counted=%v）", drop, counted)
	}
	if got := s.SuppressedTotal(); got != 0 {
		t.Fatalf("R2 不应计入回环计数（got %d）", got)
	}
}

// TestSuppressorTicketExpiry 票据过期 → GC 后事件放行。
func TestSuppressorTicketExpiry(t *testing.T) {
	s, _, clock := newTestSuppressor(t, nil)
	if _, err := s.Begin(context.Background(), TicketSpec{
		VolumeID: 1, FRN: 44, RelPath: "y.dat", Kind: TK_Evict}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(DefaultTicketTTL + time.Second)
	s.GC(clock.Now())
	drop, _ := s.ShouldDrop(normEv(44, 101, "y.dat"), -1, -1)
	if drop {
		t.Fatal("过期票据不应再吞事件")
	}
}

// TestSuppressorPersistenceWithSQLite 票据落库 + 重启恢复（SDD §4.2.2 票据持久化）。
func TestSuppressorPersistenceWithSQLite(t *testing.T) {
	db, err := sqlite.Open(context.Background(), sqlite.Options{
		Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	usp := &fakeUSN{v: 100}
	newSup := func() *Suppressor {
		s, err := NewSuppressor(SuppressorOptions{
			NextUSN: usp.Next, Persist: db.SelfWrites(), Now: clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// 场景 1：正常封票 → 重启恢复后窗口内事件继续被吞。
	s1 := newSup()
	tk, err := s1.Begin(context.Background(), TicketSpec{
		VolumeID: 1, FRN: 50, RelPath: "回源.bin", Kind: TK_Hydrate})
	if err != nil {
		t.Fatal(err)
	}
	usp.Set(110)
	tk.Close()

	// 场景 2：Begin 后未 Close 即"崩溃"（不封票直接丢引用）。
	s2 := newSup()
	if _, err := s2.Begin(context.Background(), TicketSpec{
		VolumeID: 1, FRN: 51, RelPath: "半截.bin", Kind: TK_Download}); err != nil {
		t.Fatal(err)
	}

	// 重启：新 Suppressor + Recover。
	usp.Set(120)
	s3 := newSup()
	recheck := s3.Recover(context.Background())
	if len(recheck) != 1 || recheck[0] != "半截.bin" {
		t.Fatalf("未封票应转为待重新校验: %v", recheck)
	}
	// 已封票恢复后：窗口内事件继续吞（该票此前未消费过 → 首次吞计数一次）。
	drop, counted := s3.ShouldDrop(normEv(50, 105, "回源.bin"), -1, -1)
	if !drop || !counted {
		t.Fatalf("恢复的已封票应吞且首次计数（drop=%v counted=%v）", drop, counted)
	}
	drop, counted = s3.ShouldDrop(normEv(50, 106, "回源.bin"), -1, -1)
	if !drop || counted {
		t.Fatalf("同票后续事件吞但不重复计数（drop=%v counted=%v）", drop, counted)
	}
	// 未封票的"半截写入"事件：不自动吞（转人工校验路径）。
	drop, _ = s3.ShouldDrop(normEv(51, 106, "半截.bin"), -1, -1)
	if drop {
		t.Fatal("未封票恢复后不应自动吞（需重新校验）")
	}
}

// TestIntakeSuppressesSelfWriteEndToEnd 管线级验收④：自写事件不产生待上传。
func TestIntakeSuppressesSelfWriteEndToEnd(t *testing.T) {
	s, usp, _ := newTestSuppressor(t, nil)
	res := &fakeResolver{m: map[uint64]resolvedPath{700: {rootID: "r1", rel: "自写.bin"}}}
	in, clock, sink, _ := newTestIntake(t, func(o *Options) {
		o.Resolver = res
		o.Suppressor = s
	})

	// 模拟一次回源：打票 → 写盘产生 2 条 USN 事件 → 封票。
	tk, err := s.Begin(context.Background(), TicketSpec{
		VolumeID: 1, FRN: 700, RelPath: "自写.bin", Kind: TK_Hydrate})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []int64{101, 102} {
		if err := in.FeedRaw([]RawEvent{{VolumeID: 1, USN: u, FRN: 700, ParentFRN: 100,
			Name: "自写.bin", Reason: usn.ReasonDataExtend | usn.ReasonClose}}); err != nil {
			t.Fatalf("Feed 失败: %v", err)
		}
	}
	usp.Set(105)
	tk.Close()

	// 推完整管线：去抖 + 稳定都不应有产出（事件在过滤段就被吞）。
	clock.Advance(800 * time.Millisecond)
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	clock.Advance(500 * time.Millisecond)
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	if n := sink.count(ChangeUpsert); n != 0 {
		t.Fatalf("自写事件不应产生待上传，实际 %d", n)
	}
	if got := in.Stats()["self_suppressed_total"]; got != 1 {
		t.Fatalf("self_suppressed_total = %d，期望 1（== 回源次数）", got)
	}

	// 对照：用户随后真实修改（USN 超出票据窗口）→ 正常进入待上传。
	writeTestFile(t, filepathFromRoot(in, "自写.bin"), "用户数据")
	if err := in.FeedRaw([]RawEvent{{VolumeID: 1, USN: 300, FRN: 700, ParentFRN: 100,
		Name: "自写.bin", Reason: usn.ReasonDataOverwrite | usn.ReasonClose}}); err != nil {
		t.Fatalf("Feed 失败: %v", err)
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
		t.Fatalf("用户修改应产生 1 条待上传，实际 %d", n)
	}
	if got := in.Stats()["self_suppressed_total"]; got != 1 {
		t.Fatalf("用户修改不应计入回环（total=%d）", got)
	}
}

// filepathFromRoot 从 intake 取同步盘根路径。
func filepathFromRoot(in *Intake, rel string) string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.absPath("r1", rel)
}
