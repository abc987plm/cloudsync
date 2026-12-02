// SPDX-License-Identifier: AGPL-3.0-or-later
// evict_dehydrate_qa_test.go —— QA 独立取证：V4② 脱水钩子失败时该条被跳过且 MarkEvicted 未被调用。
//
// 为什么需要这个用例：只看 EvictReport.Skipped 不能证明"账目没丢"——实现完全可能
// 一边报 skipped 一边照样 MarkEvicted，让 DB 声称已淘汰但占位文件仍水合。
// 这里在 store 边界放一个 MarkEvicted 计数代理，直接证明落库调用次数为 0；
// 再用一例钩子成功的对照组证明代理确实接上了（避免假绿）。
package cache

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// qaMarkEvictSpy 包裹真实 CacheEntryStore，只在 MarkEvicted 处计数并透传。
type qaMarkEvictSpy struct {
	store.CacheEntryStore
	mu    sync.Mutex
	calls int
}

func (s *qaMarkEvictSpy) MarkEvicted(ctx context.Context, keyHash string, atMs int64) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.CacheEntryStore.MarkEvicted(ctx, keyHash, atMs)
}

func (s *qaMarkEvictSpy) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// qaSeedEvictCandidate 写一个"1 小时前访问过"的候选条目，并同步 manager 的 used 记账。
func qaSeedEvictCandidate(t *testing.T, h *harness, cloudID, content string) (string, string) {
	t.Helper()
	t0 := time.Unix(1_700_000_000, 0)
	key := h.seedEntry(t, cloudID, "v1", 4096, t0.Add(-2*time.Hour), 1)
	dataPath := h.mgr.Layout().DataPath(key)
	if err := os.MkdirAll(dirOf(dataPath), 0o750); err != nil {
		t.Fatalf("建数据目录失败: %v", err)
	}
	if err := os.WriteFile(dataPath, []byte(content), 0o600); err != nil {
		t.Fatalf("写 .data 失败: %v", err)
	}
	return key, dataPath
}

// TestQA_EvictDehydrateFailureNeverMarksEvicted 是 V4② 的主取证。
func TestQA_EvictDehydrateFailureNeverMarksEvicted(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	h := newHarness(t, DefaultConfig(), t0)
	key, dataPath := qaSeedEvictCandidate(t, h, "qa-evict-fail", "must-survive")

	spy := &qaMarkEvictSpy{CacheEntryStore: h.db.CacheEntries()}
	ev := NewEvictor(spy, h.mgr.Layout(), h.clock, h.mgr.stats, &h.mgr.used)
	hookCalls := 0
	ev.SetDehydrateHook(func(_ context.Context, gotKey, gotPath string) (int64, error) {
		hookCalls++
		if gotKey != key || gotPath != dataPath {
			t.Fatalf("钩子入参 = %s/%s，期望 %s/%s", gotKey, gotPath, key, dataPath)
		}
		return 0, errors.New("qa: CfAPI 脱水失败")
	})

	rep, err := ev.Run(h.ctx, 0)
	if err != nil && !errors.Is(err, ErrNoEvictable) {
		t.Fatalf("淘汰执行失败: %v", err)
	}
	if hookCalls != 1 {
		t.Fatalf("脱水钩子调用次数 = %d，期望 1", hookCalls)
	}
	// 核心断言：脱水失败时绝不调用 MarkEvicted（账目必须保留）。
	if calls := spy.count(); calls != 0 {
		t.Fatalf("脱水失败却调用了 MarkEvicted %d 次，缓存账目被错误清空", calls)
	}
	if rep.Evicted != 0 || rep.Skipped == 0 {
		t.Fatalf("报告 = %+v，期望 evicted=0 且 skipped>0", rep)
	}
	got, err := os.ReadFile(dataPath)
	if err != nil || string(got) != "must-survive" {
		t.Fatalf("脱水失败却删/改了 .data: got=%q err=%v", got, err)
	}
	entry, err := h.db.CacheEntries().Get(h.ctx, key)
	if err != nil || entry.State != model.CacheCached || entry.BytesOnDisk != 4096 {
		t.Fatalf("条目账目被改动: entry=%+v err=%v", entry, err)
	}
}

// TestQA_EvictDehydrateSuccessDoesMarkEvicted 是对照组：证明上面的 spy 真的接在链路上，
// 否则"0 次 MarkEvicted"可能只是因为 spy 根本没被调用（假绿）。
func TestQA_EvictDehydrateSuccessDoesMarkEvicted(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	h := newHarness(t, DefaultConfig(), t0)
	_, _ = qaSeedEvictCandidate(t, h, "qa-evict-ok", "disposable")

	spy := &qaMarkEvictSpy{CacheEntryStore: h.db.CacheEntries()}
	ev := NewEvictor(spy, h.mgr.Layout(), h.clock, h.mgr.stats, &h.mgr.used)
	ev.SetDehydrateHook(func(context.Context, string, string) (int64, error) { return 4096, nil })

	rep, err := ev.Run(h.ctx, 0)
	if err != nil && !errors.Is(err, ErrNoEvictable) {
		t.Fatalf("淘汰执行失败: %v", err)
	}
	if rep.Evicted != 1 {
		t.Fatalf("对照组应淘汰 1 条，实际 %+v", rep)
	}
	if calls := spy.count(); calls != 1 {
		t.Fatalf("对照组 MarkEvicted 调用次数 = %d，期望 1（spy 未接线）", calls)
	}
}
