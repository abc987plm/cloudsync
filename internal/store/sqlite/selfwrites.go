package sqlite

// selfwrites.go 实现 self_writes 表的读写（ADR-02 回环抑制票据持久化）。
//
// 写入模式与全库一致：经唯一写者（db.wr）串行提交，读走独立连接池。
// 票据量级很小（活跃 ≤ 千），不做攒批接口——批量 Put 一次事务即可。

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// selfWriteColumns 是 self_writes 的列顺序（scanSelfWrite 与写入共用）。
const selfWriteColumns = `id, volume_id, frn, rel_path, kind, expect_size, expect_mtime, floor_usn, seal_usn, deadline, created_at`

// selfWriteStore 实现 store.SelfWriteStore。
type selfWriteStore struct{ db *DB }

// Put 实现 store.SelfWriteStore：批量插入，回填自增 ID。
func (s *selfWriteStore) Put(ctx context.Context, tickets []*model.SelfWrite) error {
	if len(tickets) == 0 {
		return nil
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, t := range tickets {
			res, err := tx.ExecContext(ctx,
				`INSERT INTO self_writes (volume_id, frn, rel_path, kind, expect_size, expect_mtime,
				 floor_usn, seal_usn, deadline, created_at)
				 VALUES (?,?,?,?,?,?,?,?,?,?)`,
				int64(t.VolumeID), int64(t.FRN), t.RelPath, string(t.Kind),
				t.ExpectSize, t.ExpectMtime, t.FloorUSN, t.SealUSN, t.Deadline, t.CreatedAt)
			if err != nil {
				return model.Wrap(model.CodeStoreIO, err, "写入回环抑制票据失败 (path=%s)", t.RelPath)
			}
			id, err := res.LastInsertId()
			if err != nil {
				return model.Wrap(model.CodeStoreIO, err, "读取票据自增 ID 失败")
			}
			t.ID = uint64(id)
		}
		return nil
	})
}

// Seal 实现 store.SelfWriteStore：封票写 seal_usn。
func (s *selfWriteStore) Seal(ctx context.Context, id uint64, sealUSN int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"UPDATE self_writes SET seal_usn = ? WHERE id = ?", sealUSN, int64(id)); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "封票失败 (id=%d)", id)
		}
		return nil
	})
}

// Delete 实现 store.SelfWriteStore：按 id 批量删除。
func (s *selfWriteStore) Delete(ctx context.Context, ids []uint64) error {
	if len(ids) == 0 {
		return nil
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// IN 占位符逐个拼（票据量级小，不值得引入重写器）。
		ph := strings.Repeat("?,", len(ids))
		ph = ph[:len(ph)-1]
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = int64(id)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM self_writes WHERE id IN ("+ph+")", args...); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除回环抑制票据失败 (%d 条)", len(ids))
		}
		return nil
	})
}

// ListAll 实现 store.SelfWriteStore：全量读取（重启恢复用）。
func (s *selfWriteStore) ListAll(ctx context.Context) ([]model.SelfWrite, error) {
	rows, err := s.db.read.QueryContext(ctx,
		"SELECT "+selfWriteColumns+" FROM self_writes ORDER BY id ASC")
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "读取回环抑制票据失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.SelfWrite, 0, 32)
	for rows.Next() {
		t, scanErr := scanSelfWrite(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历回环抑制票据失败")
	}
	return out, nil
}

// scanSelfWrite 读一行（INTEGER 列转回 uint64 时注意符号位）。
func scanSelfWrite(sc rowScanner) (*model.SelfWrite, error) {
	var (
		id, volumeID, frn                      int64
		relPath, kind                          string
		expectSize, expectMtime                int64
		floorUSN, sealUSN, deadline, createdAt int64
	)
	if err := sc.Scan(&id, &volumeID, &frn, &relPath, &kind, &expectSize,
		&expectMtime, &floorUSN, &sealUSN, &deadline, &createdAt); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "读取回环抑制票据行失败")
	}
	return &model.SelfWrite{
		ID:          uint64(id),
		VolumeID:    uint64(volumeID),
		FRN:         uint64(frn),
		RelPath:     relPath,
		Kind:        model.SelfWriteKind(kind),
		ExpectSize:  expectSize,
		ExpectMtime: expectMtime,
		FloorUSN:    floorUSN,
		SealUSN:     sealUSN,
		Deadline:    deadline,
		CreatedAt:   createdAt,
	}, nil
}

// 编译期接口断言。
var _ store.SelfWriteStore = (*selfWriteStore)(nil)
