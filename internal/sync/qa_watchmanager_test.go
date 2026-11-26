// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_watchmanager_test.go —— 独立回归验证（QA 侧，不属于实现方测试）。
//
// 验证目标（P0 十七轮 ad286b7）：StartRoot 的运行期生命周期**不得**挂在
// 调用方 ctx 上；监听意外退出必须告警且摘除运行态；StopRoot/StopAll 之后可
// 反复重绑且不泄漏 goroutine。
//
// 与 watchmanager_test.go 的差异：那边的用例只投递**一条**变更就断言，本文件
// 在 ctx 取消后**逐条**投递两条，并额外覆盖"主动停止不得被误判为意外退出"。
package sync

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"runtime"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/winapi"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// qaGatedSource 是可按需投递记录的 RecordSource 假体（投递前恒空批）。
type qaGatedSource struct {
	mu     stdsync.Mutex
	recs   []usn.Record
	next   int64
	closed atomic.Bool
}

func (s *qaGatedSource) Ensure() (winapi.JournalInfo, error) {
	return winapi.JournalInfo{JournalID: 9001, NextUsn: 100}, nil
}

func (s *qaGatedSource) ReadBatch(int64) (usn.Batch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.recs) == 0 {
		time.Sleep(2 * time.Millisecond) // 模拟轮询空转（防忙等）
		return usn.Batch{NextUsn: s.next}, nil
	}
	recs := s.recs
	s.recs = nil
	s.next += int64(len(recs))
	return usn.Batch{Records: recs, NextUsn: s.next}, nil
}

func (s *qaGatedSource) Close() error { s.closed.Store(true); return nil }

// push 投递一条记录（模拟监听启动后到达的本地变更）。
func (s *qaGatedSource) push(r usn.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, r)
}

// qaWarnSource 的 ReadBatch 恒失败（模拟卷句柄永久错误 → 监听"意外死亡"）。
type qaWarnSource struct{ closed atomic.Bool }

func (s *qaWarnSource) Ensure() (winapi.JournalInfo, error) {
	return winapi.JournalInfo{JournalID: 9002, NextUsn: 100}, nil
}

func (s *qaWarnSource) ReadBatch(int64) (usn.Batch, error) {
	return usn.Batch{}, context.DeadlineExceeded // 非溢出的永久错误
}

func (s *qaWarnSource) Close() error { s.closed.Store(true); return nil }

// qaLogBuf 是并发安全的日志缓冲（slog 输出侧断言用）。
type qaLogBuf struct {
	mu  stdsync.Mutex
	buf bytes.Buffer
}

