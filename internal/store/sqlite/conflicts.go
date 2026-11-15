package sqlite

// conflicts.go 实现 conflicts 表的读写（T-15，SDD DDL §9 / SRS FR-35）。
//
// 写入模式与全库一致：经唯一写者（db.wr）串行提交，读走独立连接池。
// 记录量级预期很小（open 态冲突个位数~百），不做攒批接口。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// conflictColumns 是 conflicts 表的投影列（顺序与 scanConflict 一一对应）。
const conflictColumns = `id, sync_root_id, node_id, rel_path, group_id,
	local_mtime, local_size, local_hash, cloud_mtime, cloud_size, cloud_hash,
	base_hash, keep_copy_path, strategy, state, resolution, resolved_at, created_at`

// conflictStore 实现 store.ConflictStore。
type conflictStore struct{ db *DB }

// newConflictID 生成冲突记录 ID：'cf-' + 时间戳 + 8 字节随机（同批多行不撞）。
func newConflictID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "cf-" + hex.EncodeToString(b[:])
}

// Create 实现 store.ConflictStore。
func (s *conflictStore) Create(ctx context.Context, rec *model.ConflictRecord) error {
	if rec == nil {
		return model.E(model.CodeParamInvalid, "conflict: 记录不得为空")
	}
	if rec.SyncRootID == "" || rec.RelPath == "" {
		return model.E(model.CodeParamInvalid, "conflict: 需要 syncRootID 与 relPath")
	}
	if rec.ID == "" {
		rec.ID = newConflictID()
	}
	if rec.State == "" {
		rec.State = model.ConflictOpen
	}
	if rec.Strategy == "" {
		rec.Strategy = model.ConflictKeepBoth
	}
	if rec.CreatedAt == 0 {
		rec.CreatedAt = nowMillis()
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO conflicts (
			id, sync_root_id, node_id, rel_path, group_id,
			local_mtime, local_size, local_hash, cloud_mtime, cloud_size, cloud_hash,
			base_hash, keep_copy_path, strategy, state, resolution, resolved_at, created_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			rec.ID, rec.SyncRootID, rec.NodeID, rec.RelPath, rec.GroupID,
			rec.LocalMtime, rec.LocalSize, rec.LocalHash,
			rec.CloudMtime, rec.CloudSize, rec.CloudHash,
			rec.BaseHash, rec.KeepCopyPath, string(rec.Strategy),
			string(rec.State), string(rec.Resolution), rec.ResolvedAt, rec.CreatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入冲突记录失败 path=%s", rec.RelPath)
		}
		return nil
	})
}

// Get 实现 store.ConflictStore。
func (s *conflictStore) Get(ctx context.Context, id string) (*model.ConflictRecord, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+conflictColumns+" FROM conflicts WHERE id = ? LIMIT 1", id)
	return scanConflict(row)
}

// GetOpenByPath 实现 store.ConflictStore（走迁移 0003 的路径索引）。
func (s *conflictStore) GetOpenByPath(ctx context.Context, syncRootID, relPath string) (*model.ConflictRecord, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+conflictColumns+" FROM conflicts WHERE sync_root_id = ? AND rel_path = ? AND state = 'open' LIMIT 1",
		syncRootID, relPath)
	return scanConflict(row)
}

// ListOpen 实现 store.ConflictStore。
func (s *conflictStore) ListOpen(ctx context.Context, syncRootID string) ([]model.ConflictRecord, error) {
	rows, err := s.db.read.QueryContext(ctx,
		"SELECT "+conflictColumns+" FROM conflicts WHERE sync_root_id = ? AND state = 'open' ORDER BY created_at ASC LIMIT 1000",
		syncRootID)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列举冲突失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.ConflictRecord, 0, 16)
	for rows.Next() {
		rec, scanErr := scanConflict(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历冲突失败")
	}
	return out, nil
}

// CountRecent 实现 store.ConflictStore（24h 冲突降级的计数口径）。
func (s *conflictStore) CountRecent(ctx context.Context, syncRootID, relPath string, sinceMs, nowMs int64) (int64, error) {
	var n int64
	err := s.db.read.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM conflicts
		 WHERE sync_root_id = ? AND rel_path = ? AND created_at >= ? AND created_at <= ?`,
		syncRootID, relPath, sinceMs, nowMs).Scan(&n)
	if err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计冲突频次失败")
	}
	return n, nil
}

// Resolve 实现 store.ConflictStore。
func (s *conflictStore) Resolve(ctx context.Context, id string, res model.ConflictResolution, at int64) error {
	if !res.IsValid() {
		return model.E(model.CodeParamInvalid, "非法裁决: %s", res)
	}
	newState := model.ConflictResolved
	if res == model.ResolveIgnore {
		newState = model.ConflictIgnored
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx,
			`UPDATE conflicts SET resolution = ?, resolved_at = ?, state = ?
			 WHERE id = ? AND state = 'open'`,
			string(res), at, string(newState), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "裁决冲突失败 id=%s", id)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "裁决冲突失败（影响行数未知）")
		}
		if n == 0 {
			// 不存在，或已裁决过（openapi：SYS_CONFLICT_GONE 409）。
			return model.E(model.CodeSysConflictGone, "冲突不存在或已裁决: %s", id)
		}
		return nil
	})
}

// DeleteByRoot 实现 store.ConflictStore。
func (s *conflictStore) DeleteByRoot(ctx context.Context, syncRootID string) (int64, error) {
	var affected int64
	err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, "DELETE FROM conflicts WHERE sync_root_id = ?", syncRootID)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "清空冲突记录失败")
		}
		n, err := r.RowsAffected()
		if err != nil {
			return nil //nolint:nilerr // RowsAffected 失败不影响删除语义
		}
		affected = n
		return nil
	})
	return affected, err
}

// scanConflict 按 conflictColumns 的顺序读出一行。
func scanConflict(sc rowScanner) (*model.ConflictRecord, error) {
	var (
		r          model.ConflictRecord
		nodeID     sql.NullInt64
		localHash  sql.NullString
		cloudHash  sql.NullString
		baseHash   sql.NullString
		keepCopy   sql.NullString
		resolution sql.NullString
		resolvedAt sql.NullInt64
		strategy   string
		state      string
	)
	err := sc.Scan(&r.ID, &r.SyncRootID, &nodeID, &r.RelPath, &r.GroupID,
		&r.LocalMtime, &r.LocalSize, &localHash, &r.CloudMtime, &r.CloudSize, &cloudHash,
		&baseHash, &keepCopy, &strategy, &state, &resolution, &resolvedAt, &r.CreatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, model.E(model.CodeStoreNotFound, "冲突记录不存在")
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取冲突记录失败")
	}
	r.NodeID = nodeID.Int64
	r.LocalHash = localHash.String
	r.CloudHash = cloudHash.String
	r.BaseHash = baseHash.String
	r.KeepCopyPath = keepCopy.String
	r.Strategy = model.ConflictPolicy(strategy)
	r.State = model.ConflictState(state)
	r.Resolution = model.ConflictResolution(resolution.String)
	r.ResolvedAt = resolvedAt.Int64
	return &r, nil
}

// 编译期断言。
var _ store.ConflictStore = (*conflictStore)(nil)
