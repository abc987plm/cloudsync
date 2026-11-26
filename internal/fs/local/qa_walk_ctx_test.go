// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_walk_ctx_test.go —— 独立回归验证：ctx 取消后 Walk 必须返回（不得死锁）。
//
// 背景（QA 十七轮发现）：dirQueue.pop() 在取出目录时先 active++，worker 随后
// 才检查 ctx.Err() 并直接 return——**没有调用 finish()**。于是 active 永远 >0，
// 其它 worker 的 pop() 在 cond.Wait 上永久挂起（pop 只看 queue/active，不看
// q.done），results 永不 close，消费端 `for e := range results` 卡死 → 整个
// Walk 及其调用方 goroutine 永久泄漏。
//
// 触发面：任何"带取消 ctx 的 Walk"。P0 十七轮（ad286b7）把 primeIndex 改成
// 跟随 runCtx（解绑/StopAll 会 cancel）后，这条路径从"理论"变成"每次解绑都
// 可能命中"。
package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestQAWalkReturnsWhenCtxAlreadyCanceled 已取消的 ctx：Walk 必须立刻返回
// ctx.Canceled，而不是永久阻塞。
func TestQAWalkReturnsWhenCtxAlreadyCanceled(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "b", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 进入 Walk 之前就已取消（等价于"启动瞬间被 StopRoot 取消"）

	done := make(chan error, 1)
	go func() {
		done <- Walk(ctx, root, WalkOptions{}, func(Entry) error { return nil })
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ctx 已取消时 Walk 应返回 context.Canceled，got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Walk 在 ctx 已取消时永不返回：dirQueue.active 泄漏 + pop 不检查 done → " +
			"worker 永久 cond.Wait，results 永不 close（goroutine 泄漏）")
	}
}

// TestQAWalkCancelMidWalkReturns 遍历中途取消：Walk 同样必须在有限时间内返回。
func TestQAWalkCancelMidWalkReturns(t *testing.T) {
	root := t.TempDir()
	// 造 8 个含文件的子目录：保证取消时队列里仍有待处理目录（命中 active 泄漏窗口）。
	for i := 0; i < 8; i++ {
		d := filepath.Join(root, "d"+string(rune('0'+i)))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		n := 0
		done <- Walk(ctx, root, WalkOptions{}, func(Entry) error {
			n++
			if n == 1 {
				cancel() // 消费第一条后就取消（模拟用户解绑）
			}
			return nil
		})
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("遍历中途取消后 Walk 未返回（goroutine 泄漏）")
	}
}

// TestQAWalkConcurrentCancel20Rounds 并发取消 20 轮（8 worker、深层目录、遍历
// 中途取消）：每轮都必须返回，且 goroutine 数不随轮次增长（±2 抖动）。
//
// 这是 P1-1 的"最狠"形态：dirQueue.pop() 先 active++ 再判 ctx，一旦 worker 在
// 取消后 pop 到目录却不 finish，active 永久 >0 → 其余 worker 永久 cond.Wait →
// results 不 close → 调用方（对账/索引预热）卡死且 goroutine 泄漏。
func TestQAWalkConcurrentCancel20Rounds(t *testing.T) {
	root := t.TempDir()
	qaBuildDeepTree(t, root, 2, 3, 2) // 深度 2、每层 3 个子目录、叶子 2 个文件

	base := qaStableG(t)
	const rounds = 20
	for i := 0; i < rounds; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Walk(ctx, root, WalkOptions{Concurrency: 8}, func(Entry) error {
				cancel() // 消费第一条就取消（模拟客户端中断/解绑）
				return nil
			})
		}()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("第 %d 轮：取消后应返回 context.Canceled，got %v", i+1, err)
			}
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatalf("第 %d/%d 轮：并发取消后 Walk 未返回（死锁 + goroutine 泄漏）", i+1, rounds)
		}
		cancel()
	}
	after := qaStableG(t)
	if after > base+2 {
		t.Fatalf("goroutine 随取消轮次增长（基线 %d → %d 轮后 %d）", base, rounds, after)
	}
	t.Logf("20/20 轮并发取消均返回；goroutine 基线 %d → %d", base, after)
}

// qaBuildDeepTree 造深度 depth、每层 fan 个子目录、叶子 leafFiles 个文件。
func qaBuildDeepTree(t *testing.T, dir string, depth, fan, leafFiles int) {
	t.Helper()
	if depth == 0 {
		for i := 0; i < leafFiles; i++ {
			p := filepath.Join(dir, "leaf"+string(rune('a'+i))+".txt")
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	for i := 0; i < fan; i++ {
		child := filepath.Join(dir, "d"+string(rune('a'+i)))
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		qaBuildDeepTree(t, child, depth-1, fan, leafFiles)
	}
}

// qaStableG 等 goroutine 收尾后返回稳定值（先宽限 1.5s，再要求连续 5 次采样一致）。
func qaStableG(t *testing.T) int {
	t.Helper()
	time.Sleep(1500 * time.Millisecond)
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
	t.Fatalf("goroutine 数未稳定（最后 %d）", prev)
	return prev
}
