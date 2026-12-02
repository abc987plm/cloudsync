// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_mount_usage_test.go —— 适配器回填 `Mount.cacheUsed` 的接线（M3 P3）。
//
// 为什么单测这一层：`cacheUsed` 没有 DB 列，是适配器按「账号 + 账号内相对路径」
// 现算的只读派生字段。这里断言三件事：
//  1. 账号与相对路径原样传给存储层（传错就等于统计了别的盘）；
//  2. 汇总值写进行结构；
//  3. 存储层报错时**上抛**而不是填 0（"占用 0 字节"的假数字会被 UI 当真）。
package app

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// fakeUsageEntries 只实现本用例用到的 SumBytesByAccountPath，其余方法经内嵌接口透传
// （未实现的方法一旦被调用会 panic，正好暴露"偷偷多了个依赖"）。
type fakeUsageEntries struct {
	store.CacheEntryStore
	gotAccount string
	gotPrefix  string
	sum        int64
	err        error
}

func (f *fakeUsageEntries) SumBytesByAccountPath(_ context.Context, accountID, relPathPrefix string) (int64, error) {
	f.gotAccount, f.gotPrefix = accountID, relPathPrefix
	if f.err != nil {
		return 0, f.err
	}
	return f.sum, nil
}

// fakeUsageStore 只提供 CacheEntries()，其余 store.Store 方法经内嵌接口透传。
type fakeUsageStore struct {
	store.Store
	entries store.CacheEntryStore
}

func (f fakeUsageStore) CacheEntries() store.CacheEntryStore { return f.entries }

// TestDecorateMountUsageFillsCacheUsed 账号/前缀透传 + 值回填。
func TestDecorateMountUsageFillsCacheUsed(t *testing.T) {
	entries := &fakeUsageEntries{sum: 4242}
	adapter := &mountManagerAdapter{store: fakeUsageStore{entries: entries}}
	row := &model.Mount{ID: "m1", AccountID: "acc1", CloudRelPath: "docs/sub"}

	if err := adapter.decorateMountUsage(context.Background(), row); err != nil {
		t.Fatalf("回填 cacheUsed 失败: %v", err)
	}
	if entries.gotAccount != "acc1" || entries.gotPrefix != "docs/sub" {
		t.Fatalf("查询参数 = (%q, %q)，期望 (acc1, docs/sub)", entries.gotAccount, entries.gotPrefix)
	}
	if row.CacheUsed != 4242 {
		t.Fatalf("CacheUsed = %d，期望 4242", row.CacheUsed)
	}
}

// TestDecorateMountUsageAccountRoot 账号根（cloudPath 为空）走"该账号全部条目"口径。
func TestDecorateMountUsageAccountRoot(t *testing.T) {
	entries := &fakeUsageEntries{sum: 7}
	adapter := &mountManagerAdapter{store: fakeUsageStore{entries: entries}}
	row := &model.Mount{AccountID: "acc1"}

	if err := adapter.decorateMountUsage(context.Background(), row); err != nil {
		t.Fatalf("回填 cacheUsed 失败: %v", err)
	}
	if entries.gotPrefix != "" {
		t.Fatalf("账号根的前缀应为空串，实际 %q", entries.gotPrefix)
	}
	if row.CacheUsed != 7 {
		t.Fatalf("CacheUsed = %d，期望 7", row.CacheUsed)
	}
}

// TestDecorateMountUsagePropagatesError 存储层失败必须上抛，绝不填 0 冒充"无占用"。
func TestDecorateMountUsagePropagatesError(t *testing.T) {
	boom := errors.New("store io 失败")
	adapter := &mountManagerAdapter{store: fakeUsageStore{entries: &fakeUsageEntries{err: boom}}}
	row := &model.Mount{AccountID: "acc1", CloudRelPath: "docs"}

	if err := adapter.decorateMountUsage(context.Background(), row); !errors.Is(err, boom) {
		t.Fatalf("错误未上抛: %v", err)
	}
	if row.CacheUsed != 0 {
		t.Fatalf("出错时不得写入占位值，实际 CacheUsed=%d", row.CacheUsed)
	}
}

// TestCacheLimitOrDefault 契约 cacheLimit default -1（跟随全局上限）。
func TestCacheLimitOrDefault(t *testing.T) {
	if got := cacheLimitOrDefault(nil); got != -1 {
		t.Fatalf("省略 cacheLimit 应默认 -1（跟随全局），实际 %d", got)
	}
	zero := int64(0)
	if got := cacheLimitOrDefault(&zero); got != 0 {
		t.Fatalf("显式 0 应原样保留，实际 %d", got)
	}
	n := int64(2 << 30)
	if got := cacheLimitOrDefault(&n); got != 2<<30 {
		t.Fatalf("显式值应原样保留，实际 %d", got)
	}
}
