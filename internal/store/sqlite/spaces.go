package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// accountSpaceStore 实现 store.AccountSpaceStore（account_spaces 表）。
//
// 该表是多空间路径模型的唯一事实来源：path_segment 列上有 (account_id, path_segment)
// 唯一索引，段冲突由数据库兜底拒绝——即使上层校验有洞，也不会出现两条路径指向同一空间。
type accountSpaceStore struct{ db *DB }

// accountSpaceCols 是读写共用的列清单（与 DDL 列序一致）。
const accountSpaceCols = `account_id, space_id, kind, display_name, path_segment, parent_cloud_id,
	readonly, hidden, quota_scoped, rate_scoped,
	quota_total, quota_used, quota_fetched_at, caps_json, caps_probed_at,
	state, state_detail, last_seen_at, created_at, updated_at`

// Upsert 实现 store.AccountSpaceStore。
func (s *accountSpaceStore) Upsert(ctx context.Context, sp *model.AccountSpace) error {
	if err := validateSpaceRow(sp); err != nil {
		return err
	}
	if sp.CreatedAt == 0 {
		sp.CreatedAt = sp.UpdatedAt
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO account_spaces (`+accountSpaceCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (account_id, space_id) DO UPDATE SET
				kind=excluded.kind,
				display_name=excluded.display_name,
				path_segment=excluded.path_segment,
				parent_cloud_id=excluded.parent_cloud_id,
				readonly=excluded.readonly,
				hidden=excluded.hidden,
				quota_scoped=excluded.quota_scoped,
				rate_scoped=excluded.rate_scoped,
				quota_total=excluded.quota_total,
				quota_used=excluded.quota_used,
				quota_fetched_at=excluded.quota_fetched_at,
				caps_json=excluded.caps_json,
				caps_probed_at=excluded.caps_probed_at,
				state=excluded.state,
				state_detail=excluded.state_detail,
				last_seen_at=excluded.last_seen_at,
				updated_at=excluded.updated_at`,
			sp.AccountID, sp.SpaceID, string(sp.Kind), sp.DisplayName, sp.PathSegment, nullableStr(sp.ParentCloudID),
			boolInt(sp.Readonly), boolInt(sp.Hidden), boolInt(sp.QuotaScoped), boolInt(sp.RateScoped),
			sp.QuotaTotal, sp.QuotaUsed, sp.QuotaFetchedAt, nullableStr(sp.CapsJSON), sp.CapsProbedAt,
			string(sp.State), sp.StateDetail, sp.LastSeenAt, sp.CreatedAt, sp.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入空间元数据失败: %s/%s", sp.AccountID, sp.SpaceID)
		}
		return nil
	})
}

// Get 实现 store.AccountSpaceStore。
func (s *accountSpaceStore) Get(ctx context.Context, accountID, spaceID string) (*model.AccountSpace, error) {
	row := s.db.read.QueryRowContext(ctx,
		`SELECT `+accountSpaceCols+` FROM account_spaces WHERE account_id = ? AND space_id = ?`,
		accountID, spaceID)
	return scanAccountSpace(row)
}

// GetBySegment 实现 store.AccountSpaceStore（idx_spaces_segment 精确命中）。
func (s *accountSpaceStore) GetBySegment(ctx context.Context, accountID, pathSegment string) (*model.AccountSpace, error) {
	row := s.db.read.QueryRowContext(ctx,
		`SELECT `+accountSpaceCols+` FROM account_spaces WHERE account_id = ? AND path_segment = ?`,
		accountID, pathSegment)
	return scanAccountSpace(row)
}

// List 实现 store.AccountSpaceStore（按 space_id 排序，输出稳定可断言）。
func (s *accountSpaceStore) List(ctx context.Context, accountID string) ([]model.AccountSpace, error) {
	rows, err := s.db.read.QueryContext(ctx,
		`SELECT `+accountSpaceCols+` FROM account_spaces WHERE account_id = ? ORDER BY space_id`,
		accountID)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列举空间失败: %s", accountID)
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.AccountSpace, 0, 4)
	for rows.Next() {
		sp, err := scanAccountSpace(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sp)
	}
	return out, rows.Err()
}

// DeleteByAccount 实现 store.AccountSpaceStore。
func (s *accountSpaceStore) DeleteByAccount(ctx context.Context, accountID string) (int64, error) {
	var n int64
	err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM account_spaces WHERE account_id = ?`, accountID)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "清理空间失败: %s", accountID)
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// Count 实现 store.AccountSpaceStore。
func (s *accountSpaceStore) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_spaces`).Scan(&n); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计空间数失败")
	}
	return n, nil
}

// scanAccountSpace 把一行 account_spaces 扫成行模型。
func scanAccountSpace(row interface {
	Scan(dest ...any) error
}) (*model.AccountSpace, error) {
	var sp model.AccountSpace
	var kind, state string
	var parentID, capsJSON sql.NullString
	var readonly, hidden, quotaScoped, rateScoped int64
	err := row.Scan(&sp.AccountID, &sp.SpaceID, &kind, &sp.DisplayName, &sp.PathSegment, &parentID,
		&readonly, &hidden, &quotaScoped, &rateScoped,
		&sp.QuotaTotal, &sp.QuotaUsed, &sp.QuotaFetchedAt, &capsJSON, &sp.CapsProbedAt,
		&state, &sp.StateDetail, &sp.LastSeenAt, &sp.CreatedAt, &sp.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, model.E(model.CodeStoreNotFound, "空间不存在")
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取空间元数据失败")
	}
	sp.Kind = model.SpaceKind(kind)
	sp.State = model.SpaceState(state)
	sp.ParentCloudID = parentID.String
	sp.CapsJSON = capsJSON.String
	sp.Readonly = readonly != 0
	sp.Hidden = hidden != 0
	sp.QuotaScoped = quotaScoped != 0
	sp.RateScoped = rateScoped != 0
	return &sp, nil
}

// boolInt 把布尔转成 0/1（INTEGER 列的统一写法）。
func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// validateSpaceRow 校验空间行的必填面（account_id/space_id/path_segment/kind）。
func validateSpaceRow(sp *model.AccountSpace) error {
	if strings.TrimSpace(sp.AccountID) == "" || strings.TrimSpace(sp.SpaceID) == "" {
		return model.E(model.CodeParamInvalid, "空间的 account_id/space_id 不得为空")
	}
	if strings.TrimSpace(sp.PathSegment) == "" {
		return model.E(model.CodeParamInvalid, "空间的 path_segment 不得为空: %s/%s", sp.AccountID, sp.SpaceID)
	}
	if strings.ContainsAny(sp.PathSegment, `/\:*?"<>|`) {
		return model.E(model.CodeParamInvalid, "path_segment 含非法字符: %s", sp.PathSegment)
	}
	if sp.UpdatedAt == 0 {
		return model.E(model.CodeParamInvalid, "updated_at 不得为 0: %s/%s", sp.AccountID, sp.SpaceID)
	}
	if sp.State == "" {
		sp.State = model.SpaceStateOK
	}
	return nil
}
