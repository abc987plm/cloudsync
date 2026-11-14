package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// accountColumns 是 accounts 表的投影列。
const accountColumns = `id, drive_id, alias, alias_lower, nickname, avatar_url, status, status_detail,
	secret_ref, token_expires_at, caps_override, caps_probed_at, cert_fingerprint, proxy_mode,
	proxy_url, quota_total, quota_used, quota_fetched_at, concurrency, readonly, sort_order,
	created_at, updated_at`

// accountInsertSQL 用占位符生成器拼装，避免手写 23 个 "?" 时数错（列数与占位符数必须严格相等）。
var accountInsertSQL = `INSERT INTO accounts (` + accountColumns + `) VALUES (` + placeholders(23) + `)`

// accountStore 实现 store.AccountStore。
type accountStore struct{ db *DB }

// UpsertDrive 写入/更新驱动注册镜像（drives 表）。
//
// accounts.drive_id 有外键指向 drives(drive_id)，因此新增账号前必须先登记驱动。
func (d *DB) UpsertDrive(ctx context.Context, driveID, name, implVersion string, caps model.Capability) error {
	raw, err := json.Marshal(caps)
	if err != nil {
		return model.Wrap(model.CodeParamInvalid, err, "序列化驱动能力失败: %s", driveID)
	}
	now := time.Now().UnixMilli()
	return d.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO drives
			(drive_id, name, impl_version, default_caps, enabled, created_at, updated_at)
			VALUES (?,?,?,?,1,?,?)
			ON CONFLICT (drive_id) DO UPDATE SET
				name=excluded.name, impl_version=excluded.impl_version,
				default_caps=excluded.default_caps, updated_at=excluded.updated_at`,
			driveID, name, implVersion, string(raw), now, now)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入驱动镜像失败: %s", driveID)
		}
		return nil
	})
}

// Create 实现 store.AccountStore。
func (s *accountStore) Create(ctx context.Context, a *model.Account) error {
	if a == nil || a.ID == "" {
		return model.E(model.CodeParamInvalid, "账号 ID 不得为空")
	}
	if err := model.ValidateAccountAlias(a.Alias); err != nil {
		return err
	}
	if a.Status == "" {
		a.Status = model.AccountNormal
	}
	if !a.Status.IsValid() {
		return model.E(model.CodeParamInvalid, "非法账号状态: %s", a.Status)
	}
	if a.ProxyMode == "" {
		a.ProxyMode = model.ProxySystem
	}
	if !a.ProxyMode.IsValid() {
		return model.E(model.CodeParamInvalid, "非法代理模式: %s", a.ProxyMode)
	}
	a.AliasLower = model.LowerASCII(a.Alias)
	now := time.Now().UnixMilli()
	if a.CreatedAt == 0 {
		a.CreatedAt = now
	}
	if a.UpdatedAt == 0 {
		a.UpdatedAt = now
	}
	if a.QuotaTotal == 0 {
		a.QuotaTotal = -1
	}
	if a.QuotaUsed == 0 {
		a.QuotaUsed = -1
	}
	if a.SecretRef == "" {
		a.SecretRef = "account:" + a.ID
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, accountInsertSQL,
			a.ID, a.DriveID, a.Alias, a.AliasLower, a.Nickname, a.AvatarURL, string(a.Status),
			a.StatusDetail, a.SecretRef, a.TokenExpiresAt, capsJSON(a.CapsOverride), a.CapsProbedAt,
			nullableStr(a.CertFingerprint), string(a.ProxyMode), a.ProxyURL, a.QuotaTotal, a.QuotaUsed,
			a.QuotaFetchedAt, a.Concurrency, boolToInt(a.Readonly), a.SortOrder, a.CreatedAt, a.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "创建账号失败: %s", a.Alias)
		}
		return nil
	})
}

// Get 实现 store.AccountStore。
func (s *accountStore) Get(ctx context.Context, id string) (*model.Account, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+accountColumns+" FROM accounts WHERE id = ? LIMIT 1", id)
	return scanAccount(row)
}

// GetByAlias 实现 store.AccountStore。
func (s *accountStore) GetByAlias(ctx context.Context, alias string) (*model.Account, error) {
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+accountColumns+" FROM accounts WHERE alias_lower = ? LIMIT 1",
		model.LowerASCII(alias))
	return scanAccount(row)
}

// List 实现 store.AccountStore。
func (s *accountStore) List(ctx context.Context) ([]model.Account, error) {
	rows, err := s.db.read.QueryContext(ctx,
		"SELECT "+accountColumns+" FROM accounts ORDER BY sort_order ASC, created_at ASC")
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列出账号失败")
	}
	defer func() { _ = rows.Close() }()
	out := make([]model.Account, 0, 8)
	for rows.Next() {
		a, scanErr := scanAccount(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历账号失败")
	}
	return out, nil
}

// UpdateStatus 实现 store.AccountStore。
func (s *accountStore) UpdateStatus(ctx context.Context, id string, status model.AccountStatus, detail string) error {
	if !status.IsValid() {
		return model.E(model.CodeParamInvalid, "非法账号状态: %s", status)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE accounts SET status = ?, status_detail = ?, updated_at = ? WHERE id = ?",
			string(status), detail, time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新账号状态失败: %s", id)
		}
		return nil
	})
}

// UpdateCaps 实现 store.AccountStore。
func (s *accountStore) UpdateCaps(ctx context.Context, id string, caps *model.Capability, probedAt int64) error {
	raw, err := json.Marshal(caps)
	if err != nil {
		return model.Wrap(model.CodeParamInvalid, err, "序列化能力快照失败")
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE accounts SET caps_override = ?, caps_probed_at = ?, updated_at = ? WHERE id = ?",
			string(raw), probedAt, time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新账号能力失败: %s", id)
		}
		return nil
	})
}

// UpdateQuota 实现 store.AccountStore。
func (s *accountStore) UpdateQuota(ctx context.Context, id string, q model.Quota) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE accounts SET quota_total = ?, quota_used = ?, quota_fetched_at = ?, updated_at = ?
			 WHERE id = ?`,
			q.Total, q.Used, q.FetchedAt, time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新账号配额失败: %s", id)
		}
		return nil
	})
}

