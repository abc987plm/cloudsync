// SPDX-License-Identifier: AGPL-3.0-or-later
// guard_test.go —— 后台 goroutine panic 兜底（P1 十七轮）。
//
// 判定标准：panic 必须被**记录**（带 goroutine 名 + panic 值 + 栈）而**不是**
// 冒泡（冒泡 = 整个客户端进程退出）。
package service

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// gdLogBuf 是并发安全的日志缓冲（guard 可能在任意 goroutine 里写）。
type gdLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *gdLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *gdLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestGuardGoroutineRecoversPanic panic 被捕获：不冒泡、写 ERROR 日志（含
// goroutine 名 / panic 值 / stack 字段），且 guard 正常返回。
func TestGuardGoroutineRecoversPanic(t *testing.T) {
	buf := &gdLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	done := make(chan struct{})
	go func() {
		defer close(done)
		// 若 guard 失效，这个 panic 会带走整个测试进程（崩溃 = 用例失败）。
		guardGoroutine("test_worker", logger, func() {
			var p *int
			_ = *p // nil 解引用：真实崩溃形态
		})
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("guardGoroutine 未返回（panic 处理后仍在阻塞）")
	}

	out := buf.String()
	for _, want := range []string{"service.goroutine_panic", "test_worker", "stack"} {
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

// TestGuardGoroutineRunsFnWhenNoPanic 正常路径：fn 执行一次、不写 panic 日志。
func TestGuardGoroutineRunsFnWhenNoPanic(t *testing.T) {
	buf := &gdLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ran := 0
	guardGoroutine("normal_worker", logger, func() { ran++ })
	if ran != 1 {
		t.Fatalf("fn 应执行一次，got %d", ran)
	}
	if strings.Contains(buf.String(), "service.goroutine_panic") {
		t.Fatalf("无 panic 不应写 panic 日志: %s", buf.String())
	}
}

// TestGuardGoroutineStackTruncated 栈截断到 2KB（日志体积可控）。
func TestGuardGoroutineStackTruncated(t *testing.T) {
	buf := &gdLogBuf{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	guardGoroutine("deep_worker", logger, func() {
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

// TestGuardGoroutineNilLogger nil logger 不应再 panic（回落 slog.Default）。
//
// 把默认日志器临时换成丢弃输出，否则这条用例会把完整栈打进 `go test` 输出，
// 干扰其它用例的日志断言阅读。
func TestGuardGoroutineNilLogger(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	guardGoroutine("nil_logger_worker", nil, func() { panic("boom-nil-logger") })
}