func (b *qaLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *qaLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// qaNewManager 构造带脚本化 reader 的 WatchManager（每个盘共用同一个 source）。
func qaNewManager(t *testing.T, src RecordSource, sink ChangeSink, logger *slog.Logger) *WatchManager {
	t.Helper()
	st := &wmStoreWithIndex{wmStore: &wmStore{}, idx: newWMMemIndex()}
	return NewWatchManager(WatchManagerOptions{
		Store:  st,
		Sink:   sink,
		Logger: logger,
		NewReader: func(string) (RecordSource, io.Closer, error) {
			return src, src.(io.Closer), nil
		},
	})
}

// TestQACanceledCallerContextKeepsDeliveringAllChanges 是"证伪式"回归：
// 取消调用方 ctx 之后**连续**投递两条变更，两条都必须进 Sink。
//
// 为什么不是一条：若运行期 ctx 挂在请求 ctx 上，实现可能已经消费完第一批
// 才在下一轮循环发现 ctx 已取消——只投一条有概率"恰好通过"。两条（中间
// 隔 100ms）能稳定区分"活着"与"只活了第一轮"。
func TestQACanceledCallerContextKeepsDeliveringAllChanges(t *testing.T) {
	const (
		rootID  = "qa-cancel-root"
		volID   = 7
		rootFRN = 4242
	)
	src := &qaGatedSource{}
	sink := &captureSink{}
	mgr := qaNewManager(t, src, sink, slog.New(slog.NewTextHandler(&qaLogBuf{}, nil)))
	root := &model.SyncRoot{
		ID: rootID, State: model.SyncRootActive, LocalPath: t.TempDir(),
		VolumeID: volID, RootFRN: rootFRN,
	}

	// 生产路径复现：StartRoot 在 HTTP 请求里被调用，POST 返回 → ctx 立即取消。
	ctx, cancel := context.WithCancel(context.Background())
	mgr.StartRoot(ctx, root)
	cancel()

	// 等监听真正进入读取循环（recoverJournal 稳定窗口约 500ms）。
	time.Sleep(700 * time.Millisecond)

	src.push(usn.Record{FRN: 501, ParentFRN: rootFRN, Usn: 101,
		Reason: usn.ReasonFileDelete, Name: "first.txt"})
	time.Sleep(100 * time.Millisecond)
	src.push(usn.Record{FRN: 502, ParentFRN: rootFRN, Usn: 102,
		Reason: usn.ReasonFileDelete, Name: "second.txt"})

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(sink.all()) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	got := map[string]bool{}
	for _, ch := range sink.all() {
		if ch.Kind == ChangeDelete {
			got[ch.RelPath] = true
		}
	}
	if !got["first.txt"] || !got["second.txt"] {
		t.Fatalf("ctx 取消后监听只活了部分轮次：期望收到 first.txt+second.txt，实际 %v（Watching=%d）",
			got, mgr.Watching())
	}
	if n := mgr.Watching(); n != 1 {
		t.Fatalf("ctx 取消后运行态不应丢失: Watching=%d", n)
	}
	if src.closed.Load() {
		t.Fatal("调用方 ctx 取消不应关闭卷句柄（运行期归 StopRoot/StopAll 所有）")
	}
	mgr.StopAll()
}

// TestQARebindStopStartCycles 解绑→重绑可反复进行（幂等表不得留僵尸运行态）。
func TestQARebindStopStartCycles(t *testing.T) {
	const cycles = 3
	var created, closed atomic.Int32
	src := &qaGatedSource{}
	mgr := NewWatchManager(WatchManagerOptions{
		Store: &wmStoreWithIndex{wmStore: &wmStore{}, idx: newWMMemIndex()},
		Sink:  &captureSink{},
		NewReader: func(string) (RecordSource, io.Closer, error) {
			created.Add(1)
			return src, &qaCountCloser{n: &closed}, nil
		},
	})
	root := &model.SyncRoot{ID: "qa-rebind", State: model.SyncRootActive,
		LocalPath: t.TempDir(), VolumeID: 7, RootFRN: 4242}
	// 每次都用一个已取消的 ctx（模拟"请求早已返回"的最恶劣情况）。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for i := 0; i < cycles; i++ {
		mgr.StartRoot(ctx, root)
		if n := mgr.Watching(); n != 1 {
			t.Fatalf("第 %d 轮重绑后应处于监听态: Watching=%d", i+1, n)
		}
		mgr.StopRoot(root.ID)
		if n := mgr.Watching(); n != 0 {
			t.Fatalf("第 %d 轮解绑后不应留下运行态: Watching=%d", i+1, n)
		}
	}
	if got := created.Load(); got != cycles {
		t.Fatalf("每轮重绑都应重新打开 reader: got %d want %d", got, cycles)
	}
	// StopRoot 幂等 + 未知 ID 不 panic。
	mgr.StopRoot(root.ID)
	mgr.StopRoot("no-such-root")
	mgr.StopAll()
}

// qaCountCloser 是计数式 io.Closer（nil 安全）。
type qaCountCloser struct{ n *atomic.Int32 }

func (c *qaCountCloser) Close() error {
	if c.n != nil {
		c.n.Add(1)
	}
	return nil
}

// TestQAStopAllNoGoroutineGrowth StopAll 后无 goroutine 泄漏（不随次数线性增长）。
func TestQAStopAllNoGoroutineGrowth(t *testing.T) {
	src := &qaGatedSource{}
	mgr := NewWatchManager(WatchManagerOptions{
		Store: &wmStoreWithIndex{wmStore: &wmStore{}, idx: newWMMemIndex()},
		Sink:  &captureSink{},
		NewReader: func(string) (RecordSource, io.Closer, error) {
			return src, &qaCountCloser{}, nil
		},
	})
	root := &model.SyncRoot{ID: "qa-leak", State: model.SyncRootActive,
		LocalPath: t.TempDir(), VolumeID: 7, RootFRN: 4242}
	ctx := context.Background()

	// 预热一轮（常量开销：worker/连接池等），再取基线。
	mgr.StartRoot(ctx, root)
	mgr.StopAll()
	base := qaStableGoroutines(t)

	// 两段各 5 轮：若真有泄漏，第二段的增量应仍为 +3/轮；只有"残留收尾"
	// 才不会随轮数线性累积。
	const rounds = 5
	for i := 0; i < rounds; i++ {
		mgr.StartRoot(ctx, root)
		mgr.StopAll()
	}
	mid := qaStableGoroutines(t)
	for i := 0; i < rounds; i++ {
		mgr.StartRoot(ctx, root)
		mgr.StopAll()
	}
	after := qaStableGoroutines(t)

	if mid-base > 3 || after-mid > 3 {
		t.Fatalf("StopAll 后 goroutine 随轮数增长（疑似泄漏）：基线 %d → %d 轮 %d → %d 轮 %d",
			base, rounds, mid, 2*rounds, after)
	}
	if n := mgr.Watching(); n != 0 {
		t.Fatalf("StopAll 后不应有运行态: Watching=%d", n)
	}
}

