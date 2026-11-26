// SPDX-License-Identifier: AGPL-3.0-or-later
// guard_panic_test.go —— "运行中 panic 不带走进程"的集成锚点（P1 十八轮）。
//
// 场景：StartRoot 起的两条后台循环里，watcher 读卷循环（USN 解析）panic。
// 期望：panic 被 logx.Guard 兜住 → 写一条 `app.goroutine_panic`（goroutine=
// watch_root + 栈）→ 测试进程存活并继续跑完用例。
//
// 变异判据（必须真的能变红）：把 logx.Guard 里的 recover() 去掉，这条用例
// 立刻从"绿"变"红"——panic 无人 recover = 整个测试二进制崩溃（exit 2）。
// 反之，任何"只调用不 panic"的假锚点在这里都是无效用例，故本用例用真实
// panic 路径（假 reader 的 Ensure 直接 panic）。
package sync

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/winapi"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// panickingRecordSource 是"运行中 panic"的 RecordSource 假体。
//
// 生产对应形态：USN 记录解析越界 / journal 元数据异常。Ensure 在 recoverJournal
// 里被首次调用，因此 panic 发生在 **watcher 循环启动后的第一跳**——正是我们
// 要兜的"常驻循环炸了"。
type panickingRecordSource struct {
	closed atomic.Bool
	reads  atomic.Int32
}

// Ensure 直接 panic（模拟 USN 元数据解析崩溃）。
func (p *panickingRecordSource) Ensure() (winapi.JournalInfo, error) {
	panic("usn journal decode boom")
}

// ReadBatch 正常返回空批（本例 panic 发生在 Ensure，不会走到这里）。
func (p *panickingRecordSource) ReadBatch(int64) (usn.Batch, error) {
	p.reads.Add(1)
	return usn.Batch{}, nil
}

// Close 记录关闭（StopAll 应能正常收尾，不被 panic 卡死）。
func (p *panickingRecordSource) Close() error { p.closed.Store(true); return nil }

// panicLogBuf 是并发安全的日志缓冲。
type panicLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write 实现 io.Writer（并发安全）。
func (b *panicLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String 返回已写入内容（并发安全）。
func (b *panicLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestWatchRootPanicDoesNotKillProcess 监听循环 panic 后：进程存活、有带栈
// ERROR 日志、StopAll 仍能正常收尾（不因 panic 死等）。
func TestWatchRootPanicDoesNotKillProcess(t *testing.T) {
	buf := &panicLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	src := &panickingRecordSource{}
	mgr := NewWatchManager(WatchManagerOptions{
		Store:  &wmStore{},
		Sink:   nopSink{},
		Logger: logger,
		NewReader: func(string) (RecordSource, io.Closer, error) {
			return src, src, nil
		},
	})
	t.Cleanup(mgr.StopAll)

	// VolumeID/RootFRN 显式给定：跳过真实路径的 FRN 解析（本用例不测那一跳）。
	mgr.StartRoot(context.Background(), &model.SyncRoot{
		ID: "panic-root", State: model.SyncRootActive, LocalPath: t.TempDir(),
		VolumeID: 1, RootFRN: 1,
	})

	// 等日志出现：最多 5s（guard 在 goroutine 里写，需同步）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), "app.goroutine_panic") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	out := buf.String()
	if !strings.Contains(out, "app.goroutine_panic") {
		t.Fatalf("运行中 panic 应写 app.goroutine_panic 日志（无日志说明兜底缺失或未触发）: %s", out)
	}
	if !strings.Contains(out, `"goroutine":"watch_root"`) {
		t.Fatalf("panic 日志应标注 goroutine=watch_root: %s", out)
	}
	if !strings.Contains(out, "usn journal decode boom") {
		t.Fatalf("panic 日志应带 panic 值: %s", out)
	}
	if !strings.Contains(out, "stack") {
		t.Fatalf("panic 日志应带栈字段: %s", out)
	}

	// 进程存活到此处的证明：能继续执行断言；再验 StopAll 不被 panic 卡死。
	done := make(chan struct{})
	go func() { defer close(done); mgr.StopAll() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("panic 后 StopAll 卡住（watcher 的 WaitGroup 未释放？）")
	}
}
