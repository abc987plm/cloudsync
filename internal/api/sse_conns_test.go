// SPDX-License-Identifier: AGPL-3.0-or-later
// sse_conns_test.go —— SSE 连接数上限（SDD §12.3「最多 4 个，超出的旧连接被关闭」）。
//
// 覆盖两件容易做成"看起来对、其实错"的事：
//  1. 上限 4 且**新优先**：第 5 个连接建立时，被结束的是第 1 个（最旧），2~5 照常推送；
//     且关掉一个之后新开的连接不会再误伤别的连接（说明注销是准确的，不是靠计数瞎算）。
//  2. 注销按 **id** 摘除而不是"删尾部"：被挤掉的旧连接是异步退出的，
//     尾部元素未必是它；删错会让上限提前失效。
package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/transport"
)

// connRecorder 是长活 SSE 流用的 ResponseWriter：只记录字节，首写发信号。
type connRecorder struct {
	header http.Header
	mu     sync.Mutex
	buf    bytes.Buffer
	wrote  chan struct{}
	once   sync.Once
}

func newConnRecorder() *connRecorder {
	return &connRecorder{header: make(http.Header), wrote: make(chan struct{})}
}

func (r *connRecorder) Header() http.Header { return r.header }

func (r *connRecorder) WriteHeader(int) {}

func (r *connRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.once.Do(func() { close(r.wrote) })
	return r.buf.Write(p)
}

func (r *connRecorder) Flush() {}

