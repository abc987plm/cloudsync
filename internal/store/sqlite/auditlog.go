package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// defaultAuditListLimit 是审计日志单页默认条数。
const defaultAuditListLimit = 100

// auditLogStore 实现 store.AuditLogStore。
type auditLogStore struct{ db *DB }

// Append 实现 store.AuditLogStore。
func (s *auditLogStore) Append(ctx context.Context, e *model.AuditEntry) error {
	if e == nil || e.Action == "" {
		return model.E(model.CodeParamInvalid, "审计动作不得为空")
	}
	if e.Actor == "" {
		e.Actor = model.DefaultAuditActor
	}
	if e.IP == "" {
		e.IP = "127.0.0.1"
	}
	if e.At == 0 {
		e.At = time.Now().UnixMilli()
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO audit_log (actor, action, target, detail, ip, at)
			VALUES (?,?,?,?,?,?)`, e.Actor, e.Action, e.Target, e.Detail, e.IP, e.At)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入审计日志失败: %s", e.Action)
		}
		if id, idErr := res.LastInsertId(); idErr == nil {
			e.ID = id
		}
		return nil
	})
}

// List 实现 store.AuditLogStore（按时间倒序，单页上限 1000）。
func (s *auditLogStore) List(ctx context.Context, limit int) ([]model.AuditEntry, error) {
	if limit <= 0 {
		limit = defaultAuditListLimit
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.read.QueryContext(ctx,
		`SELECT id, actor, action, target, detail, ip, at FROM audit_log
		 ORDER BY at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询审计日志失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.AuditEntry, 0, limit)
	for rows.Next() {
		var e model.AuditEntry
		if scanErr := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.Target, &e.Detail, &e.IP, &e.At); scanErr != nil {
			return nil, model.Wrap(model.CodeStoreIO, scanErr, "读取审计日志行失败")
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历审计日志失败")
	}
	return out, nil
}

// 编译期断言。
var _ store.AuditLogStore = (*auditLogStore)(nil)
