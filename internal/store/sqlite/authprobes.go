package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// authProbeStore 实现 store.AuthProbeStore（auth_probes 表，探测历史滚动 7 天）。
type authProbeStore struct{ db *DB }

// authProbeCols 是读侧列清单。
const authProbeCols = `id, account_id, at, trigger, ok, verdict, http_status, biz_code, latency_ms, error_code`

// Append 实现 store.AuthProbeStore（追加一行探测记录，ID 回填自增主键）。
func (s *authProbeStore) Append(ctx context.Context, r *model.AuthProbeRecord) error {
	if strings.TrimSpace(r.AccountID) == "" {
		return model.E(model.CodeParamInvalid, "探测记录的 account_id 不得为空")
	}
	if r.At == 0 {
		return model.E(model.CodeParamInvalid, "探测记录的 at 不得为 0")
	}
	if r.Trigger == "" || !r.Trigger.IsValid() {
		return model.E(model.CodeParamInvalid, "探测记录的 trigger 非法: %q", r.Trigger)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO auth_probes
			(account_id, at, trigger, ok, verdict, http_status, biz_code, latency_ms, error_code)
			VALUES (?,?,?,?,?,?,?,?,?)`,
			r.AccountID, r.At, string(r.Trigger), boolInt(r.OK), r.Verdict,
			r.HTTPStatus, r.BizCode, r.LatencyMs, r.ErrorCode)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入探测记录失败: %s", r.AccountID)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "读取探测记录自增 ID 失败")
		}
		r.ID = id
		return nil
	})
}

// ListRecent 实现 store.AuthProbeStore：某账号在 [sinceMs, +∞) 的记录，按 at DESC。
// limit <= 0 用默认 100，上限 1000。
func (s *authProbeStore) ListRecent(ctx context.Context, accountID string, sinceMs, limit int64) ([]model.AuthProbeRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.read.QueryContext(ctx,
		`SELECT `+authProbeCols+` FROM auth_probes
		 WHERE account_id = ? AND at >= ? ORDER BY at DESC LIMIT ?`,
		accountID, sinceMs, limit)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "读取探测历史失败: %s", accountID)
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.AuthProbeRecord, 0, 16)
	for rows.Next() {
		rec, err := scanProbe(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

// PruneBefore 实现 store.AuthProbeStore：删除 beforeMs 之前的记录（7 天滚动清理）。
func (s *authProbeStore) PruneBefore(ctx context.Context, beforeMs int64) (int64, error) {
	var n int64
	err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM auth_probes WHERE at < ?`, beforeMs)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "清理探测历史失败")
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// Count 实现 store.AuthProbeStore。
func (s *authProbeStore) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_probes`).Scan(&n); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计探测记录失败")
	}
	return n, nil
}

// scanProbe 把一行 auth_probes 扫成行模型。
func scanProbe(row interface {
	Scan(dest ...any) error
}) (*model.AuthProbeRecord, error) {
	var r model.AuthProbeRecord
	var trigger string
	var ok int64
	err := row.Scan(&r.ID, &r.AccountID, &r.At, &trigger, &ok, &r.Verdict,
		&r.HTTPStatus, &r.BizCode, &r.LatencyMs, &r.ErrorCode)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, model.E(model.CodeStoreNotFound, "探测记录不存在")
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取探测记录失败")
	}
	r.Trigger = model.AuthProbeTrigger(trigger)
	r.OK = ok != 0
	return &r, nil
}