func (r *connRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// sseConnHandle 是一条长活 SSE 连接（可由测试显式关闭，也可被服务端挤掉）。
type sseConnHandle struct {
	rec    *connRecorder
	cancel context.CancelFunc
	done   chan struct{} // ServeHTTP 返回时关闭
}

// openSSEConn 发起 GET /events 并等到首帧写出（= 流已建立）。
func openSSEConn(t *testing.T, h http.Handler, target string) *sseConnHandle {
	t.Helper()
	rec := newConnRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	handle := &sseConnHandle{rec: rec, cancel: cancel, done: make(chan struct{})}
	started := make(chan struct{})
	go func() {
		defer close(handle.done)
		close(started)
		h.ServeHTTP(rec, req)
	}()
	<-started

	select {
	case <-rec.wrote:
	case <-time.After(3 * time.Second):
		cancel()
		<-handle.done
		t.Fatalf("SSE 流未建立（body=%q）", rec.body())
	}
	t.Cleanup(func() {
		cancel()
		handle.waitClosed(2 * time.Second)
	})
	return handle
}

// waitClosed 在 timeout 内等待连接结束；返回 true = 已结束。
func (h *sseConnHandle) waitClosed(timeout time.Duration) bool {
	select {
	case <-h.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// waitBody 在 timeout 内等待流里出现 sub；返回是否出现。
func (h *sseConnHandle) waitBody(sub string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(h.rec.body(), sub) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return strings.Contains(h.rec.body(), sub)
}

// TestSSEConnCapEvictsOldest 覆盖上限 4 + 新优先 + 注销准确。
func TestSSEConnCapEvictsOldest(t *testing.T) {
	s, _ := newLeanServer(t, nil) // 未启用访问令牌：免签票，最省事
	h := s.Handler()

	conns := make([]*sseConnHandle, 0, 5)
	for i := 0; i < sseMaxConns+1; i++ {
		conns = append(conns, openSSEConn(t, h, "/api/v1/events"))
	}
	oldest, rest := conns[0], conns[1:]

	// ① 最旧的那条必须被服务端结束（不是被测试 cancel 的）。
	if !oldest.waitClosed(2 * time.Second) {
		t.Fatalf("第 1 条连接未被挤出（上限 %d 未生效）", sseMaxConns)
	}
	if got := s.sseConnCount(); got != sseMaxConns {
		t.Fatalf("登记数 = %d，期望 %d", got, sseMaxConns)
	}

	// ② 2~5 仍活着：发一条事件，四条流都应收到；被挤掉的那条不应收到。
	s.svc.PublishEvent(transport.Event{Kind: transport.EventStarted, TaskID: "cap-probe"})
	for i, c := range rest {
		if c.waitClosed(100 * time.Millisecond) {
			t.Fatalf("第 %d 条连接（编号 %d）不该被关闭", i+2, i+2)
		}
		if !c.waitBody("cap-probe", 2*time.Second) {
			t.Fatalf("第 %d 条连接没收到事件（说明它其实被挤掉了）: %q", i+2, c.rec.body())
		}
	}
	if strings.Contains(oldest.rec.body(), "cap-probe") {
		t.Fatalf("被挤掉的第 1 条连接不该再收到事件: %q", oldest.rec.body())
	}

	// ③ 主动关掉一条之后，新开一条：不能再误伤别人（注销是按 id 精确摘除的）。
	rest[0].cancel() // 关 2 号
	if !rest[0].waitClosed(2 * time.Second) {
		t.Fatal("主动取消后 2 号连接未退出")
	}
	extra := openSSEConn(t, h, "/api/v1/events")
	if extra.waitClosed(200 * time.Millisecond) {
		t.Fatal("新开的连接被立刻关闭")
	}
	if got := s.sseConnCount(); got != sseMaxConns {
		t.Fatalf("关一条开一条后登记数 = %d，期望 %d（摘除不准确？）", got, sseMaxConns)
	}
	s.svc.PublishEvent(transport.Event{Kind: transport.EventStarted, TaskID: "cap-probe-2"})
	for i := 1; i < len(rest); i++ {
		if !rest[i].waitBody("cap-probe-2", 2*time.Second) {
			t.Fatalf("第 %d 条连接被新连接误伤（收不到事件）", i+2)
		}
	}
	if !extra.waitBody("cap-probe-2", 2*time.Second) {
		t.Fatal("新开的连接收不到事件")
	}
}

// TestSSEConnUnregisterByIDNotTail 覆盖"注销按 id 摘除，不能只删尾部"。
//
// 场景：登记 A、B、C → 注销中间的 A → 再登记 D、E（此时共 4 条，谁都不该被挤掉）
// → 登记 F 时该被挤掉的是 B（当前最旧），C 绝不能被误删。
func TestSSEConnUnregisterByIDNotTail(t *testing.T) {
	s := &Server{}
	var mu sync.Mutex
	cancelled := map[string]bool{}
	mk := func(name string) context.CancelFunc {
		return func() {
			mu.Lock()
			cancelled[name] = true
			mu.Unlock()
		}
	}
	wasCancelled := func(name string) bool {
		mu.Lock()
		defer mu.Unlock()
		return cancelled[name]
	}

	idA := s.registerSSEConn(mk("A"))
	idB := s.registerSSEConn(mk("B"))
	idC := s.registerSSEConn(mk("C"))
	if idA != 1 || idB != 2 || idC != 3 {
		t.Fatalf("登记 ID 应单调递增 1,2,3，实际 %d,%d,%d", idA, idB, idC)
	}
	s.unregisterSSEConn(idA)
	if got := s.sseConnCount(); got != 2 {
		t.Fatalf("注销 A 后登记数 = %d，期望 2", got)
	}

	s.registerSSEConn(mk("D"))
	s.registerSSEConn(mk("E"))
	if wasCancelled("B") || wasCancelled("C") {
		t.Fatal("登记 D、E 时（共 4 条）不该挤掉任何连接")
	}

	s.registerSSEConn(mk("F")) // 第 5 条：挤掉当前最旧的 B
	if !wasCancelled("B") {
		t.Fatal("第 5 条登记时被挤掉的应是最旧的 B")
	}
	if wasCancelled("C") {
		t.Fatal("C 被误删/误挤：说明注销不是按 id 摘除")
	}
	s.unregisterSSEConn(idB)  // 被挤掉的旧连接异步退出，再摘一次必须安全
	s.unregisterSSEConn(9999) // 未知 id 也必须安全
}