// UpdateAlias 实现 store.AccountStore（改名的持久化落点；昵称一并跟随别名）。
func (s *accountStore) UpdateAlias(ctx context.Context, id, alias string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE accounts SET alias = ?, nickname = ?, updated_at = ? WHERE id = ?",
			alias, alias, time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新账号别名失败: %s", id)
		}
		return nil
	})
}

// Delete 实现 store.AccountStore（级联删除 nodes / sync_roots / cache_entries / transfer_tasks / mounts）。
func (s *accountStore) Delete(ctx context.Context, id string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM accounts WHERE id = ?", id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除账号失败: %s", id)
		}
		return nil
	})
}

// scanAccount 按 accountColumns 的顺序读出一行。
func scanAccount(sc rowScanner) (*model.Account, error) {
	var (
		a         model.Account
		capsRaw   sql.NullString
		certFP    sql.NullString
		status    string
		proxyMode string
		readonly  int
	)
	err := sc.Scan(
		&a.ID, &a.DriveID, &a.Alias, &a.AliasLower, &a.Nickname, &a.AvatarURL, &status, &a.StatusDetail,
		&a.SecretRef, &a.TokenExpiresAt, &capsRaw, &a.CapsProbedAt, &certFP, &proxyMode,
		&a.ProxyURL, &a.QuotaTotal, &a.QuotaUsed, &a.QuotaFetchedAt, &a.Concurrency, &readonly,
		&a.SortOrder, &a.CreatedAt, &a.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, model.E(model.CodeStoreNotFound, "账号不存在")
		}
		return nil, model.Wrap(model.CodeStoreIO, err, "读取账号失败")
	}
	a.Status = model.AccountStatus(status)
	a.ProxyMode = model.ProxyMode(proxyMode)
	a.CertFingerprint = certFP.String
	a.Readonly = readonly != 0
	if capsRaw.Valid && capsRaw.String != "" {
		var caps model.Capability
		if jsonErr := json.Unmarshal([]byte(capsRaw.String), &caps); jsonErr == nil {
			a.CapsOverride = &caps
		}
		// 解析失败时降级为 nil（用驱动默认能力），不让一条脏数据把账号页打挂。
	}
	return &a, nil
}

// capsJSON 把能力快照序列化为 TEXT 列；nil → NULL。
func capsJSON(c *model.Capability) any {
	if c == nil {
		return nil
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil
	}
	return string(raw)
}

// nullableStr 把空串转成 NULL（用于 cert_fingerprint 这类可空列）。
func nullableStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// 编译期断言。
var _ store.AccountStore = (*accountStore)(nil)
