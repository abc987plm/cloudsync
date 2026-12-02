package cache

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestEvictDehydrateFailureSkipsEntry 是 T-21 的关键回归：
// 脱水失败时如果照旧删 .data + MarkEvicted，缓存账目会说"已淘汰"，
// 但占位文件仍是水合形态——用户下次打开读到全 0。这里必须整条跳过。
func TestEvictDehydrateFailureSkipsEntry(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	h := newHarness(t, DefaultConfig(), t0)
	key := h.seedEntry(t, "dehydrate.txt", "v1", 4096,
		t0.Add(-2*time.Hour), 1)
	dataPath := h.mgr.Layout().DataPath(key)
	if err := os.MkdirAll(dirOf(dataPath), 0o750); err != nil {
		t.Fatalf("建数据目录失败: %v", err)
	}
	if err := os.WriteFile(dataPath, []byte("cached"), 0o600); err != nil {
		t.Fatalf("写缓存数据失败: %v", err)
	}
	calls := 0
	h.mgr.SetDehydrateHook(func(_ context.Context, gotKey, gotPath string) (int64, error) {
		calls++
		if gotKey != key || gotPath != dataPath {
			t.Fatalf("钩子收到 key=%s path=%s，期望 %s / %s", gotKey, gotPath, key, dataPath)
		}
		return 0, errors.New("cfapi 脱水失败")
	})

	rep, err := h.mgr.Evictor().Run(h.ctx, 0)
	if err != nil && !errors.Is(err, ErrNoEvictable) {
		t.Fatalf("淘汰失败: %v", err)
	}
	if calls != 1 {
		t.Fatalf("脱水钩子调用次数 = %d，期望 1", calls)
	}
	if rep.Evicted != 0 || rep.Skipped == 0 {
		t.Fatalf("报告 = %+v，期望 evicted=0 且 skipped>0", rep)
	}
	entry, err := h.db.CacheEntries().Get(h.ctx, key)
	if err != nil {
		t.Fatalf("读缓存条目失败: %v", err)
	}
	if entry.State != model.CacheCached {
		t.Fatalf("脱水失败后状态被改成 %s，必须保持 cached", entry.State)
	}
	if _, err := os.Stat(dataPath); err != nil {
		t.Fatalf("脱水失败却删掉了 .data: %v", err)
	}
}

// TestEvictDehydrateSuccessContinues 验证脱水成功后仍按原流程淘汰（不能因为加钩子就永不淘汰）。
func TestEvictDehydrateSuccessContinues(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	h := newHarness(t, DefaultConfig(), t0)
	key := h.seedEntry(t, "dehydrate-ok.txt", "v1", 4096,
		t0.Add(-2*time.Hour), 1)
	dataPath := h.mgr.Layout().DataPath(key)
	if err := os.MkdirAll(dirOf(dataPath), 0o750); err != nil {
		t.Fatalf("建数据目录失败: %v", err)
	}
	if err := os.WriteFile(dataPath, []byte("cached"), 0o600); err != nil {
		t.Fatalf("写缓存数据失败: %v", err)
	}
	h.mgr.SetDehydrateHook(func(context.Context, string, string) (int64, error) { return 4096, nil })

	rep, err := h.mgr.Evictor().Run(h.ctx, 0)
	if err != nil && !errors.Is(err, ErrNoEvictable) {
		t.Fatalf("淘汰失败: %v", err)
	}
	if rep.Evicted != 1 || rep.FreedBytes != 4096 {
		t.Fatalf("报告 = %+v，期望淘汰 1 条释放 4096", rep)
	}
	entry, err := h.db.CacheEntries().Get(h.ctx, key)
	if err != nil {
		t.Fatalf("读缓存条目失败: %v", err)
	}
	if entry.State != model.CacheUncached {
		t.Fatalf("淘汰后状态 = %s，期望 uncached", entry.State)
	}
}

// dirOf 返回文件所在目录（测试内避免额外路径包依赖）。
func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' || p[i] == '\\' {
			return p[:i]
		}
	}
	return "."
}
