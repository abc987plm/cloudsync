// SPDX-License-Identifier: AGPL-3.0-or-later
// mounts.go —— mounts 表的持久化实现（表结构在 0001_init.sql:277，T-22 直接调用）。
//
// 卸载只改 state（UpdateState），绝不删配置行；只有用户显式 Delete 才删行。
// 时间戳统一 Unix 毫秒（last_online_at / created_at / updated_at）。
package sqlite

import (
	"context"
	"database/sql"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// mountStore 实现 store.MountStore。
type mountStore struct{ db *DB }

// Upsert 按 id 覆盖写配置与状态。
func (s *mountStore) Upsert(ctx context.Context, m *model.Mount) error {
	if m == nil || m.ID == "" {
		return model.E(model.CodeParamInvalid, "mount.id 不得为空")
	}
	if m.AccountID == "" {
		return model.E(model.CodeParamInvalid, "mount.account_id 不得为空")
	}
	if m.DriveLetter == "" {
		return model.E(model.CodeParamInvalid, "mount.drive_letter 不得为空")
	}
	if !m.Mode.IsValid() {
		m.Mode = model.MountModeRW
	}
	if !m.State.IsValid() {
		m.State = model.MountUnmounted
	}
	if m.CreatedAt <= 0 || m.UpdatedAt <= 0 {
		return model.E(model.CodeParamInvalid, "mount.created_at/updated_at 不得为 0")
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO mounts
			(id, account_id, cloud_rel_path, drive_letter, volume_label, mode, auto_mount,
			 fallback_letters, cache_limit, state, error_code, last_online_at, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET
			 account_id=excluded.account_id, cloud_rel_path=excluded.cloud_rel_path,
			 drive_letter=excluded.drive_letter, volume_label=excluded.volume_label,
			 mode=excluded.mode, auto_mount=excluded.auto_mount,
			 fallback_letters=excluded.fallback_letters, cache_limit=excluded.cache_limit,
			 state=excluded.state, error_code=excluded.error_code,
			 last_online_at=excluded.last_online_at, updated_at=excluded.updated_at`,
			m.ID, m.AccountID, m.CloudRelPath, m.DriveLetter, m.VolumeLabel,
			string(m.Mode), boolToInt(m.AutoMount), m.FallbackLetters, m.CacheLimit,
			string(m.State), nullString(m.ErrorCode), m.LastOnlineAtMs, m.CreatedAt, m.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入 mount 失败: %s", m.ID)
		}
		return nil
	})
}

// Get 按 id 读取。
func (s *mountStore) Get(ctx context.Context, id string) (*model.Mount, error) {
	row := s.db.read.QueryRowContext(ctx, `SELECT id, account_id, cloud_rel_path, drive_letter,
		volume_label, mode, auto_mount, fallback_letters, cache_limit, state,
		COALESCE(error_code,''), last_online_at, created_at, updated_at FROM mounts WHERE id=?`, id)
	m, err := scanMount(row)
	if err == sql.ErrNoRows {
		return nil, model.E(model.CodeStoreNotFound, "mount 不存在: %s", id)
	}
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "读取 mount 失败: %s", id)
	}
	return m, nil
}

// List 返回全部挂载（按 created_at, id 排序）；空表返回空切片。
func (s *mountStore) List(ctx context.Context) ([]model.Mount, error) {
	rows, err := s.db.read.QueryContext(ctx, `SELECT id, account_id, cloud_rel_path, drive_letter,
		volume_label, mode, auto_mount, fallback_letters, cache_limit, state,
		COALESCE(error_code,''), last_online_at, created_at, updated_at
		FROM mounts ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列举 mount 失败")
	}
	defer rows.Close()
	out := make([]model.Mount, 0)
	for rows.Next() {
		m, scanErr := scanMount(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历 mount 失败")
	}
	return out, nil
}

// UpdateState 只改运行态字段（配置面不动）。
func (s *mountStore) UpdateState(ctx context.Context, id string, state model.MountState,
	errorCode string, lastOnlineAtMs, atMs int64) error {

	if !state.IsValid() {
		return model.E(model.CodeParamInvalid, "非法 mount 状态: %s", state)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE mounts SET state=?, error_code=?,
			last_online_at=?, updated_at=? WHERE id=?`,
			string(state), nullString(errorCode), lastOnlineAtMs, atMs, id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新 mount 状态失败: %s", id)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return model.E(model.CodeStoreNotFound, "mount 不存在: %s", id)
		}
		return nil
	})
}

// Delete 删除配置行（仅显式删除挂载时调用）。
func (s *mountStore) Delete(ctx context.Context, id string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mounts WHERE id=?`, id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除 mount 失败: %s", id)
		}
		return nil
	})
}

// mountScanner 同时适配 *sql.Row 与 *sql.Rows。
type mountScanner interface {
	Scan(dest ...any) error
}

// scanMount 把一行扫描为 model.Mount。
func scanMount(row mountScanner) (*model.Mount, error) {
	var m model.Mount
	var auto int
	var mode, state string
	err := row.Scan(&m.ID, &m.AccountID, &m.CloudRelPath, &m.DriveLetter,
		&m.VolumeLabel, &mode, &auto, &m.FallbackLetters, &m.CacheLimit,
		&state, &m.ErrorCode, &m.LastOnlineAtMs, &m.CreatedAt, &m.UpdatedAt)
	if err != nil {
		return nil, err
	}
	m.Mode = model.MountMode(mode)
	m.State = model.MountState(state)
	m.AutoMount = auto != 0
	return &m, nil
}

// 编译期断言：本实现满足窄接口契约。
var (
	_ store.PinStore   = (*pinStore)(nil)
	_ store.MountStore = (*mountStore)(nil)
)
