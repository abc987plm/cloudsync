package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// syncRootColumns 是 sync_roots 表的投影列。
const syncRootColumns = `id, account_id, cloud_rel_path, local_path, local_path_lower, volume_id,
	root_frn, direction, conflict_policy, delete_policy, exclude_rules, state, engine, cache_limit,
	poll_interval, debounce_ms, auto_start, usn_journal_id, usn_cursor, usn_cursor_at,
	last_reconcile_at, last_sync_at, error_code, error_detail, created_at, updated_at`

// syncRootInsertSQL 见 accounts.go 的同名做法（占位符数与列数严格相等）。
var syncRootInsertSQL = `INSERT INTO sync_roots (` + syncRootColumns + `) VALUES (` + placeholders(26) + `)`

// syncRootStore 实现 store.SyncRootStore。
type syncRootStore struct{ db *DB }

// Create 实现 store.SyncRootStore。
func (s *syncRootStore) Create(ctx context.Context, r *model.SyncRoot) error {
	if r == nil || r.ID == "" {
		return model.E(model.CodeParamInvalid, "同步盘 ID 不得为空")
	}
	if r.AccountID == "" {
		return model.E(model.CodeParamInvalid, "同步盘缺少 account_id")
	}
	if r.LocalPath == "" {
		return model.E(model.CodeParamInvalid, "同步盘缺少本地路径")
	}
	if err := model.ValidateCloudRelPath(r.CloudRelPath); err != nil {
		return err
	}
	if r.Direction == "" {
		r.Direction = model.DirBidir
	}
	if !r.Direction.IsValid() {
		return model.E(model.CodeParamInvalid, "非法同步方向: %s", r.Direction)
	}
	if r.ConflictPolicy == "" {
		r.ConflictPolicy = model.ConflictKeepBoth
	}
	if !r.ConflictPolicy.IsValid() {
		return model.E(model.CodeParamInvalid, "非法冲突策略: %s", r.ConflictPolicy)
	}
	if r.DeletePolicy == "" {
		r.DeletePolicy = model.DeleteMirror
	}
	if !r.DeletePolicy.IsValid() {
		return model.E(model.CodeParamInvalid, "非法删除策略: %s", r.DeletePolicy)
	}
	if r.State == "" {
		r.State = model.SyncRootActive
	}
	if r.Engine == "" {
		r.Engine = model.EngineCFAPI
	}
	r.NormalizeIntervals()
	if r.CacheLimit == 0 {
		r.CacheLimit = -1
	}
	r.LocalPathLower = model.LowerASCII(r.LocalPath)
	now := time.Now().UnixMilli()
	if r.CreatedAt == 0 {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, syncRootInsertSQL,
			r.ID, r.AccountID, r.CloudRelPath, r.LocalPath, r.LocalPathLower, r.VolumeID,
			r.RootFRN, string(r.Direction), string(r.ConflictPolicy), string(r.DeletePolicy),
			r.ExcludeRules, string(r.State), string(r.Engine), r.CacheLimit, r.PollInterval,
			r.DebounceMs, boolToInt(r.AutoStart), r.USNJournalID, r.USNCursor, r.USNCursorAt,
			r.LastReconcileAt, r.LastSyncAt, nullableStr(r.ErrorCode), nullableStr(r.ErrorDetail),
			r.CreatedAt, r.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "创建同步盘失败: %s", r.LocalPath)
		}
		return nil
	})
}

// Get 实现 store.SyncRootStore。
func (s *syncRootStore) Get(ctx context.Context, id string) (*model.SyncRoot, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+syncRootColumns+" FROM sync_roots WHERE id = ? LIMIT 1", id)
	return scanSyncRoot(row)
}

// List 实现 store.SyncRootStore。
func (s *syncRootStore) List(ctx context.Context) ([]model.SyncRoot, error) {
	return s.query(ctx, "SELECT "+syncRootColumns+" FROM sync_roots ORDER BY created_at ASC")
}

// ListByAccount 实现 store.SyncRootStore。
func (s *syncRootStore) ListByAccount(ctx context.Context, accountID string) ([]model.SyncRoot, error) {
	return s.query(ctx,
		"SELECT "+syncRootColumns+" FROM sync_roots WHERE account_id = ? ORDER BY created_at ASC",
		accountID)
}

