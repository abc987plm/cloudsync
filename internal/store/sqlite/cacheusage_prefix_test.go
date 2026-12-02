// SPDX-License-Identifier: AGPL-3.0-or-later
// cacheusage_prefix_test.go —— cache_entries 按「账号 + 相对路径子树」汇总（M3 P3）。
//
// openapi 的 `Mount.cacheUsed` 是"该挂载盘当前缓冲占用"。挂载只声明「账号 + 账号内
// 相对路径」，而 cache_entries 只有 account_id/node_id/bytes_on_disk，路径在 nodes.rel_path，
// 所以汇总必须是 JOIN + 前缀匹配。这里把四条容易写错的口径钉住：
//  1. 前缀按整段匹配："docs" 不能把 "docs2" 算进来（少了 "/" 分隔就会）；
//  2. LIKE 必须转义：目录名含 % / _ 时不得当通配符（同 pins 双解码那类"路径特殊字符"缺陷）；
//  3. 只统计 cached/partial：uncached/corrupt 不算占用；
//  4. node_id IS NULL 的孤儿行只进账号根口径，不进任何子树口径。
package sqlite

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// seedUsageNode 写入一个节点并返回其 id。
func seedUsageNode(t *testing.T, db *DB, accountID, relPath string) int64 {
	t.Helper()
	ctx := context.Background()
	name := relPath
	if i := lastSlash(relPath); i >= 0 {
		name = relPath[i+1:]
	}
	n := &model.Node{AccountID: accountID, RelPath: relPath, Name: name, Size: 1}
	id, err := db.Nodes().Upsert(ctx, n)
	if err != nil {
		t.Fatalf("写入节点失败 rel=%s: %v", relPath, err)
	}
	return id
}

// lastSlash 返回最后一个 '/' 的下标（-1 = 没有）。
func lastSlash(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return i
		}
	}
	return -1
}

// seedCacheEntry 写入一条缓存条目；nodeID 为 nil 时模拟 node_id IS NULL 的孤儿行。
func seedCacheEntry(t *testing.T, db *DB, accountID, key string, nodeID *int64,
	state model.CacheState, bytes int64) {
	t.Helper()
	e := &model.CacheEntry{
		KeyHash: key, AccountID: accountID, CloudID: key, NodeID: nodeID,
		Version: "v1", Size: bytes, State: state, StorePath: "cache/" + key + ".data",
		BlockSize: model.DefaultBlockSize, BytesOnDisk: bytes,
		CreatedAt: 1, UpdatedAt: 1,
	}
	if err := db.CacheEntries().Upsert(context.Background(), e); err != nil {
		t.Fatalf("写入缓存条目失败 %s: %v", key, err)
	}
}

