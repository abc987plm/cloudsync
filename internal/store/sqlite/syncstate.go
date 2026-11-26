package sqlite

// syncstate.go 实现 sync_state 表的读写（T-13，条目级同步状态持久化）。
//
// 写走唯一写者（db.wr），读走独立连接池。业务键 (sync_root_id, rel_path)
// 由迁移 0002 的 UNIQUE 约束保证；写入仍用"先 UPDATE 后 INSERT（受影响
// 0 行时）"的幂等模式（覆盖 0002 之前创建的旧库形态，行为一致）。

import (
	"context"
	"database/sql"
	"errors"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// syncStateColumns 是 sync_state 的列顺序（scanSyncState 与 Upsert 共用）。
//
// 末尾四列（next_retry_at / excluded_by / pin_expire_at）是**只读投影**：
// 由状态机与缓存子系统写入，Upsert/UpdateState 刻意不覆盖它们
// （否则一次状态刷新就会把重试排期和钉住信息抹掉）。
const syncStateColumns = `id, sync_root_id, node_id, rel_path, is_dir, sync_state,
	transfer_state, progress, cache_state, cached_bytes, mtime_local, hash_local,
	base_mtime_local, base_mtime_cloud, base_hash, base_cloud_version,
	version_seq, conflict_group, conflict_count_24h, error_code, error_detail,
	retry_count, updated_at, next_retry_at, excluded_by, pin_expire_at`

// syncStateStore 实现 store.SyncStateStore。
type syncStateStore struct{ db *DB }

// Upsert 实现 store.SyncStateStore。
func (s *syncStateStore) Upsert(ctx context.Context, row *model.SyncStateRow) error {
	if row == nil || row.SyncRootID == "" || row.RelPath == "" {
		return model.E(model.CodeParamInvalid, "syncstate: Upsert 需要 syncRootID 与 relPath")
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// 先尝试 UPDATE（绝大多数调用是状态刷新）。
		res, err := tx.ExecContext(ctx, `UPDATE sync_state SET
			node_id = ?, is_dir = ?, sync_state = ?, transfer_state = ?, progress = ?,
			cache_state = ?, cached_bytes = ?, mtime_local = ?, hash_local = ?,
			base_mtime_local = ?, base_mtime_cloud = ?, base_hash = ?, base_cloud_version = ?,
			version_seq = ?, conflict_group = ?, conflict_count_24h = ?,
			error_code = ?, error_detail = ?, retry_count = ?, updated_at = ?
			WHERE sync_root_id = ? AND rel_path = ?`,
			row.NodeID, boolToInt(row.IsDir), string(row.SyncState), string(row.TransferState),
			row.Progress, string(row.CacheState), row.CachedBytes, row.MtimeLocal, row.HashLocal,
			row.Base.MtimeLocal, row.Base.MtimeCloud, row.Base.Hash, row.Base.CloudVersion,
			row.VersionSeq, row.ConflictGroup, row.ConflictCount24h,
			row.ErrorCode, row.ErrorDetail, row.RetryCount, row.UpdatedAt,
			row.SyncRootID, row.RelPath)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新同步状态失败 (path=%s)", row.RelPath)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			return nil
		}
		// 不存在 → INSERT。
		res, err = tx.ExecContext(ctx, `INSERT INTO sync_state
			(sync_root_id, node_id, rel_path, is_dir, sync_state, transfer_state, progress,
			 cache_state, cached_bytes, mtime_local, hash_local,
			 base_mtime_local, base_mtime_cloud, base_hash, base_cloud_version,
			 version_seq, conflict_group, conflict_count_24h, error_code, error_detail,
			 retry_count, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			row.SyncRootID, row.NodeID, row.RelPath, boolToInt(row.IsDir),
			string(row.SyncState), string(row.TransferState), row.Progress,
			string(row.CacheState), row.CachedBytes, row.MtimeLocal, row.HashLocal,
			row.Base.MtimeLocal, row.Base.MtimeCloud, row.Base.Hash, row.Base.CloudVersion,
			row.VersionSeq, row.ConflictGroup, row.ConflictCount24h,
			row.ErrorCode, row.ErrorDetail, row.RetryCount, row.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入同步状态失败 (path=%s)", row.RelPath)
		}
		if id, err := res.LastInsertId(); err == nil {
			row.ID = id
		}
		return nil
	})
}

// UpsertBatch 实现 store.SyncStateStore：按 500 行一切片，每切片独立事务
// （SDD 长事务禁令：对账批量写必须拆小事务提交）。行为与逐行 Upsert 一致。
func (s *syncStateStore) UpsertBatch(ctx context.Context, rows []model.SyncStateRow) error {
	const batch = 500
	for start := 0; start < len(rows); start += batch {
		end := start + batch
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		if err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
			for i := range chunk {
				r := &chunk[i]
				if r.SyncRootID == "" || r.RelPath == "" {
					return model.E(model.CodeParamInvalid, "syncstate: UpsertBatch 需要 syncRootID 与 relPath")
				}
				res, err := tx.ExecContext(ctx, `UPDATE sync_state SET
					node_id = ?, is_dir = ?, sync_state = ?, transfer_state = ?, progress = ?,
					cache_state = ?, cached_bytes = ?, mtime_local = ?, hash_local = ?,
					base_mtime_local = ?, base_mtime_cloud = ?, base_hash = ?, base_cloud_version = ?,
					version_seq = ?, conflict_group = ?, conflict_count_24h = ?,
					error_code = ?, error_detail = ?, retry_count = ?, updated_at = ?
					WHERE sync_root_id = ? AND rel_path = ?`,
					r.NodeID, boolToInt(r.IsDir), string(r.SyncState), string(r.TransferState),
					r.Progress, string(r.CacheState), r.CachedBytes, r.MtimeLocal, r.HashLocal,
					r.Base.MtimeLocal, r.Base.MtimeCloud, r.Base.Hash, r.Base.CloudVersion,
					r.VersionSeq, r.ConflictGroup, r.ConflictCount24h,
					r.ErrorCode, r.ErrorDetail, r.RetryCount, r.UpdatedAt,
					r.SyncRootID, r.RelPath)
				if err != nil {
					return model.Wrap(model.CodeStoreIO, err, "更新同步状态失败 (path=%s)", r.RelPath)
				}
				if n, e2 := res.RowsAffected(); e2 == nil && n > 0 {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO sync_state
					(sync_root_id, node_id, rel_path, is_dir, sync_state, transfer_state, progress,
					 cache_state, cached_bytes, mtime_local, hash_local,
					 base_mtime_local, base_mtime_cloud, base_hash, base_cloud_version,
					 version_seq, conflict_group, conflict_count_24h, error_code, error_detail,
					 retry_count, updated_at)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
					r.SyncRootID, r.NodeID, r.RelPath, boolToInt(r.IsDir),
					string(r.SyncState), string(r.TransferState), r.Progress,
					string(r.CacheState), r.CachedBytes, r.MtimeLocal, r.HashLocal,
					r.Base.MtimeLocal, r.Base.MtimeCloud, r.Base.Hash, r.Base.CloudVersion,
					r.VersionSeq, r.ConflictGroup, r.ConflictCount24h,
					r.ErrorCode, r.ErrorDetail, r.RetryCount, r.UpdatedAt); err != nil {
					return model.Wrap(model.CodeStoreIO, err, "写入同步状态失败 (path=%s)", r.RelPath)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// ListByState 实现 store.SyncStateStore（T-15 删除传播消费 pending_delete 用）。
func (s *syncStateStore) ListByState(ctx context.Context, syncRootID string,
	st model.SyncState, limit int) ([]model.SyncStateRow, error) {

	if syncRootID == "" {
		return nil, model.E(model.CodeParamInvalid, "syncstate: ListByState 缺少 syncRootID")
	}
	if limit <= 0 {
		limit = 500
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.read.QueryContext(ctx,
		"SELECT "+syncStateColumns+" FROM sync_state WHERE sync_root_id = ? AND sync_state = ? "+
			"ORDER BY updated_at ASC LIMIT ?",
		syncRootID, string(st), limit)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "按状态列举同步状态失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.SyncStateRow, 0, limit)
	for rows.Next() {
		r, scanErr := scanSyncState(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历同步状态失败")
	}
	return out, nil
}

// ListPage 实现 store.SyncStateStore：游标分页 + 状态筛选（T-16 验收⑤）。
//
// 查询形态与索引对应关系（0001/0004 迁移）：
//   - status 非空：WHERE (sync_root_id, sync_state) 前缀 + rel_path 有序 →
//     idx_ss_root_state (sync_root_id, sync_state, rel_path) 区间扫描；
//   - status 为空：idx_ss_root_path (sync_root_id, rel_path) 区间扫描。
//
// 多取 1 行判定 hasMore，避免 COUNT(*) 全表扫。
func (s *syncStateStore) ListPage(ctx context.Context, syncRootID, status, cursor string,
	limit int) ([]model.SyncStateRow, string, error) {

	if syncRootID == "" {
		return nil, "", model.E(model.CodeParamInvalid, "syncstate: ListPage 缺少 syncRootID")
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	q := "SELECT " + syncStateColumns + " FROM sync_state WHERE sync_root_id = ?"
	args := []any{syncRootID}
	if status != "" {
		q += " AND sync_state = ?"
		args = append(args, status)
	}
	if cursor != "" {
		q += " AND rel_path > ?"
		args = append(args, cursor)
	}
	q += " ORDER BY rel_path LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.db.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", model.Wrap(model.CodeStoreIO, err, "分页查询同步状态失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.SyncStateRow, 0, limit+1)
	for rows.Next() {
		r, scanErr := scanSyncState(rows)
		if scanErr != nil {
			return nil, "", scanErr
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", model.Wrap(model.CodeStoreIO, err, "遍历同步状态失败")
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	next := ""
	if hasMore && len(out) > 0 {
		next = out[len(out)-1].RelPath
	}
	return out, next, nil
}

// Get 实现 store.SyncStateStore。
func (s *syncStateStore) Get(ctx context.Context, syncRootID, relPath string) (*model.SyncStateRow, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+syncStateColumns+" FROM sync_state WHERE sync_root_id = ? AND rel_path = ? LIMIT 1",
		syncRootID, relPath)
	out, err := scanSyncState(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
				"同步状态不存在 (root=%s path=%s)", syncRootID, relPath)
		}
		return nil, err
	}
	return out, nil
}

// GetByNodeID 实现 store.SyncStateStore（`/sync-entries/{nodeId}/retry|ignore|
// unignore` 的取行入口）。
//
// node_id 在库内不唯一（对账建立关联前允许 0），故 ORDER BY id 取最早那一行，
// 保证同一 nodeID 反复请求落到同一条状态行（幂等重放安全）。
func (s *syncStateStore) GetByNodeID(ctx context.Context, nodeID int64) (*model.SyncStateRow, error) {
	if nodeID <= 0 {
		// node_id=0 表示"对账尚未建立关联"，不是可定位的条目。
		return nil, model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
			"同步状态不存在 (node_id=%d)", nodeID)
	}
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+syncStateColumns+" FROM sync_state WHERE node_id = ? ORDER BY id LIMIT 1", nodeID)
	out, err := scanSyncState(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
				"同步状态不存在 (node_id=%d)", nodeID)
		}
		return nil, err
	}
	return out, nil
}

