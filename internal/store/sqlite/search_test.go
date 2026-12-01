package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// mustSeedNodes 批量写入节点（失败即 Fatal）。
func mustSeedNodes(t *testing.T, db *DB, nodes []model.Node) {
	t.Helper()
	if err := db.Nodes().UpsertBatch(context.Background(), nodes); err != nil {
		t.Fatalf("批量写入节点失败: %v", err)
	}
}

// newNode 造一条最小可用的节点行（name 与 relPath 均由调用方给）。
func newNode(accountID, relPath, name string, isDir bool) model.Node {
	return model.Node{
		AccountID:  accountID,
		RelPath:    relPath,
		Name:       name,
		IsDir:      isDir,
		Size:       int64(len(name)),
		SizeKnown:  true,
		MtimeCloud: 1000,
		Origin:     model.OriginCloudScan,
	}
}

// TestSearchScopes 覆盖 T01 验收点①：账号内前缀命中、跨账号、dir 子树（不含目录自身）、
// trashed 过滤、大小写折叠、中文前缀。
func TestSearchScopes(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	acc1 := seedAccount(t, db, "acc-1", "盘一")
	acc2 := seedAccount(t, db, "acc-2", "盘二")

	nodes := []model.Node{
		// acc1 的 docs 子树：2 条 report-* 命中 + 1 条不命中。
		newNode(acc1, "docs/report-2024.pdf", "report-2024.pdf", false),
		newNode(acc1, "docs/report-2025.pdf", "report-2025.pdf", false),
		newNode(acc1, "docs/other.txt", "other.txt", false),
		// docs 子树之外的同前缀命中（验证子树边界）。
		newNode(acc1, "photos/report.png", "report.png", false),
		// 另一个账号的同前缀命中（验证跨账号 scope）。
		newNode(acc2, "bak/report-old.pdf", "report-old.pdf", false),
		newNode(acc2, "bak/unrelated.md", "unrelated.md", false),
		// 中文名（验证 BINARY 排序下的多字节前缀上界）。
		newNode(acc1, "docs/报告.txt", "报告.txt", false),
	}
	// 一条已软删的同前缀行：任何 scope 都不得返回。
	trashed := newNode(acc1, "docs/report-trashed.pdf", "report-trashed.pdf", false)
	trashed.IsTrashed = true
	nodes = append(nodes, trashed)
	// 目录自身（scope=dir 时不得出现在结果里）。
	nodes = append(nodes, newNode(acc1, "docs", "docs", true))
	mustSeedNodes(t, db, nodes)

	// 关键词统一折叠为 name_lower 形态（调用方责任，见 NodeSearchQuery.Keyword）。
	kw := model.LowerASCII("report")

	// ① scope=account：只命中 acc1 的 3 条（trashed 那条被排除）。
	res, err := db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeAccount, AccountID: acc1, Keyword: kw, Limit: searchMaxResults,
	})
	if err != nil {
		t.Fatalf("账号内搜索失败: %v", err)
	}
	if len(res.Items) != 3 || res.Truncated {
		t.Fatalf("账号内搜索 = %d 条 (truncated=%v)，期望 3 条", len(res.Items), res.Truncated)
	}
	for _, it := range res.Items {
		if it.AccountID != acc1 {
			t.Fatalf("账号内搜索混入了别的账号: %s", it.AccountID)
		}
		if it.IsTrashed {
			t.Fatalf("搜索结果包含已软删条目: %s", it.RelPath)
		}
	}

	// ② scope=all：跨两个账号共 4 条。
	res, err = db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeAll, Keyword: kw, Limit: searchMaxResults,
	})
	if err != nil {
		t.Fatalf("跨账号搜索失败: %v", err)
	}
	if len(res.Items) != 4 {
		t.Fatalf("跨账号搜索 = %d 条，期望 4 条：%+v", len(res.Items), res.Items)
	}
	seen := map[string]bool{}
	for _, it := range res.Items {
		seen[it.AccountID] = true
	}
	if !seen[acc1] || !seen[acc2] {
		t.Fatalf("跨账号搜索未覆盖两个账号: %v", seen)
	}

	// ③ scope=dir：只返回 docs 子树内的 2 条，且不含目录自身（rel_path == "docs"）。
	res, err = db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeDir, AccountID: acc1, ParentRelPath: "docs",
		Keyword: kw, Limit: searchMaxResults,
	})
	if err != nil {
		t.Fatalf("子树搜索失败: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("子树搜索 = %d 条，期望 2 条：%+v", len(res.Items), res.Items)
	}
	for _, it := range res.Items {
		if !strings.HasPrefix(it.RelPath, "docs/") {
			t.Fatalf("子树搜索返回了子树外的条目: %s", it.RelPath)
		}
	}

	// ④ 大小写折叠：关键词全大写也应命中（name_lower 是索引键）。
	res, err = db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeAccount, AccountID: acc1,
		Keyword: model.LowerASCII("REPORT"), Limit: searchMaxResults,
	})
	if err != nil {
		t.Fatalf("大小写搜索失败: %v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("大写关键词命中 = %d 条，期望 3 条：%+v", len(res.Items), res.Items)
	}

	// ⑤ 中文前缀：LowerASCII 不动多字节字符，上界按 rune 进位（"报" → "拝"）。
	res, err = db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeAccount, AccountID: acc1, Keyword: "报", Limit: searchMaxResults,
	})
	if err != nil {
		t.Fatalf("中文前缀搜索失败: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].Name != "报告.txt" {
		t.Fatalf("中文前缀命中异常: %+v", res.Items)
	}

	// ⑥ 空关键词 → 参数错误（不允许"返回全部"这种隐式全表扫描）。
	if _, err := db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeAll, Keyword: "", Limit: 10,
	}); err == nil {
		t.Fatal("空关键词应当报错")
	}
}

