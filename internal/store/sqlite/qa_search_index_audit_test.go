// qa_search_index_audit_test.go：QA 对 search 数据面的独立审计（存储层）。
//
// 覆盖两条"看起来做了、其实可能没做"的门槛：
//  1. **真的走索引**：`scope=all` 的前缀检索必须命中 idx_nodes_search，
//     而不是退化为全表扫描（把范围比较改回 LIKE 会静默劣化，结果集却完全正确）；
//  2. **迁移**：全新库是 v7；从 v6 库升级到 v7 且 idx_nodes_search 存在。
//
// 刻意不引用被测方的 search_test.go：它的 searchPlanSQL 断言若与 Search 的 SQL 脱节，
// 就会变成对一段死字符串的断言。这里同样用 searchPlanSQL（它是生产代码里的唯一
// 计划入口），但额外做两件事来降低这个风险：
//   - 先断言索引本身存在于 schema（migration 真的建了）；
//   - 再断言同一批数据的查询结果与索引无关地正确（前缀边界不漏不多）。
package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// qaOpenDB 打开一个全新的索引库（不复用其它测试文件的 helper）。
func qaOpenDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), Options{Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// qaSeedAccount 写入驱动镜像 + 账号，返回账号 ID。
func qaSeedAccount(t *testing.T, db *DB, id, alias string) string {
	t.Helper()
	ctx := context.Background()
	caps := model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "mock", "Mock 驱动", "1.0.0", caps); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	acc := &model.Account{ID: id, DriveID: "mock", Alias: alias}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	return acc.ID
}

// qaNode 造一条最小可用节点行（parent_id 留 NULL，与对账 poll 建行一致）。
func qaNode(accountID, relPath, name string) model.Node {
	return model.Node{
		AccountID: accountID, RelPath: relPath, Name: name,
		Size: int64(len(name)), SizeKnown: true, MtimeCloud: 1000,
		Origin: model.OriginCloudScan,
	}
}

// qaPlan 取查询的执行计划文本。scope=all 走纯 name_lower 范围扫描，
// 这是唯一能证明"新索引真的被用上"的口径（scope=account 时 SQLite 可能选
// idx_nodes_path 做账号前缀扫描，测不出新旧索引的分水岭）。
func qaPlan(t *testing.T, db *DB, q store.NodeSearchQuery) string {
	t.Helper()
	sqlText, args := searchPlanSQL(q)
	rows, err := db.read.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+sqlText, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", err)
	}
	defer func() { _ = rows.Close() }()

	details := make([]string, 0, 4)
	for rows.Next() {
		var (
			id, parent, notUsed int
			detail              string
		)
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("读取执行计划失败: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历执行计划失败: %v", err)
	}
	return strings.Join(details, " | ")
}

// TestQA_SearchUsesIdxNodesSearch 对应 C16：
// 索引存在 + scope=all 的前缀检索走 idx_nodes_search（不退化为全表扫描）。
func TestQA_SearchUsesIdxNodesSearch(t *testing.T) {
	db := qaOpenDB(t)
	ctx := context.Background()
	acc := qaSeedAccount(t, db, "acc-idx", "索引盘")
	if err := db.Nodes().UpsertBatch(ctx, []model.Node{
		qaNode(acc, "a/target.txt", "target.txt"),
		qaNode(acc, "b/other.txt", "other.txt"),
	}); err != nil {
		t.Fatalf("写入节点失败: %v", err)
	}

	// ① 索引本身必须由迁移建出来（否则下面"用到索引"的断言会退化成空话）。
	var name string
	if err := db.read.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_nodes_search'`).Scan(&name); err != nil {
		t.Fatalf("idx_nodes_search 不存在（v7 迁移没建索引）: %v", err)
	}

	// ② scope=all：纯 name_lower 范围扫描 → 必须命中 idx_nodes_search。
	planAll := qaPlan(t, db, store.NodeSearchQuery{
		Scope: store.SearchScopeAll, Keyword: "target", Limit: searchMaxResults,
	})
	t.Logf("scope=all 执行计划: %s", planAll)
	if !strings.Contains(planAll, "idx_nodes_search") {
		t.Fatalf("scope=all 未使用 idx_nodes_search：%s（范围比较可能被改回 LIKE）", planAll)
	}

	// ③ scope=account：记录计划（SQLite 可能选 idx_nodes_path 做账号前缀扫描，
	//    这不算缺陷，但不能退化为全表扫描）。
	planAcct := qaPlan(t, db, store.NodeSearchQuery{
		Scope: store.SearchScopeAccount, AccountID: acc, Keyword: "target", Limit: searchMaxResults,
	})
	t.Logf("scope=account 执行计划: %s", planAcct)
	if strings.Contains(planAcct, "SCAN nodes") && !strings.Contains(planAcct, "USING INDEX") &&
		!strings.Contains(planAcct, "USING COVERING INDEX") {
		t.Fatalf("scope=account 退化为全表扫描：%s", planAcct)
	}

	// ④ 结果正确性（与索引无关的独立断言）：前缀 'target' 只命中 1 条，
	//    且大小写折叠（'TARGET' 由调用方折叠，这里验 store 的比较语义）。
	res, err := db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeAll, Keyword: "target", Limit: searchMaxResults,
	})
	if err != nil {
		t.Fatalf("搜索失败: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].Name != "target.txt" || res.Truncated {
		t.Fatalf("前缀检索结果 = %+v（truncated=%v），期望恰好 target.txt", res.Items, res.Truncated)
	}
}

