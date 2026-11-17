// SPDX-License-Identifier: AGPL-3.0-or-later
// protocolevents.go —— protocol_events 表的实现（T-37，FR-1B 切换审计）。
package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// protocolEventStore 实现 store.ProtocolEventStore。
type protocolEventStore struct{ db *DB }

// protocolEventCols 是读侧列清单。
const protocolEventCols = `id, account_id, at, from_protocol, to_protocol, reason_code, auto`

// Append 实现 store.ProtocolEventStore（追加一行审计，ID 回填自增主键）。
func (s *protocolEventStore) Append(ctx context.Context, ev *model.ProtocolEvent) error {
	if ev == nil || strings.TrimSpace(ev.AccountID) == "" {
		return model.E(model.CodeParamInvalid, "迁移审计行的 account_id 不得为空")
	}
	if ev.At == 0 {
		return model.E(model.CodeParamInvalid, "迁移审计行的 at 不得为 0")
	}
	if ev.ToProtocol == "" {
		return model.E(model.CodeParamInvalid, "迁移审计行的 to_protocol 不得为空")
	}
	if !ev.ReasonCode.IsValid() {
		return model.E(model.CodeParamInvalid, "迁移原因码未登记: %q", ev.ReasonCode)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO protocol_events
			(account_id, at, from_protocol, to_protocol, reason_code, auto)
			VALUES (?,?,?,?,?,?)`,
			ev.AccountID, ev.At, string(ev.FromProtocol), string(ev.ToProtocol),
			string(ev.ReasonCode), boolInt(ev.Auto))
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入协议迁移审计失败: %s", ev.AccountID)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "读取协议迁移审计自增 ID 失败")
		}
		ev.ID = id
		return nil
	})
}

// ListRecent 实现 store.ProtocolEventStore（[sinceMs, +∞)，按 at DESC）。
func (s *protocolEventStore) ListRecent(ctx context.Context, accountID string, sinceMs, limit int64) ([]model.ProtocolEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000 // 禁止无界查询（§7.1）
	}
	rows, err := s.db.read.QueryContext(ctx, `SELECT `+protocolEventCols+`
		FROM protocol_events WHERE account_id = ? AND at >= ?
		ORDER BY at DESC LIMIT ?`, accountID, sinceMs, limit)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询协议迁移审计失败: %s", accountID)
	}
	defer rows.Close()
	out := []model.ProtocolEvent{}
	for rows.Next() {
		ev, scanErr := scanProtocolEvent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *ev)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历协议迁移审计失败")
	}
	return out, nil
}

// Count 实现 store.ProtocolEventStore（自检用）。
func (s *protocolEventStore) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM protocol_events`).Scan(&n); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计协议迁移审计失败")
	}
	return n, nil
}

// scanProtocolEvent 把当前行扫描成 model.ProtocolEvent。
func scanProtocolEvent(row interface{ Scan(...any) error }) (*model.ProtocolEvent, error) {
	var ev model.ProtocolEvent
	var from, to, reason string
	var auto int
	if err := row.Scan(&ev.ID, &ev.AccountID, &ev.At, &from, &to, &reason, &auto); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "扫描协议迁移审计行失败")
	}
	ev.FromProtocol = model.ProtocolID(from)
	ev.ToProtocol = model.ProtocolID(to)
	ev.ReasonCode = model.ProtocolEventReason(reason)
	ev.Auto = auto != 0
	return &ev, nil
}