// TestSumBytesByAccountPath 四条口径各自的断言。
func TestSumBytesByAccountPath(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	acc := seedAccount(t, db, "acc1", "占用测试")
	other := seedAccount(t, db, "acc2", "另一个账号")

	docs := seedUsageNode(t, db, acc, "docs")
	docsA := seedUsageNode(t, db, acc, "docs/a.txt")
	docsB := seedUsageNode(t, db, acc, "docs/b.txt")
	docs2 := seedUsageNode(t, db, acc, "docs2")
	// rel_path 存的是**转义形态**：真实目录名 `pa%th` → rel_path `pa%25th`，
	// 真实名 `pab25th` → rel_path `pab25th`。未转义的 LIKE 模式 "pa%25th/%"
	// 会把后者也算进来（% 当通配符），这正是要阻的误匹配。
	pct := seedUsageNode(t, db, acc, "pa%25th")
	pctChild := seedUsageNode(t, db, acc, "pa%25th/f.txt")
	pctLike := seedUsageNode(t, db, acc, "pab25th")
	pctLikeChild := seedUsageNode(t, db, acc, "pab25th/f.txt")
	// 下划线同理：`_` 在 LIKE 里是"任意单字符"，不转义会把 axb 当成 a_b。
	under := seedUsageNode(t, db, acc, "a_b")
	underChild := seedUsageNode(t, db, acc, "a_b/f.txt")
	underLike := seedUsageNode(t, db, acc, "axb")
	underLikeChild := seedUsageNode(t, db, acc, "axb/f.txt")

	seedCacheEntry(t, db, acc, "k-docs", &docs, model.CacheCached, 100)
	seedCacheEntry(t, db, acc, "k-docs-a", &docsA, model.CacheCached, 200)
	// uncached：没有本地内容，不能算占用。
	seedCacheEntry(t, db, acc, "k-docs-b", &docsB, model.CacheUncached, 300)
	// 同前缀但是兄弟目录：字符串前缀匹配会误收，按 "docs/" 段匹配才不会。
	seedCacheEntry(t, db, acc, "k-docs2", &docs2, model.CacheCached, 400)
	seedCacheEntry(t, db, acc, "k-pct", &pct, model.CacheCached, 500)
	seedCacheEntry(t, db, acc, "k-pct-child", &pctChild, model.CacheCached, 50)
	seedCacheEntry(t, db, acc, "k-pct-like", &pctLike, model.CachePartial, 600)
	seedCacheEntry(t, db, acc, "k-pct-like-child", &pctLikeChild, model.CacheCached, 60)
	seedCacheEntry(t, db, acc, "k-under", &under, model.CacheCached, 700)
	seedCacheEntry(t, db, acc, "k-under-child", &underChild, model.CacheCached, 70)
	seedCacheEntry(t, db, acc, "k-under-like", &underLike, model.CacheCached, 800)
	seedCacheEntry(t, db, acc, "k-under-like-child", &underLikeChild, model.CacheCached, 80)
	// node_id IS NULL 的孤儿行：只进账号根口径。
	seedCacheEntry(t, db, acc, "k-orphan", nil, model.CacheCached, 9000)
	// 别的账号的同名路径不得混入。
	otherDocs := seedUsageNode(t, db, other, "docs")
	seedCacheEntry(t, db, other, "k-other-docs", &otherDocs, model.CacheCached, 90000)

	cases := []struct {
		name   string
		prefix string
		want   int64
	}{
		{"子树 docs（含自身，不含 docs2）", "docs", 300},
		{"前后斜杠容错", "/docs/", 300},
		{"uncached 条目不计入", "docs/b.txt", 0},
		{"% 不当通配符（不匹配 pab25th 子树）", "pa%25th", 500 + 50},
		{"_ 不当通配符（不匹配 axb 子树）", "a_b", 700 + 70},
		{"账号根 = 该账号全部条目（含 node_id 为 NULL）",
			"", 100 + 200 + 400 + 500 + 50 + 600 + 60 + 700 + 70 + 800 + 80 + 9000},
		{"不存在的子树", "nope", 0},
	}
	for _, tc := range cases {
		got, err := db.CacheEntries().SumBytesByAccountPath(ctx, acc, tc.prefix)
		if err != nil {
			t.Fatalf("%s：汇总失败: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s：SumBytesByAccountPath(%q) = %d，期望 %d", tc.name, tc.prefix, got, tc.want)
		}
	}

	// 账号隔离：acc2 只看得到自己的 90000。
	if got, err := db.CacheEntries().SumBytesByAccountPath(ctx, other, "docs"); err != nil || got != 90000 {
		t.Fatalf("acc2/docs = %d, err=%v，期望 90000", got, err)
	}
	// 空 account_id 是可判定的参数错误，不静默返回 0（0 会被当成"占用为零"）。
	if _, err := db.CacheEntries().SumBytesByAccountPath(ctx, "", "docs"); err == nil {
		t.Fatal("空 account_id 应返回 PARAM_INVALID，而不是静默 0")
	}
}

// TestSumBytesByAccountPathExcludesCorrupt corrupt 的内容不可用，不计入占用。
func TestSumBytesByAccountPathExcludesCorrupt(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	acc := seedAccount(t, db, "acc1", "损坏过滤")
	id := seedUsageNode(t, db, acc, "docs/x.bin")
	seedCacheEntry(t, db, acc, "k-corrupt", &id, model.CacheCorrupt, 512)

	if got, err := db.CacheEntries().SumBytesByAccountPath(ctx, acc, "docs"); err != nil || got != 0 {
		t.Fatalf("corrupt 条目的占用 = %d, err=%v，期望 0", got, err)
	}
}