// qaStableGoroutines 等 goroutine 收尾完毕后返回稳定值。
//
// 固定 sleep 不可靠：watcher 的 IdleSleep=200ms、intake 去抖窗口 800ms、
// primeIndex 遍历都会让 goroutine 在 StopAll 之后继续收尾一段时间，短窗口
// 采样会把"正在退出"误判成"泄漏"。这里先给 2s 宽限，再要求连续 5 次采样相同。
func qaStableGoroutines(t *testing.T) int {
	t.Helper()
	time.Sleep(2 * time.Second)
	prev, same := -1, 0
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cur := runtime.NumGoroutine()
		if cur == prev {
			same++
			if same >= 5 {
				return cur
			}
		} else {
			prev, same = cur, 0
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("goroutine 数在 10s 内未稳定（最后观测 %d）", prev)
	return prev
}

// TestQAStopRootIsNotUnexpectedExit 主动 StopRoot 不得被误判为"意外死亡"（
// 否则每次正常解绑都会刷 WARN，告警被噪声淹没）。
func TestQAStopRootIsNotUnexpectedExit(t *testing.T) {
	logs := &qaLogBuf{}
	src := &qaGatedSource{}
	mgr := qaNewManager(t, src, &captureSink{},
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	root := &model.SyncRoot{ID: "qa-stop", State: model.SyncRootActive,
		LocalPath: t.TempDir(), VolumeID: 7, RootFRN: 4242}

	mgr.StartRoot(context.Background(), root)
	time.Sleep(700 * time.Millisecond) // 等 Run 进入读取循环
	mgr.StopRoot(root.ID)
	time.Sleep(200 * time.Millisecond)

	if s := logs.String(); contains(s, "stopped_unexpectedly") {
		t.Fatalf("主动 StopRoot 被误判为意外退出:\n%s", s)
	}
	if s := logs.String(); !contains(s, "sync.watch.stopped") {
		t.Fatalf("StopRoot 应留正常停止日志:\n%s", s)
	}
}

// TestQAWatcherDeathIsLoudAndRemoved 监听意外死亡必须 WARN + 摘除运行态
// （P0 根因的另一半：错误被静默吞掉，用户侧表现为"不同步且无日志"）。
func TestQAWatcherDeathIsLoudAndRemoved(t *testing.T) {
	if testing.Short() {
		t.Skip("依赖 watcher 有界重试（约 11s），short 模式跳过")
	}
	logs := &qaLogBuf{}
	src := &qaWarnSource{}
	mgr := qaNewManager(t, src, &captureSink{},
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	root := &model.SyncRoot{ID: "qa-dead", State: model.SyncRootActive,
		LocalPath: t.TempDir(), VolumeID: 7, RootFRN: 4242}

	mgr.StartRoot(context.Background(), root)
	// watcher 非溢出错误有界重试 10 次、退避 1s → 真正死亡约 11s 后。
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.Watching() == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if n := mgr.Watching(); n != 0 {
		t.Fatalf("意外退出后必须摘除运行态（否则重绑起不来）: Watching=%d", n)
	}
	if s := logs.String(); !contains(s, "sync.watch.stopped_unexpectedly") {
		t.Fatalf("意外退出必须告警 stopped_unexpectedly（不得静默）:\n%s", s)
	}
}

// contains 是 strings.Contains 的薄封装（避免与本文件其它 import 打架）。
func contains(s, sub string) bool {
	return bytes.Contains([]byte(s), []byte(sub))
}
