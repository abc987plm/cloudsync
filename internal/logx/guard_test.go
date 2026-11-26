// SPDX-License-Identifier: AGPL-3.0-or-later
// guard_test.go —— 公共 panic 兜底的守护用例（P1 十八轮）。
//
// 判定标准：panic 必须被**记录**（带 goroutine 名 + panic 值 + 栈）而**不是**
// 冒泡（冒泡 = 整个客户端进程退出）。因此下面每条用例都**真的 panic**——
// 把 Guard 里的 recover() 去掉，本文件立刻变红（进程直接崩）。
package logx

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// guardLogBuf 是并发安全的日志缓冲（Guard 可在任意 goroutine 里写）。
type guardLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write 实现 io.Writer（并发安全）。
func (b *guardLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String 返回已写入内容（并发安全）。
func (b *guardLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestGuardRecoversPanic panic 被捕获：不冒泡、写 ERROR 日志（含 goroutine 名 /
// panic 值 / stack 字段），且 Guard 正常返回。
func TestGuardRecoversPanic(t *testing.T) {
	buf := &guardLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	done := make(chan struct{})
	go func() {
		defer close(done)
		// 若 Guard 失效，这个 panic 会带走整个测试进程（崩溃 = 用例失败）。
		Guard("test_worker", logger, func() {
			var p *int
			_ = *p // nil 解引用：真实崩溃形态
		})
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Guard 未返回（panic 处理后仍在阻塞）")
	}

	out := buf.String()
	for _, want := range []string{"app.goroutine_panic", "test_worker", "stack"} {
		if !strings.Contains(out, want) {
			t.Fatalf("日志缺少 %q: %s", want, out)
		}
	}
	if !strings.Contains(out, "invalid memory address") {
		t.Fatalf("日志应包含 panic 值（nil 解引用）: %s", out)
	}
	if !strings.Contains(out, `"level":"ERROR"`) {
		t.Fatalf("panic 必须以 ERROR 级别记录: %s", out)
	}
}

// TestGuardRunsFnWhenNoPanic 正常路径：fn 执行一次、不写 panic 日志。
func TestGuardRunsFnWhenNoPanic(t *testing.T) {
	buf := &guardLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ran := 0
	Guard("normal_worker", logger, func() { ran++ })
	if ran != 1 {
		t.Fatalf("fn 应执行一次，got %d", ran)
	}
	if strings.Contains(buf.String(), "app.goroutine_panic") {
		t.Fatalf("无 panic 不应写 panic 日志: %s", buf.String())
	}
}

// TestGuardStackTruncated 栈截断到 2KB（日志体积可控）。
func TestGuardStackTruncated(t *testing.T) {
	buf := &guardLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	Guard("deep_worker", logger, func() {
		// 造一段较深的栈，确保 > 2KB。
		var descend func(int)
		descend = func(n int) {
			if n == 0 {
				panic("deep boom")
			}
			descend(n - 1)
		}
		descend(60)
	})
	out := buf.String()
	if !strings.Contains(out, "deep boom") {
		t.Fatalf("应记录 panic 值: %s", out)
	}
	// JSON 里 stack 字段出现在日志里；整体长度应远小于"完整栈"的量级。
	if len(out) > 8192 {
		t.Fatalf("日志过长（栈未截断？）: %d 字节", len(out))
	}
}

// TestGuardNilLogger nil logger 不应再 panic（回落 slog.Default）。
//
// 把默认日志器临时换成丢弃输出，否则这条用例会把完整栈打进 `go test` 输出，
// 干扰其它用例的日志断言阅读。
func TestGuardNilLogger(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	Guard("nil_logger_worker", nil, func() { panic("boom-nil-logger") })
}

// TestGuardConcurrentPanicsSurvive 并发 20 轮 panic：全部被兜住、条条有日志，
// 测试进程存活（这是"运行中 panic 不带走进程"的最小可信锚点）。
//
// 变异判据：去掉 Guard 的 recover() 后本用例必红（第一条 panic 即崩进程）。
func TestGuardConcurrentPanicsSurvive(t *testing.T) {
	buf := &guardLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	const rounds = 20
	var wg sync.WaitGroup
	wg.Add(rounds)
	for i := 0; i < rounds; i++ {
		go func() {
			defer wg.Done()
			Guard("concurrent_worker", logger, func() { panic("concurrent boom") })
		}()
	}

	done := make(chan struct{})
	go func() { defer close(done); wg.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("并发 Guard 未全部返回")
	}

	out := buf.String()
	got := strings.Count(out, "app.goroutine_panic")
	if got != rounds {
		t.Fatalf("应有 %d 条 panic 日志，实际 %d 条: %s", rounds, got, out)
	}
}

// TestGuardReturnsAfterPanic 核心语义：panic 被吞后 Guard **正常返回**，
// 调用方的后续代码继续执行（= 该循环自己退出，但进程里的其他逻辑不受影响）。
func TestGuardReturnsAfterPanic(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	after := false
	Guard("return_worker", logger, func() { panic("boom") })
	after = true
	if !after {
		t.Fatal("Guard 应从 panic 中返回，让调用方继续执行")
	}
}
