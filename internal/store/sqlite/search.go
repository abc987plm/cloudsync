package sqlite

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// searchMaxResults 是搜索单次返回的上限（SRS FR-28 / UAT-34 / openapi `maxResults`）。
//
// 唯一定义点：`LIMIT`、`truncated` 探测、响应里的 `maxResults` 三者都读它，
// 保证"阈值变更时服务端回显随之变化"（UAT-34 要求接口可查阈值，前端禁止硬编码）。
const searchMaxResults = 5000

// SearchMaxResults 导出截断阈值（service / api 都从这里取，不复制数字）。
func SearchMaxResults() int { return searchMaxResults }

// prefixUpperBound 返回"以 lo 为前缀的全部字符串"在 BINARY 排序下的开区间上界。
//
// 为什么不用 `LIKE 'lo%'`：`name_lower` 是默认 BINARY 排序规则，
// SQLite 只在 `PRAGMA case_sensitive_like=ON` 或列声明 `COLLATE NOCASE` 时才为
// LIKE 使用索引——当前 schema 两者都不是，`LIKE` 会退化为全表扫描。
// 范围比较（`>= lo AND < hi`）不依赖任何 PRAGMA，且与 `idx_nodes_search` 完全同序。
//
// 上界取法：把最后一个 rune 加一（"ab" → "ac"，"报" → "胞"）。末位是
// utf8.MaxRune 时无法再进位，退化为 `lo + MaxRune`——它仍严格大于所有
// "以 lo 为前缀"的字符串（这是 SQLite/Go 都能接受的保守上界）。
func prefixUpperBound(lo string) string {
	if lo == "" {
		return ""
	}
	r, size := utf8.DecodeLastRuneInString(lo)
	if r == utf8.RuneError && size <= 1 {
		// 末字节不是合法 UTF-8 起始（文件名可能含非法编码）。无法按 rune 进位，
		// 退化为"前缀 + MaxRune"这一保守上界。
		return lo + string(utf8.MaxRune)
	}
	if r >= utf8.MaxRune {
		return lo + string(utf8.MaxRune)
	}
	return lo[:len(lo)-size] + string(r+1)
}

// Search 实现 store.NodeStore：按 name_lower 前缀检索索引。
//
// 三档 scope 的条件差异（全部 `is_trashed = 0`）：
//   - dir：`account_id` + `rel_path` 范围（**整棵子树**，不依赖 parent_id）——
//     对账 poll 路径建行时 parent_id 落 NULL（reconcile.go 传 parentID=0），
//     用 parent_id 会漏掉 poll 新建的行；
//   - account：`account_id` + name_lower 范围；
//   - all：只有 name_lower 范围（nodes 按 account_id 分区，不带账号即天然跨账号）。
//
// 排序与 List 一致（`is_dir DESC, name_sort ASC, id ASC`），前端拿到结果即可
// 直接续接目录视图的顺序；多取一条（`LIMIT n+1`）探测截断，不额外 COUNT。
func (s *nodeStore) Search(ctx context.Context, q store.NodeSearchQuery) (*store.NodeSearchResult, error) {
	lo := q.Keyword
	if lo == "" {
		return nil, model.E(model.CodeParamInvalid, "搜索缺少关键词")
	}
	limit := q.Limit
	if limit <= 0 || limit > searchMaxResults {
		limit = searchMaxResults
	}
	hi := prefixUpperBound(lo)

	var (
		sb   strings.Builder
		args = []any{lo, hi}
	)
	sb.WriteString("SELECT " + nodeColumns + " FROM nodes WHERE is_trashed = 0")
	sb.WriteString(" AND name_lower >= ? AND name_lower < ?")

	switch q.Scope {
	case store.SearchScopeDir:
		if q.AccountID == "" {
			return nil, model.E(model.CodeParamInvalid, "范围搜索缺少 account_id")
		}
		sb.WriteString(" AND account_id = ?")
		args = append(args, q.AccountID)
		// 子树下界 = 目录路径 + "/"，上界 = 该前缀的进位；账号根（""）不加上界，
		// 否则 `rel_path < ""` 会把整个账号的行都排除掉。
		if prefix := q.ParentRelPath; prefix != "" {
			prefix += "/"
			sb.WriteString(" AND rel_path >= ? AND rel_path < ?")
			args = append(args, prefix, prefixUpperBound(prefix))
		}
	case store.SearchScopeAccount:
		if q.AccountID == "" {
			return nil, model.E(model.CodeParamInvalid, "账号搜索缺少 account_id")
		}
		sb.WriteString(" AND account_id = ?")
		args = append(args, q.AccountID)
	case store.SearchScopeAll:
		// 不加账号条件即为跨账号检索。
	default:
		return nil, model.E(model.CodeParamInvalid, "非法搜索范围: %s", string(q.Scope))
	}

	sb.WriteString(" ORDER BY is_dir DESC, name_sort ASC, id ASC LIMIT ?")
	args = append(args, limit+1)

	rows, err := s.db.read.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "搜索节点失败")
	}
	defer func() { _ = rows.Close() }()

	items := make([]model.Node, 0, limit)
	for rows.Next() {
		n, scanErr := scanNode(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, *n)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历搜索结果失败")
	}

	res := &store.NodeSearchResult{}
	if len(items) > limit {
		res.Items = items[:limit]
		res.Truncated = true
	} else {
		res.Items = items
	}
	return res, nil
}

// searchPlanSQL 返回与 Search 完全同形的 SQL（`EXPLAIN QUERY PLAN` 断言用）。
//
// 单独抽出而不是在测试里手抄 SQL：手抄的副本会随着 Search 改动而失真，
// 那时"索引仍生效"的断言就变成了对一段死字符串的断言。
func searchPlanSQL(q store.NodeSearchQuery) (string, []any) {
	limit := q.Limit
	if limit <= 0 || limit > searchMaxResults {
		limit = searchMaxResults
	}
	var (
		sb   strings.Builder
		args = []any{q.Keyword, prefixUpperBound(q.Keyword)}
	)
	sb.WriteString("SELECT " + nodeColumns + " FROM nodes WHERE is_trashed = 0")
	sb.WriteString(" AND name_lower >= ? AND name_lower < ?")
	if q.AccountID != "" {
		sb.WriteString(" AND account_id = ?")
		args = append(args, q.AccountID)
	}
	if q.Scope == store.SearchScopeDir && q.ParentRelPath != "" {
		prefix := q.ParentRelPath + "/"
		sb.WriteString(" AND rel_path >= ? AND rel_path < ?")
		args = append(args, prefix, prefixUpperBound(prefix))
	}
	sb.WriteString(" ORDER BY is_dir DESC, name_sort ASC, id ASC LIMIT ?")
	args = append(args, limit+1)
	return sb.String(), args
}
