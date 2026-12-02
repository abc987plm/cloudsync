// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_m3_cacheusage_test.go —— `Mount.cacheUsed` 数据源 SumBytesByAccountPath 的独立取证（M3 V3）。
//
// 为什么另起文件：工程师自带的 cacheusage_prefix_test.go 与实现同源（同一套夹具、同一批
// 期望值），它绿了不代表 SQL 的**口径**就是契约口径。本文件用**自己造的数据**独立复算，
// 并且刻意把数据集设计成"四种最容易写错的边界各自都有诱饵行"：
//
//  1. 段前缀：docs 的子树 vs 兄弟目录 docs2（少了 "/" 就会误收）；
//  2. LIKE 转义：目录名含 % / _ 时不得当通配符（rel_path 存的是**转义后**的形态：
//     真实目录 `pa%th` → rel_path `pa%25th`，诱饵是 `pab25th`）；
//  3. 状态过滤：uncached（没有本地内容）与 corrupt（内容不可用）都不算占用；
//  4. 孤儿行：node_id IS NULL 的条目没有路径信息，只进账号根口径，不进任何子树。
//
// 另外两条**否定式**断言同样重要：空 account_id 必须报错（不能静默返回 0，
// "占用 0 字节"会把磁盘满的诊断方向带偏）；跨账号同名路径不得混算。
package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// qaM3DB 打开一个独立的临时索引库（不复用别的测试文件的夹具）。
func qaM3DB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), Options{Path: filepath.Join(t.TempDir(), "qa-m3.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// qaM3Account 写入驱动镜像 + 账号并返回账号 ID（cache_entries.account_id 有外键）。
func qaM3Account(t *testing.T, db *DB, id, alias string) string {
	t.Helper()
	ctx := context.Background()
	caps := model.Capability{DriveID: "qa-mock", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "qa-mock", "QA Mock", "1.0.0", caps); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	acc := &model.Account{ID: id, DriveID: "qa-mock", Alias: alias}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatalf("创建账号 %s 失败: %v", id, err)
	}
	return acc.ID
}

// qaM3Node 写入一个节点并返回 id；relPath 必须是**转义后**的形态（同 nodes.rel_path）。
func qaM3Node(t *testing.T, db *DB, accountID, relPath string) int64 {
	t.Helper()
	name := relPath
	for i := len(relPath) - 1; i >= 0; i-- {
		if relPath[i] == '/' {
			name = relPath[i+1:]
			break
		}
	}
	id, err := db.Nodes().Upsert(context.Background(),
		&model.Node{AccountID: accountID, RelPath: relPath, Name: name, Size: 1})
	if err != nil {
		t.Fatalf("写入节点 %q 失败: %v", relPath, err)
	}
	return id
}

// qaM3Entry 写入一条缓存条目；nodeID 为 nil 模拟 node_id IS NULL 的孤儿行。
func qaM3Entry(t *testing.T, db *DB, accountID, key string, nodeID *int64,
	state model.CacheState, bytes int64) {
	t.Helper()
	e := &model.CacheEntry{
		KeyHash: key, AccountID: accountID, CloudID: key, NodeID: nodeID,
		Version: "v1", Size: bytes, State: state, StorePath: "qa/" + key + ".data",
		BlockSize: model.DefaultBlockSize, BytesOnDisk: bytes,
		CreatedAt: 1, UpdatedAt: 1,
	}
	if err := db.CacheEntries().Upsert(context.Background(), e); err != nil {
		t.Fatalf("写入缓存条目 %s 失败: %v", key, err)
	}
}

// qaM3Fixture 是本用例的全部数据与对应的期望值（一次构造、多处复用）。
type qaM3Fixture struct {
	db  *DB
	acc string
}

// qaM3Sum 求和并断言数值。
func (f *qaM3Fixture) qaM3Sum(t *testing.T, prefix string, want int64) {
	t.Helper()
	got, err := f.db.CacheEntries().SumBytesByAccountPath(context.Background(), f.acc, prefix)
	if err != nil {
		t.Fatalf("SumBytesByAccountPath(%q) 失败: %v", prefix, err)
	}
	if got != want {
		t.Fatalf("SumBytesByAccountPath(%q) = %d，期望 %d", prefix, got, want)
	}
}

// TestQA_M3_V3_SumBytesByAccountPath 是 V3 的主用例（四类边界 + 跨账号隔离 + 空参数）。
func TestQA_M3_V3_SumBytesByAccountPath(t *testing.T) {
	db := qaM3DB(t)
	acc := qaM3Account(t, db, "qa-acc1", "QA 一号")
	other := qaM3Account(t, db, "qa-acc2", "QA 二号")

	// —— 1) 段前缀：docs 子树 + 两个诱饵（兄弟目录 docs2、别处的 other/docs）——
	docs := qaM3Node(t, db, acc, "docs")
	docsA := qaM3Node(t, db, acc, "docs/a")
	docsSub := qaM3Node(t, db, acc, "docs/sub")
	docsSubB := qaM3Node(t, db, acc, "docs/sub/b")
	docs2C := qaM3Node(t, db, acc, "docs2/c")
	otherDocsD := qaM3Node(t, db, acc, "other/docs/d")
	// —— 2) LIKE 转义：真实目录 `pa%th` 的 rel_path 是 `pa%25th`，诱饵 `pab25th`；
	//       `a_b` 的诱饵是 `axb`（_ 在 LIKE 里是"任意单字符"）——
	pctDir := qaM3Node(t, db, acc, "pa%25th")
	pctChild := qaM3Node(t, db, acc, "pa%25th/f")
	pctBait := qaM3Node(t, db, acc, "pab25th/g")
	underDir := qaM3Node(t, db, acc, "a_b")
	underChild := qaM3Node(t, db, acc, "a_b/f")
	underBait := qaM3Node(t, db, acc, "axb/f")
	// —— 3) 状态过滤：这两个目录下各放一条不可用状态 ——
	uncachedDir := qaM3Node(t, db, acc, "docs/b-uncached")
	corruptDir := qaM3Node(t, db, acc, "docs/c-corrupt")

	qaM3Entry(t, db, acc, "e-docs", &docs, model.CacheCached, 100)
	qaM3Entry(t, db, acc, "e-docs-a", &docsA, model.CachePartial, 200)
	qaM3Entry(t, db, acc, "e-docs-sub", &docsSub, model.CacheCached, 0) // 目录节点本身 0 字节
	qaM3Entry(t, db, acc, "e-docs-sub-b", &docsSubB, model.CacheCached, 400)
	qaM3Entry(t, db, acc, "e-docs2-c", &docs2C, model.CacheCached, 800)
	qaM3Entry(t, db, acc, "e-other-docs-d", &otherDocsD, model.CacheCached, 1600)
	qaM3Entry(t, db, acc, "e-pct-dir", &pctDir, model.CacheCached, 10)
	qaM3Entry(t, db, acc, "e-pct-child", &pctChild, model.CacheCached, 20)
	qaM3Entry(t, db, acc, "e-pct-bait", &pctBait, model.CacheCached, 40)
	qaM3Entry(t, db, acc, "e-under-dir", &underDir, model.CacheCached, 80)
	qaM3Entry(t, db, acc, "e-under-child", &underChild, model.CacheCached, 160)
	qaM3Entry(t, db, acc, "e-under-bait", &underBait, model.CacheCached, 320)
	qaM3Entry(t, db, acc, "e-uncached", &uncachedDir, model.CacheUncached, 3200)
	qaM3Entry(t, db, acc, "e-corrupt", &corruptDir, model.CacheCorrupt, 6400)
	// —— 4) 孤儿行：node_id IS NULL ——
	qaM3Entry(t, db, acc, "e-orphan", nil, model.CacheCached, 12800)
	// 跨账号同名路径（acc2 的 docs 不得混入 acc1）
	otherDocs := qaM3Node(t, db, other, "docs")
	qaM3Entry(t, db, other, "e-other-account-docs", &otherDocs, model.CacheCached, 25600)

	f := &qaM3Fixture{db: db, acc: acc}

	cases := []struct {
		name   string
		prefix string
		want   int64
	}{
		// 100(docs 自身) + 200(docs/a) + 0(docs/sub) + 400(docs/sub/b)
		{"子树 docs 含自身、含多层子目录、不含 docs2/other", "docs", 700},
		{"前缀首尾斜杠容错", "/docs/", 700},
		{"更深一层子树", "docs/sub", 400},
		{"兄弟目录 docs2 不被 docs 误收", "docs2", 800},
		{"路径中间的 docs 段不算 docs 子树", "other/docs", 1600},
		// % 转义：只收 pa%25th 自身 10 + 其子 20，诱饵 pab25th/g=40 不得混入
		{"% 不是通配符（不吃 pab25th）", "pa%25th", 30},
		// _ 转义：只收 a_b 自身 80 + 其子 160，诱饵 axb/f=320 不得混入
		{"_ 不是通配符（不吃 axb）", "a_b", 240},
		// 状态过滤：uncached / corrupt 都不算占用
		{"uncached 条目不计入", "docs/b-uncached", 0},
		{"corrupt 条目不计入", "docs/c-corrupt", 0},
		{"不存在的子树返回 0", "nope", 0},
		// 账号根口径：含孤儿行，但不含 acc2
		{"账号根含孤儿行", "",
			100 + 200 + 0 + 400 + 800 + 1600 + 10 + 20 + 40 + 80 + 160 + 320 + 12800},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { f.qaM3Sum(t, tc.prefix, tc.want) })
	}

	// 账号隔离：acc2 只看得到自己的 25600。
	if got, err := db.CacheEntries().SumBytesByAccountPath(context.Background(), other, "docs"); err != nil || got != 25600 {
		t.Fatalf("acc2/docs = %d, err=%v，期望 25600", got, err)
	}
	// 空 account_id 必须是可判定的参数错误（不能静默 0）。
	_, err := db.CacheEntries().SumBytesByAccountPath(context.Background(), "", "docs")
	if err == nil {
		t.Fatal("空 account_id 静默返回成功：0 会被 UI 当成「该挂载盘没占用缓存」")
	}
	if code := model.CodeOf(err); code != model.CodeParamInvalid {
		t.Fatalf("空 account_id 的错误码 = %s，期望 %s", code, model.CodeParamInvalid)
	}
}

// TestQA_M3_V3_OrphanRowsOnlyInAccountRoot 单独锁定"孤儿行只进账号根"这条口径。
// 为什么单列：这是唯一一条"少算比多算更可接受"的取舍（无路径信息时猜子树会撒谎），
// 一旦有人给它加上"按 account 前缀猜"的逻辑，子树口径就会开始虚高。
func TestQA_M3_V3_OrphanRowsOnlyInAccountRoot(t *testing.T) {
	db := qaM3DB(t)
	acc := qaM3Account(t, db, "qa-acc1", "QA 孤儿")
	docs := qaM3Node(t, db, acc, "docs")
	qaM3Entry(t, db, acc, "e-docs", &docs, model.CacheCached, 512)
	qaM3Entry(t, db, acc, "e-orphan", nil, model.CacheCached, 4096)

	f := &qaM3Fixture{db: db, acc: acc}
	f.qaM3Sum(t, "docs", 512)  // 子树不见孤儿
	f.qaM3Sum(t, "", 512+4096) // 账号根看得见孤儿
}