// CountByState 实现 store.SyncStateStore（状态徽标 data.counts 的数据源）。
//
// 一条 GROUP BY 出全部非零计数；空盘返回空 map（调用方按 11 态补 0 或不补，
// 契约 additionalProperties: integer，缺键即 0，无需铺满）。
func (s *syncStateStore) CountByState(ctx context.Context, syncRootID string) (map[model.SyncState]int64, error) {
	q := "SELECT sync_state, COUNT(*) FROM sync_state"
	args := make([]any, 0, 1)
	if syncRootID != "" {
		q += " WHERE sync_root_id = ?"
		args = append(args, syncRootID)
	}
	q += " GROUP BY sync_state"

	rows, err := s.db.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "统计同步状态计数失败")
	}
	defer func() { _ = rows.Close() }()

	out := make(map[model.SyncState]int64, 12)
	for rows.Next() {
		var (
			state string
			n     int64
		)
		if err := rows.Scan(&state, &n); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "读取同步状态计数失败")
		}
		out[model.SyncState(state)] += n // 理论上不需累加，保留以容忍未来分表形态
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历同步状态计数失败")
	}
	return out, nil
}

// UpdateState 实现 store.SyncStateStore（状态面的唯一落库入口）。
func (s *syncStateStore) UpdateState(ctx context.Context, syncRootID, relPath string,
	st model.SyncState, transfer model.TransferSubState,
	errorCode, errorDetail string, at int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// UPDATE 命中 0 行时插入一条仅含状态面的行（Get 前不存在的新文件场景）。
		res, err := tx.ExecContext(ctx, `UPDATE sync_state SET
			sync_state = ?, transfer_state = ?, error_code = ?, error_detail = ?, updated_at = ?
			WHERE sync_root_id = ? AND rel_path = ?`,
			string(st), string(transfer), errorCode, errorDetail, at, syncRootID, relPath)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "落库同步状态失败 (path=%s)", relPath)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sync_state
			(sync_root_id, rel_path, is_dir, sync_state, transfer_state, cache_state,
			 error_code, error_detail, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?)`,
			syncRootID, relPath, 0, string(st), string(transfer),
			string(model.CacheUncached), errorCode, errorDetail, at)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "插入同步状态失败 (path=%s)", relPath)
		}
		return nil
	})
}

// DeleteByRoot 实现 store.SyncStateStore。
// Delete 删除单行（内置临时项的陈旧行清理，P0 十四轮）。
func (s *syncStateStore) Delete(ctx context.Context, syncRootID, relPath string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM sync_state WHERE sync_root_id = ? AND rel_path = ?",
			syncRootID, relPath); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除状态行失败: %s", relPath)
		}
		return nil
	})
}

func (s *syncStateStore) DeleteByRoot(ctx context.Context, syncRootID string) (int64, error) {
	var affected int64
	err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM sync_state WHERE sync_root_id = ?", syncRootID)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "清理同步盘状态失败")
		}
		if n, raErr := res.RowsAffected(); raErr == nil {
			affected = n
		}
		return nil
	})
	return affected, err
}

// Count 实现 store.SyncStateStore。
func (s *syncStateStore) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM sync_state").Scan(&n); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计同步状态失败")
	}
	return n, nil
}

// scanSyncState 读一行（base_* 四列组装成 BaseVersion）。
func scanSyncState(sc rowScanner) (*model.SyncStateRow, error) {
	var (
		r                                     model.SyncStateRow
		id, nodeID                            int64
		isDir                                 int
		st, transfer, cache                   string
		baseMtimeLocal, baseMtimeCloud        sql.NullInt64 // base_* 可空（仅状态面行）
		versionSeq, conflictCount             int64
		retryCount                            int
		hashLocal, baseHash, baseVer          sql.NullString
		conflictGroup, errorCode, errorDetail sql.NullString
		nextRetryAt, pinExpireAt              sql.NullInt64 // 只读列，可空
		excludedBy                            sql.NullString
	)
	if err := sc.Scan(&id, &r.SyncRootID, &nodeID, &r.RelPath, &isDir, &st,
		&transfer, &r.Progress, &cache, &r.CachedBytes, &r.MtimeLocal, &hashLocal,
		&baseMtimeLocal, &baseMtimeCloud, &baseHash, &baseVer,
		&versionSeq, &conflictGroup, &conflictCount, &errorCode, &errorDetail,
		&retryCount, &r.UpdatedAt, &nextRetryAt, &excludedBy, &pinExpireAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err // 由调用方包装
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取同步状态失败")
	}
	r.ID = id
	r.NodeID = nodeID
	r.IsDir = isDir != 0
	r.SyncState = model.SyncState(st)
	r.TransferState = model.TransferSubState(transfer)
	r.CacheState = model.CacheState(cache)
	r.HashLocal = hashLocal.String
	r.Base = model.BaseVersion{
		MtimeLocal: baseMtimeLocal.Int64, MtimeCloud: baseMtimeCloud.Int64,
		Hash: baseHash.String, CloudVersion: baseVer.String,
	}
	r.VersionSeq = versionSeq
	r.ConflictGroup = conflictGroup.String
	r.ConflictCount24h = conflictCount
	r.ErrorCode = errorCode.String
	r.ErrorDetail = errorDetail.String
	r.RetryCount = retryCount
	r.NextRetryAt = nextRetryAt.Int64
	r.PinExpireAt = pinExpireAt.Int64
	r.ExcludedBy = excludedBy.String
	return &r, nil
}

// 编译期接口断言。
var _ store.SyncStateStore = (*syncStateStore)(nil)
