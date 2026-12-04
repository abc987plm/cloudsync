package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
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

// List 实现 store.AuditLogStore（keyset 分页，单页上限 1000）。
//
// 排序 `at DESC, id DESC`：同一毫秒可能落多条（批量操作与埋点同帧），
// 只按 at 排序的游标一定漏行或重复行。游标条件因此必须是
// `(at < c.at OR (at = c.at AND id < c.id))` 的复合形式。
//
// 取 `limit+1` 行判"还有没有下一页"，多出的那一行丢掉——不额外跑 COUNT
// （大表上 COUNT 比多取一行贵得多，而且仍然有竞态）。
func (s *auditLogStore) List(ctx context.Context, f model.AuditFilter) ([]model.AuditEntry, string, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultAuditListLimit
	}
	if limit > 1000 {
		limit = 1000
	}
	var conds []string
	var args []any
	if f.Action != "" {
		conds = append(conds, "action = ?")
		args = append(args, f.Action)
	}
	if f.From > 0 {
		conds = append(conds, "at >= ?")
		args = append(args, f.From)
	}
	if f.To > 0 {
		conds = append(conds, "at <= ?")
		args = append(args, f.To)
	}
	if f.CursorAt > 0 {
		conds = append(conds, "(at < ? OR (at = ? AND id < ?))")
		args = append(args, f.CursorAt, f.CursorAt, f.CursorID)
	}
	q := `SELECT id, actor, action, target, detail, ip, at FROM audit_log`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY at DESC, id DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.db.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", model.Wrap(model.CodeStoreIO, err, "查询审计日志失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.AuditEntry, 0, limit+1)
	for rows.Next() {
		var e model.AuditEntry
		if scanErr := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.Target, &e.Detail, &e.IP, &e.At); scanErr != nil {
			return nil, "", model.Wrap(model.CodeStoreIO, scanErr, "读取审计日志行失败")
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", model.Wrap(model.CodeStoreIO, err, "遍历审计日志失败")
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = fmt.Sprintf("%d|%d", last.At, last.ID)
	}
	return out, next, nil
}

// 编译期断言。
var _ store.AuditLogStore = (*auditLogStore)(nil)
