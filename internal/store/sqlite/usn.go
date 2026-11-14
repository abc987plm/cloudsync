package sqlite

// 本文件实现 usn_frn_index 的读写（ADR-02 的 FRN 上溯索引）。

import (
	"context"
	"database/sql"
	"errors"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// usnBatchMax 是单次批量写入的条目上限。
//
// 与节点批量对齐（500）：USN 一次积压可能上千条，但单语句参数上限是 999，
// 每行 6 个参数 → 500×6=3000 会超限，因此这里按 150 行切（150×6=900 < 999）。
const usnBatchMax = 150

// usnColumns 是 usn_frn_index 的列顺序。
const usnColumns = `frn, volume_id, parent_frn, name, is_dir, updated_usn`

// usnStore 实现 store.USNIndexStore。
type usnStore struct{ db *DB }

// Upsert 实现 store.USNIndexStore。
//
// 语义：同一 (volume_id, frn) 覆盖写，且**只有更新的 USN 才生效**——
// USN 事件可能乱序（多线程读取 + 队列重排），旧的"重命名到 A"不能盖掉新的"重命名到 B"。
func (u *usnStore) Upsert(ctx context.Context, entries []model.USNFrnEntry) error {
	if len(entries) == 0 {
		return nil
	}
	for start := 0; start < len(entries); start += usnBatchMax {
		end := min(start+usnBatchMax, len(entries))
		batch := entries[start:end]
		err := u.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
			return upsertUSNChunk(ctx, tx, batch)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// upsertUSNChunk 在给定事务内写入一批（多行 VALUES）。
func upsertUSNChunk(ctx context.Context, tx *sql.Tx, entries []model.USNFrnEntry) error {
	var (
		sb   = make([]byte, 0, len(entries)*96)
		args = make([]any, 0, len(entries)*6)
	)
	sb = append(sb, "INSERT INTO usn_frn_index ("+usnColumns+") VALUES "...)
	for i, e := range entries {
		if i > 0 {
			sb = append(sb, ',')
		}
		sb = append(sb, "(?,?,?,?,?,?)"...)
		args = append(args, int64(e.FRN), int64(e.VolumeID), int64(e.ParentFRN), e.Name, boolToInt(e.IsDir), e.UpdatedUSN)
	}
	sb = append(sb, ` ON CONFLICT(volume_id, frn) DO UPDATE SET
		parent_frn = excluded.parent_frn,
		name = excluded.name,
		is_dir = excluded.is_dir,
		updated_usn = excluded.updated_usn
		WHERE excluded.updated_usn >= usn_frn_index.updated_usn`...)
	if _, err := tx.ExecContext(ctx, string(sb), args...); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "写入 FRN 索引失败（%d 行）", len(entries))
	}
	return nil
}

// LookupByFRN 实现 store.USNIndexStore。
func (u *usnStore) LookupByFRN(ctx context.Context, volumeID, frn uint64) (*model.USNFrnEntry, error) {
	row := u.db.read.QueryRowContext(ctx,
		"SELECT "+usnColumns+" FROM usn_frn_index WHERE volume_id = ? AND frn = ? LIMIT 1",
		int64(volumeID), int64(frn))
	e, err := scanUSN(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
				"FRN 未索引 volume=%d frn=%d", volumeID, frn)
		}
		return nil, err
	}
	return e, nil
}

// LookupChildren 实现 store.USNIndexStore（走 idx_frn_parent）。
func (u *usnStore) LookupChildren(ctx context.Context, volumeID, parentFRN uint64) ([]model.USNFrnEntry, error) {
	rows, err := u.db.read.QueryContext(ctx,
		"SELECT "+usnColumns+" FROM usn_frn_index WHERE volume_id = ? AND parent_frn = ? ORDER BY name ASC",
		int64(volumeID), int64(parentFRN))
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询 FRN 子项失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.USNFrnEntry, 0, 16)
	for rows.Next() {
		e, scanErr := scanUSN(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *e)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历 FRN 子项失败")
	}
	return out, nil
}

// DeleteByVolume 实现 store.USNIndexStore。
func (u *usnStore) DeleteByVolume(ctx context.Context, volumeID uint64) (int64, error) {
	var affected int64
	err := u.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM usn_frn_index WHERE volume_id = ?", int64(volumeID))
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "清理卷 FRN 索引失败")
		}
		if n, raErr := res.RowsAffected(); raErr == nil {
			affected = n
		}
		return nil
	})
	return affected, err
}

// Count 实现 store.USNIndexStore。
func (u *usnStore) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := u.db.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM usn_frn_index").Scan(&n); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计 FRN 索引失败")
	}
	return n, nil
}

// scanUSN 读出一行（注意 SQL 里是 INTEGER，需要转换回 uint64）。
func scanUSN(sc rowScanner) (*model.USNFrnEntry, error) {
	var (
		frn, volumeID, parentFRN int64
		name                     string
		isDir                    int
		updatedUSN               int64
	)
	if err := sc.Scan(&frn, &volumeID, &parentFRN, &name, &isDir, &updatedUSN); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err // 由调用方决定如何包装
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取 FRN 索引失败")
	}
	return &model.USNFrnEntry{
		FRN:        uint64(frn),
		VolumeID:   uint64(volumeID),
		ParentFRN:  uint64(parentFRN),
		Name:       name,
		IsDir:      isDir != 0,
		UpdatedUSN: updatedUSN,
	}, nil
}