// TestSearchTruncation 覆盖 T01 验收点②：造 searchMaxResults+5 条同前缀数据，
// 必须返回 5000 条且 Truncated=true（LIMIT+1 探测，不发第二次 COUNT）。
func TestSearchTruncation(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	acc := seedAccount(t, db, "acc-bulk", "批量盘")

	total := searchMaxResults + 5
	nodes := make([]model.Node, 0, total)
	for i := 0; i < total; i++ {
		rel := fmt.Sprintf("bulk/f%05d.txt", i)
		nodes = append(nodes, newNode(acc, rel, fmt.Sprintf("bulkfile%05d.txt", i), false))
	}
	mustSeedNodes(t, db, nodes)

	res, err := db.Nodes().Search(ctx, store.NodeSearchQuery{
		Scope: store.SearchScopeAccount, AccountID: acc,
		Keyword: "bulkfile", Limit: searchMaxResults,
	})
	if err != nil {
		t.Fatalf("搜索失败: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("命中 %d 条应判为截断", total)
	}
	if len(res.Items) != searchMaxResults {
		t.Fatalf("截断后应返回 %d 条，实际 %d 条", searchMaxResults, len(res.Items))
	}
}

// TestSearchUsesIndex 覆盖 T01 验收点③：EXPLAIN QUERY PLAN 必须出现
// `USING INDEX idx_nodes_search`。
//
// 断言对象是 **scope=all**（不带 account_id）：这正是新旧索引的分水岭——
// `idx_nodes_name` 的最左列是 parent_id、`idx_nodes_path`/`idx_nodes_list` 的最左列
// 是 account_id，只有 `idx_nodes_search(name_lower)` 能服务"跨账号按名检索"。
// account/dir 两档由 SQLite 按代价自行选择（往往是账号前缀索引 + 残差过滤），
// 强行规定用哪条索引会把测试变成对优化器版本的断言。
//
// 这条断言的价值在于防回归：若有人把范围比较改回 `LIKE 'kw%'`，语义仍然正确
// （结果集一样），但 200 万行的库上会从毫秒级退化为秒级——没有这条断言，
// 性能劣化会静默上线。
func TestSearchUsesIndex(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	acc := seedAccount(t, db, "acc-plan", "计划盘")
	mustSeedNodes(t, db, []model.Node{
		newNode(acc, "a/target.txt", "target.txt", false),
	})

	sqlText, args := searchPlanSQL(store.NodeSearchQuery{
		Scope: store.SearchScopeAll, Keyword: "target", Limit: searchMaxResults,
	})
	rows, err := db.read.QueryContext(ctx, "EXPLAIN QUERY PLAN "+sqlText, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var details []string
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
	plan := strings.Join(details, " | ")
	if !strings.Contains(plan, "idx_nodes_search") {
		t.Fatalf("跨账号搜索未使用 idx_nodes_search，执行计划为: %s", plan)
	}
	// 全表扫描意味着范围比较失效（例如被改回 LIKE）。
	if strings.Contains(plan, "SCAN nodes") && !strings.Contains(plan, "USING INDEX") {
		t.Fatalf("搜索退化为全表扫描: %s", plan)
	}
}

// TestPrefixUpperBound 锁住前缀上界算法（含末位进位与不可进位退化）。
func TestPrefixUpperBound(t *testing.T) {
	cases := []struct{ in, want string }{
		{"a", "b"},
		{"ab", "ac"},
		{"az", "a{"},
		{"1", "2"},
		{"报", "抦"},   // U+62A5 → U+62A6
		{"报告", "报呋"}, // 只看末位 rune：U+544A（告）→ U+544B（呋）
		{"a/", "a0"},
	}
	for _, c := range cases {
		if got := prefixUpperBound(c.in); got != c.want {
			t.Fatalf("prefixUpperBound(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
	// 末位已是最大 rune：退化为"前缀 + MaxRune"，仍严格大于全部前缀串。
	lo := "a" + string(rune(0x10FFFF))
	hi := prefixUpperBound(lo)
	if hi <= lo {
		t.Fatalf("退化上界 %q 不大于下界 %q", hi, lo)
	}
	// 上界必须严格大于下界，且所有以 lo 为前缀的串都落在 [lo, hi) 内。
	for _, c := range cases {
		hi := prefixUpperBound(c.in)
		if hi <= c.in {
			t.Fatalf("上界 %q 不大于下界 %q", hi, c.in)
		}
		if probe := c.in + "zzz"; !(probe >= c.in && probe < hi) {
			t.Fatalf("%q 不在 [%q, %q) 内", probe, c.in, hi)
		}
	}
}