// query 执行查询并扫描成切片。
func (s *syncRootStore) query(ctx context.Context, q string, args ...any) ([]model.SyncRoot, error) {
	rows, err := s.db.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询同步盘失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.SyncRoot, 0, 4)
	for rows.Next() {
		r, scanErr := scanSyncRoot(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历同步盘失败")
	}
	return out, nil
}

// UpdateState 实现 store.SyncRootStore。
func (s *syncRootStore) UpdateState(ctx context.Context, id string, state model.SyncRootState, pausedBy model.PausedBy, code, detail string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE sync_roots SET state = ?, error_code = ?, error_detail = ?, updated_at = ?
			 WHERE id = ?`,
			string(state), nullableStr(code), nullableStr(detail), time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新同步盘状态失败: %s", id)
		}
		// pausedBy 没有独立列：它由 state+error_detail 承载（state=paused 时 detail 记来源），
		// 这样无需为 v2 迁移增加列（DDL 只在 T-35 变更）。
		if state == model.SyncRootPausedState && detail == "" && pausedBy != model.PausedByNone {
			_, err = tx.ExecContext(ctx,
				"UPDATE sync_roots SET error_detail = ? WHERE id = ?",
				string(pausedBy), id)
			if err != nil {
				return model.Wrap(model.CodeStoreIO, err, "更新同步盘暂停来源失败: %s", id)
			}
		}
		return nil
	})
}

// UpdateUSNCursor 实现 store.SyncRootStore。
func (s *syncRootStore) UpdateUSNCursor(ctx context.Context, id string, journalID uint64, cursor int64, at int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE sync_roots SET usn_journal_id = ?, usn_cursor = ?, usn_cursor_at = ?,
			 updated_at = ? WHERE id = ?`,
			journalID, cursor, at, time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新 USN 游标失败: %s", id)
		}
		return nil
	})
}

// UpdateDirection 实现 store.SyncRootStore（T-16 方向切换落库点）。
func (s *syncRootStore) UpdateDirection(ctx context.Context, id string, d model.Direction) error {
	if !d.IsValid() {
		return model.E(model.CodeParamInvalid, "非法同步方向: %s", d)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE sync_roots SET direction = ?, updated_at = ? WHERE id = ?",
			string(d), time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新同步方向失败: %s", id)
		}
		return nil
	})
}

// Delete 实现 store.SyncRootStore。
func (s *syncRootStore) Delete(ctx context.Context, id string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sync_roots WHERE id = ?", id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除同步盘失败: %s", id)
		}
		return nil
	})
}

// scanSyncRoot 按 syncRootColumns 的顺序读出一行。
func scanSyncRoot(sc rowScanner) (*model.SyncRoot, error) {
	var (
		r         model.SyncRoot
		direction string
		conflict  string
		delPolicy string
		state     string
		engine    string
		autoStart int
		errCode   sql.NullString
		errDetail sql.NullString
	)
	err := sc.Scan(
		&r.ID, &r.AccountID, &r.CloudRelPath, &r.LocalPath, &r.LocalPathLower, &r.VolumeID,
		&r.RootFRN, &direction, &conflict, &delPolicy, &r.ExcludeRules, &state, &engine, &r.CacheLimit,
		&r.PollInterval, &r.DebounceMs, &autoStart, &r.USNJournalID, &r.USNCursor, &r.USNCursorAt,
		&r.LastReconcileAt, &r.LastSyncAt, &errCode, &errDetail, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, model.E(model.CodeStoreNotFound, "同步盘不存在")
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取同步盘失败")
	}
	r.Direction = model.Direction(direction)
	r.ConflictPolicy = model.ConflictPolicy(conflict)
	r.DeletePolicy = model.DeletePolicy(delPolicy)
	r.State = model.SyncRootState(state)
	r.Engine = model.PlaceholderEngine(engine)
	r.AutoStart = autoStart != 0
	r.ErrorCode = errCode.String
	r.ErrorDetail = errDetail.String
	if r.State == model.SyncRootPausedState {
		switch r.ErrorDetail {
		case string(model.PausedByUser), string(model.PausedByGlobal), string(model.PausedByDriver):
			r.PausedBy = model.PausedBy(r.ErrorDetail)
		}
	}
	return &r, nil
}

// 编译期断言。
var _ store.SyncRootStore = (*syncRootStore)(nil)
