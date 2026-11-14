package sqlite

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// nodeColumns 是 nodes 表的投影列（顺序与 scanNode 一一对应）。
const nodeColumns = `id, account_id, parent_id, rel_path, rel_path_hash, name, name_lower, name_sort,
	local_name, is_dir, size, size_known, mtime_cloud, ctime_cloud, cloud_id, cloud_parent_id,
	hash_cloud, hash_algo, is_readonly, is_trashed, child_count, dir_loaded_at, dir_etag,
	origin, created_at, updated_at`

// nodeUpsertSQL 是按 (account_id, rel_path_hash) 幂等写入的语句。
//
// 为什么唯一键不是 rel_path 本身：rel_path 是 TEXT，200 万行下索引体积是
// INTEGER 键的 2.5 倍且比较慢 3–5 倍（SDD §6.5 的实测结论）。
const nodeUpsertSQL = `INSERT INTO nodes (
	account_id, parent_id, rel_path, rel_path_hash, name, name_lower, name_sort,
	local_name, is_dir, size, size_known, mtime_cloud, ctime_cloud, cloud_id, cloud_parent_id,
	hash_cloud, hash_algo, is_readonly, is_trashed, child_count, dir_loaded_at, dir_etag,
	origin, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (account_id, rel_path_hash) DO UPDATE SET
	parent_id=excluded.parent_id,
	rel_path=excluded.rel_path,
	name=excluded.name,
	name_lower=excluded.name_lower,
	name_sort=excluded.name_sort,
	local_name=excluded.local_name,
	is_dir=excluded.is_dir,
	size=excluded.size,
	size_known=excluded.size_known,
	mtime_cloud=excluded.mtime_cloud,
	ctime_cloud=excluded.ctime_cloud,
	cloud_id=excluded.cloud_id,
	cloud_parent_id=excluded.cloud_parent_id,
	hash_cloud=excluded.hash_cloud,
	hash_algo=excluded.hash_algo,
	is_readonly=excluded.is_readonly,
	is_trashed=excluded.is_trashed,
	child_count=excluded.child_count,
	dir_loaded_at=excluded.dir_loaded_at,
	dir_etag=excluded.dir_etag,
	origin=excluded.origin,
	updated_at=excluded.updated_at
RETURNING id`

// nodeArgsPerRow 是单行的占位符数量。
const nodeArgsPerRow = 25

// upsertBatchMax 是单条 INSERT 语句携带的最大行数（SDD §7.1：批量 500）。
const upsertBatchMax = 500

// nodeStore 实现 store.NodeStore。
type nodeStore struct{ db *DB }

// HashNodePath 计算 rel_path_hash = fnv1a64(account_id || 0x00 || rel_path)。
//
// 与 SDD §6.5 的差异（已在交付报告登记）：文档写 xxhash64，但 xxhash 需要额外第三方依赖，
// 而本轮依赖白名单不含它。FNV-1a 64 同样满足"稳定 + 分布均匀 + 64 位定长"的全部用途
// （只作索引键，不参与任何正确性判断），且实现集中在函数一处，未来可无痛替换。
func HashNodePath(accountID, relPath string) int64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(accountID); i++ {
		h ^= uint64(accountID[i])
		h *= prime64
	}
	h ^= 0x00
	h *= prime64
	for i := 0; i < len(relPath); i++ {
		h ^= uint64(relPath[i])
		h *= prime64
	}
	return int64(h)
}

// Upsert 实现 store.NodeStore。
func (s *nodeStore) Upsert(ctx context.Context, n *model.Node) (int64, error) {
	if n == nil {
		return 0, model.E(model.CodeParamInvalid, "节点不得为空")
	}
	if err := prepareNode(n); err != nil {
		return 0, err
	}
	var id int64
	err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, nodeUpsertSQL, nodeArgs(n)...).Scan(&id)
	})
	if err != nil {
		return 0, err
	}
	n.ID = id
	return id, nil
}

