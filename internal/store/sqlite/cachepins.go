// SPDX-License-Identifier: AGPL-3.0-or-later
// cachepins.go —— placeholder_pin 表的实现（M3 T-21，迁移 v8）。
//
// 所有写经 db.wr 单写者；读走 db.read 连接池。PinExpireAt 统一 Unix 毫秒：
// 0=未钉住、-1=永久、>0=到期时刻，禁止秒口径。
package sqlite

import (
	"context"
	"database/sql"

	"github.com/cloudsync/drive/internal/model"
)

// pinStore 实现 store.PinStore。
type pinStore struct{ db *DB }

// Upsert 按 file_path 覆盖写映射与到期时间。
func (s *pinStore) Upsert(ctx context.Context, rec *model.PinRecord) error {
	if rec == nil || rec.FilePath == "" {
		return model.E(model.CodeParamInvalid, "placeholder_pin.file_path 不得为空")
	}
	if rec.KeyHash == "" {
		return model.E(model.CodeParamInvalid, "placeholder_pin.key_hash 不得为空")
	}
	if rec.UpdatedAt <= 0 {
		return model.E(model.CodeParamInvalid, "placeholder_pin.updated_at 不得为 0")
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO placeholder_pin
			(file_path, key_hash, pin_expire_at, updated_at) VALUES (?,?,?,?)
			ON CONFLICT(file_path) DO UPDATE SET
			 key_hash=excluded.key_hash, pin_expire_at=excluded.pin_expire_at,
			 updated_at=excluded.updated_at`,
			rec.FilePath, rec.KeyHash, rec.PinExpireAt, rec.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入 placeholder_pin 失败: %s", rec.FilePath)
		}
		return nil
	})
}

// Get 按文件路径读取。
func (s *pinStore) Get(ctx context.Context, filePath string) (*model.PinRecord, error) {
	var rec model.PinRecord
	err := s.db.read.QueryRowContext(ctx,
		`SELECT file_path, key_hash, pin_expire_at, updated_at FROM placeholder_pin WHERE file_path=?`,
		filePath).Scan(&rec.FilePath, &rec.KeyHash, &rec.PinExpireAt, &rec.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, model.E(model.CodeStoreNotFound, "pin 映射不存在: %s", filePath)
	}
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "读取 placeholder_pin 失败: %s", filePath)
	}
	return &rec, nil
}

// ListPinned 返回全部有效 pin（永久 -1 或未到期）；永久在前、到期时间升序。
// 空结果必须是 [] 而不是 nil（避免 JSON null）。
func (s *pinStore) ListPinned(ctx context.Context, nowMs int64) ([]model.PinRecord, error) {
	rows, err := s.db.read.QueryContext(ctx, `SELECT file_path, key_hash, pin_expire_at, updated_at
		FROM placeholder_pin WHERE pin_expire_at=-1 OR pin_expire_at>?
		ORDER BY pin_expire_at DESC, file_path ASC`, nowMs)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列举有效 pin 失败")
	}
	defer rows.Close()
	out := make([]model.PinRecord, 0)
	for rows.Next() {
		var rec model.PinRecord
		if err := rows.Scan(&rec.FilePath, &rec.KeyHash, &rec.PinExpireAt, &rec.UpdatedAt); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "扫描 pin 映射失败")
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历 pin 映射失败")
	}
	return out, nil
}

// Delete 删除映射（unpin）；不存在时静默成功。
func (s *pinStore) Delete(ctx context.Context, filePath string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM placeholder_pin WHERE file_path=?`, filePath); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除 pin 映射失败: %s", filePath)
		}
		return nil
	})
}