// TestQA_MigrateV6ToV7 对应 E25：
// 全新库 → user_version==7；从 v6 库升级 → 7 且 idx_nodes_search 存在。
func TestQA_MigrateV6ToV7(t *testing.T) {
	ctx := context.Background()

	// ① 全新库直接到当前最高版本（M3 迁移 v8 后不再是固定 7；
	//    这里跟随 SupportedUserVersion，避免每加一个迁移就改一次断言）。
	fresh := qaOpenDB(t)
	v, err := fresh.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("读 user_version 失败: %v", err)
	}
	if v != SupportedUserVersion() {
		t.Fatalf("全新库 user_version = %d，期望 %d", v, SupportedUserVersion())
	}
	if !qaIndexExists(t, fresh, "idx_nodes_search") {
		t.Fatal("全新库缺 idx_nodes_search")
	}

	// ② 手工造一个 v6 库（只应用 0001~0006），再走 Open() 升级。
	dir := t.TempDir()
	path := filepath.Join(dir, "v6.db")
	raw, err := sql.Open(driverName, buildDSN(path, false))
	if err != nil {
		t.Fatalf("打开裸连接失败: %v", err)
	}
	files, err := migrationFiles()
	if err != nil {
		t.Fatalf("枚举迁移失败: %v", err)
	}
	for _, f := range files {
		ver, ok := versionOf(f)
		if !ok || ver > 6 {
			continue
		}
		if err := applyMigration(ctx, raw, f, ver); err != nil {
			t.Fatalf("应用迁移 %s 失败: %v", f, err)
		}
	}
	var v6 int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v6); err != nil {
		t.Fatalf("读 v6 user_version 失败: %v", err)
	}
	if v6 != 6 {
		t.Fatalf("构造的库 user_version = %d，期望 6", v6)
	}
	var n int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_nodes_search'`).Scan(&n); err != nil {
		t.Fatalf("查 v6 库索引失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("v6 库里不该有 idx_nodes_search（构造失败）")
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关闭裸连接失败: %v", err)
	}

	upgraded, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatalf("升级打开失败: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	v, err = upgraded.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("升级后读 user_version 失败: %v", err)
	}
	if v != SupportedUserVersion() {
		t.Fatalf("升级后 user_version = %d，期望 %d", v, SupportedUserVersion())
	}
	if !qaIndexExists(t, upgraded, "idx_nodes_search") {
		t.Fatal("v6 → v7 升级后缺 idx_nodes_search")
	}
}

// qaIndexExists 判断索引是否存在。
func qaIndexExists(t *testing.T, db *DB, index string) bool {
	t.Helper()
	var n int
	if err := db.read.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&n); err != nil {
		t.Fatalf("查索引 %s 失败: %v", index, err)
	}
	return n > 0
}