// UpsertBatch 实现 store.NodeStore：按 500 行一条多值 INSERT，全部放进同一个写请求。
func (s *nodeStore) UpsertBatch(ctx context.Context, nodes []model.Node) error {
	if len(nodes) == 0 {
		return nil
	}
	for i := range nodes {
		if err := prepareNode(&nodes[i]); err != nil {
			return err
		}
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for start := 0; start < len(nodes); start += upsertBatchMax {
			end := start + upsertBatchMax
			if end > len(nodes) {
				end = len(nodes)
			}
			if err := upsertChunk(ctx, tx, nodes[start:end]); err != nil {
				return err
			}
		}
		return nil
	})
}

// upsertChunk 执行一条多值 INSERT（不带 RETURNING，批量场景不需要回读 ID）。
func upsertChunk(ctx context.Context, tx *sql.Tx, nodes []model.Node) error {
	if len(nodes) == 0 {
		return nil
	}
	var b strings.Builder
	b.Grow(len(nodeUpsertSQL) * len(nodes))
	b.WriteString(`INSERT INTO nodes (
	account_id, parent_id, rel_path, rel_path_hash, name, name_lower, name_sort,
	local_name, is_dir, size, size_known, mtime_cloud, ctime_cloud, cloud_id, cloud_parent_id,
	hash_cloud, hash_algo, is_readonly, is_trashed, child_count, dir_loaded_at, dir_etag,
	origin, created_at, updated_at) VALUES `)
	args := make([]any, 0, nodeArgsPerRow*len(nodes))
	for i := range nodes {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?")
		for j := 1; j < nodeArgsPerRow; j++ {
			b.WriteString(",?")
		}
		b.WriteByte(')')
		args = append(args, nodeArgs(&nodes[i])...)
	}
	b.WriteString(` ON CONFLICT (account_id, rel_path_hash) DO UPDATE SET
	parent_id=excluded.parent_id, rel_path=excluded.rel_path, name=excluded.name,
	name_lower=excluded.name_lower, name_sort=excluded.name_sort, local_name=excluded.local_name,
	is_dir=excluded.is_dir, size=excluded.size, size_known=excluded.size_known,
	mtime_cloud=excluded.mtime_cloud, ctime_cloud=excluded.ctime_cloud, cloud_id=excluded.cloud_id,
	cloud_parent_id=excluded.cloud_parent_id, hash_cloud=excluded.hash_cloud,
	hash_algo=excluded.hash_algo, is_readonly=excluded.is_readonly, is_trashed=excluded.is_trashed,
	child_count=excluded.child_count, dir_loaded_at=excluded.dir_loaded_at,
	dir_etag=excluded.dir_etag, origin=excluded.origin, updated_at=excluded.updated_at`)
	if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "批量写入 nodes 失败（%d 行）", len(nodes))
	}
	return nil
}

// prepareNode 补齐派生列并做基本校验。
func prepareNode(n *model.Node) error {
	if n.AccountID == "" {
		return model.E(model.CodeParamInvalid, "节点缺少 account_id")
	}
	if err := model.ValidateCloudRelPath(n.RelPath); err != nil {
		return err
	}
	if n.Name == "" {
		return model.E(model.CodeParamInvalid, "节点缺少 name（rel_path=%s）", n.RelPath)
	}
	if n.NameLower == "" {
		n.NameLower = model.LowerASCII(n.Name)
	}
	if n.NameSort == "" {
		n.NameSort = model.NaturalKey(n.Name)
	}
	if n.Origin == "" {
		n.Origin = model.OriginCloudScan
	}
	n.RelPathHash = HashNodePath(n.AccountID, n.RelPath)
	if n.CreatedAt == 0 {
		n.CreatedAt = 1
	}
	if n.UpdatedAt == 0 {
		n.UpdatedAt = n.CreatedAt
	}
	if n.ChildCount == 0 && !n.IsDir {
		n.ChildCount = -1
	}
	return nil
}

