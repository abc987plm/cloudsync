//go:build windows

// rdcw_windows_test.go：ReadDirectoryChangesW 触发器的真机测试。
package rdcw

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// waitTrigger 在超时内等一个匹配谓词的触发（丢弃不匹配的）。
func waitTrigger(t *testing.T, w *Watcher, timeout time.Duration, pred func(Trigger) bool) Trigger {
	t.Helper()
	seen := 0
	deadline := time.After(timeout)
	for {
		select {
		case tr, ok := <-w.Triggers():
			if !ok {
				t.Fatal("事件流已关闭")
			}
			seen++
			if pred(tr) {
				t.Logf("第 %d 个触发命中: %+v", seen, tr)
				return tr
			}
			t.Logf("第 %d 个触发未命中: %+v", seen, tr)
		case <-deadline:
			exited, lastErr := w.Diag()
			t.Fatalf("等待触发超时（已收 %d 个不匹配触发；loopExited=%v lastErr=%v）",
				seen, exited, lastErr)
		}
	}
}

// newTestWatcher 构造 watcher 并等它"武装"（首次 RDCW 调用发出）。
// RDCW 只报告调用之后发生的变更——武装前的写操作不会回放。
func newTestWatcher(t *testing.T, dir string) *Watcher {
	t.Helper()
	w, err := NewWatcher(dir)
	if err != nil {
		t.Fatalf("NewWatcher 失败: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	return w
}

func TestWatcherBasicActions(t *testing.T) {
	dir := t.TempDir()
	w := newTestWatcher(t, dir)
	defer w.Stop()

	// ① 创建 → added。
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr := waitTrigger(t, w, 5*time.Second, func(tr Trigger) bool {
		return tr.Kind == KindAdded && tr.Path == "a.txt"
	})
	if tr.Dir != dir {
		t.Fatalf("触发 Dir = %q", tr.Dir)
	}

	// ② 修改 → modified。
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("22"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitTrigger(t, w, 5*time.Second, func(tr Trigger) bool {
		return tr.Kind == KindModified && tr.Path == "a.txt"
	})

	// ③ 重命名 → OLD/NEW 对（RDCW 层面也有配对提示能力）。
	if err := os.Rename(filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	waitTrigger(t, w, 5*time.Second, func(tr Trigger) bool {
		return tr.Kind == KindRenameOld && tr.Path == "a.txt"
	})
	waitTrigger(t, w, 5*time.Second, func(tr Trigger) bool {
		return tr.Kind == KindRenameNew && tr.Path == "b.txt"
	})

	// ④ 删除 → removed。
	if err := os.Remove(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	waitTrigger(t, w, 5*time.Second, func(tr Trigger) bool {
		return tr.Kind == KindRemoved && tr.Path == "b.txt"
	})
}

func TestWatcherSubdirectoryPropagation(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	w := newTestWatcher(t, dir)
	defer w.Stop()

	// 子树内（递归）创建也必须触发。
	if err := os.WriteFile(filepath.Join(sub, "deep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitTrigger(t, w, 5*time.Second, func(tr Trigger) bool {
		return tr.Kind == KindAdded && tr.Path == `sub\deep.txt`
	})
}

func TestWatcherStopIdempotent(t *testing.T) {
	w, err := NewWatcher(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w.Stop()
	w.Stop() // 幂等，不得 panic
	// Stop 后事件流关闭。
	if _, ok := <-w.Triggers(); ok {
		t.Fatal("Stop 后事件流应关闭")
	}
}