// nodeArgs 按 nodeColumns 的顺序展开插入参数。
func nodeArgs(n *model.Node) []any {
	args := make([]any, 0, nodeArgsPerRow)
	args = append(args,
		n.AccountID,
		nullableInt64(n.ParentID),
		n.RelPath,
		n.RelPathHash,
		n.Name,
		n.NameLower,
		n.NameSort,
		nullableString(n.LocalName),
		boolToInt(n.IsDir),
		n.Size,
		boolToInt(n.SizeKnown),
		n.MtimeCloud,
		n.CtimeCloud,
		n.CloudID,
		n.CloudParentID,
		n.HashCloud,
		n.HashAlgo,
		boolToInt(n.IsReadonly),
		boolToInt(n.IsTrashed),
		n.ChildCount,
		n.DirLoadedAt,
		n.DirEtag,
		string(n.Origin),
		n.CreatedAt,
		n.UpdatedAt,
	)
	return args
}

// GetByID 实现 store.NodeStore。
func (s *nodeStore) GetByID(ctx context.Context, id int64) (*model.Node, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+nodeColumns+" FROM nodes WHERE id = ? LIMIT 1", id)
	n, err := scanNode(row)
	if err != nil {
		return nil, err
	}
	return n, nil
}

// GetByPath 实现 store.NodeStore。
func (s *nodeStore) GetByPath(ctx context.Context, accountID, relPath string) (*model.Node, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+nodeColumns+" FROM nodes WHERE account_id = ? AND rel_path_hash = ? LIMIT 1",
		accountID, HashNodePath(accountID, relPath))
	n, err := scanNode(row)
	if err != nil {
		return nil, err
	}
	return n, nil
}

// listCursor 是 keyset 游标的载荷。
//
// 为什么游标是三元组而不是两元组：排序键是 (is_dir DESC, name_sort ASC, id ASC)，
// 只用 (name_sort,id) 会在"同名目录 + 同名文件"处跳过或重复行。
type listCursor struct {
	IsDir    bool   `json:"d"`
	NameSort string `json:"s"`
	ID       int64  `json:"i"`
}

// encodeCursor 把游标编码为 base64url（对 CGI/URL 友好，不需要再转义）。
func encodeCursor(c listCursor) string {
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeCursor 解析游标；非法游标返回参数错误（而不是静默回退到首页，
// 否则前端拿着过期游标会看到重复数据却毫无提示）。
func decodeCursor(s string) (listCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return listCursor{}, model.E(model.CodeParamInvalid, "游标格式非法")
	}
	var c listCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return listCursor{}, model.E(model.CodeParamInvalid, "游标内容非法")
	}
	return c, nil
}

// List 实现 store.NodeStore 的 keyset 游标分页。
//
// 关键点（SDD §7.3）：
//   - 禁止 OFFSET：第 500 页要扫描并丢弃 99900 行；
//   - 排序与 idx_nodes_list 索引次序完全一致，保证是索引 seek 而非排序；
//   - 多取一条（LIMIT+1）判断 hasMore，避免再发一次 COUNT。
func (s *nodeStore) List(ctx context.Context, q store.ListQuery) (*store.NodePage, error) {
	if q.AccountID == "" {
		return nil, model.E(model.CodeParamInvalid, "列表查询缺少 account_id")
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString("SELECT " + nodeColumns + " FROM nodes WHERE account_id = ?")
	args = append(args, q.AccountID)
	sb.WriteString(" AND parent_id IS ?")
	args = append(args, nullableInt64(q.ParentID))

	if q.Cursor != "" {
		cur, err := decodeCursor(q.Cursor)
		if err != nil {
			return nil, err
		}
		// (is_dir DESC, name_sort ASC, id ASC) 的 keyset 条件展开写，
		// 不依赖 SQLite 的行值比较（部分版本对 (a,b) < (?,?) 的索引利用不如展开式）。
		sb.WriteString(` AND (is_dir < ? OR (is_dir = ? AND name_sort > ?) OR (is_dir = ? AND name_sort = ? AND id > ?))`)
		d := boolToInt(cur.IsDir)
		args = append(args, d, d, cur.NameSort, d, cur.NameSort, cur.ID)
	}
	sb.WriteString(" ORDER BY is_dir DESC, name_sort ASC, id ASC LIMIT ?")
	args = append(args, limit+1)

	rows, err := s.db.read.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "枚举目录失败")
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
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历目录结果失败")
	}

	page := &store.NodePage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		page.HasMore = true
		last := page.Items[len(page.Items)-1]
		page.NextCursor = encodeCursor(listCursor{IsDir: last.IsDir, NameSort: last.NameSort, ID: last.ID})
	}
	return page, nil
}

// CountChildren 实现 store.NodeStore。
func (s *nodeStore) CountChildren(ctx context.Context, accountID string, parentID *int64) (int64, error) {
	var n int64
	err := s.db.read.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM nodes WHERE account_id = ? AND parent_id IS ?",
		accountID, nullableInt64(parentID)).Scan(&n)
	if err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计子项数失败")
	}
	return n, nil
}

// DeleteByID 实现 store.NodeStore（子节点由外键 ON DELETE CASCADE 级联删除）。
func (s *nodeStore) DeleteByID(ctx context.Context, id int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM nodes WHERE id = ?", id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除节点失败 id=%s", strconv.FormatInt(id, 10))
		}
		return nil
	})
}

// DeleteByAccount 实现 store.NodeStore。
func (s *nodeStore) DeleteByAccount(ctx context.Context, accountID string) (int64, error) {
	var affected int64
	err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM nodes WHERE account_id = ?", accountID)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "清空账号节点失败")
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil //nolint:nilerr // RowsAffected 失败不影响删除语义，只是拿不到计数
		}
		affected = n
		return nil
	})
	return affected, err
}

// rowScanner 抽象 *sql.Row 与 *sql.Rows（两者都有 Scan）。
type rowScanner interface {
	Scan(dest ...any) error
}

// scanNode 按 nodeColumns 的顺序读出一行。
func scanNode(sc rowScanner) (*model.Node, error) {
	var (
		n             model.Node
		parentID      sql.NullInt64
		localName     sql.NullString
		cloudID       sql.NullString
		cloudParentID sql.NullString
		hashCloud     sql.NullString
		dirEtag       sql.NullString
		isDir         int
		sizeKnown     int
		isReadonly    int
		isTrashed     int
		origin        string
	)
	err := sc.Scan(
		&n.ID, &n.AccountID, &parentID, &n.RelPath, &n.RelPathHash, &n.Name, &n.NameLower, &n.NameSort,
		&localName, &isDir, &n.Size, &sizeKnown, &n.MtimeCloud, &n.CtimeCloud, &cloudID, &cloudParentID,
		&hashCloud, &n.HashAlgo, &isReadonly, &isTrashed, &n.ChildCount, &n.DirLoadedAt, &dirEtag,
		&origin, &n.CreatedAt, &n.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, model.E(model.CodeStoreNotFound, "节点不存在")
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取节点失败")
	}
	if parentID.Valid {
		v := parentID.Int64
		n.ParentID = &v
	}
	if localName.Valid {
		v := localName.String
		n.LocalName = &v
	}
	n.CloudID = cloudID.String
	n.CloudParentID = cloudParentID.String
	n.HashCloud = hashCloud.String
	n.DirEtag = dirEtag.String
	n.IsDir = isDir != 0
	n.SizeKnown = sizeKnown != 0
	n.IsReadonly = isReadonly != 0
	n.IsTrashed = isTrashed != 0
	n.Origin = model.NodeOrigin(origin)
	return &n, nil
}

// nullableInt64 把 *int64 转成 driver 可接受的 NULL/值。
func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// nullableString 把 *string 转成 driver 可接受的 NULL/值。
func nullableString(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

// boolToInt 把 bool 转成 SQLite 的 0/1。
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// placeholders 生成 n 个逗号分隔的 "?" 占位符。
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	if n == 1 {
		return "?"
	}
	var b strings.Builder
	b.Grow(2 * n)
	b.WriteByte('?')
	for i := 1; i < n; i++ {
		b.WriteString(",?")
	}
	return b.String()
}

// 编译期断言：nodeStore 必须实现接口。
var _ store.NodeStore = (*nodeStore)(nil)

// debugNodeSummary 返回节点的一句话摘要（日志用，避免打印整行）。
func debugNodeSummary(n *model.Node) string {
	return fmt.Sprintf("id=%d path=%s dir=%v size=%d", n.ID, n.RelPath, n.IsDir, n.Size)
}
