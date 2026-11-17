package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// accountColumns 是 accounts 表的投影列。
const accountColumns = `id, drive_id, alias, alias_lower, nickname, avatar_url, status, status_detail,
	secret_ref, token_expires_at, caps_override, caps_probed_at, cert_fingerprint, proxy_mode,
	proxy_url, quota_total, quota_used, quota_fetched_at, concurrency, readonly, sort_order,
	created_at, updated_at,
	cred_kind, probe_interval_sec, probe_fail_streak, net_fail_streak,
	last_probe_at, last_probe_ok_at, captcha_challenges_1h, captcha_window_start_at, membership_tier,
	protocol, protocol_locked`

// accountProbeColumns 是探测记账列（UpdateProbeState 动态拼 SET 用，不含 updated_at）。
const (
	accountColCredKind       = "cred_kind"
	accountColProbeInterval  = "probe_interval_sec"
	accountColProbeFail      = "probe_fail_streak"
	accountColNetFail        = "net_fail_streak"
	accountColLastProbe      = "last_probe_at"
	accountColLastProbeOK    = "last_probe_ok_at"
	accountColCaptchaCount   = "captcha_challenges_1h"
	accountColCaptchaWindow  = "captcha_window_start_at"
	accountColMembershipTier = "membership_tier"
	accountColProtocol       = "protocol"
	accountColProtocolLocked = "protocol_locked"
)

// accountInsertSQL 用占位符生成器拼装，避免手写 "?" 时数错（列数与占位符数必须严格相等）。
var accountInsertSQL = `INSERT INTO accounts (` + accountColumns + `) VALUES (` + placeholders(34) + `)`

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
	if a.CredKind == "" {
		a.CredKind = model.CredRefreshToken
	}
	if a.MembershipTier == "" {
		a.MembershipTier = "unknown" // 列 NOT NULL DEFAULT 'unknown'
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, accountInsertSQL,
			a.ID, a.DriveID, a.Alias, a.AliasLower, a.Nickname, a.AvatarURL, string(a.Status),
			a.StatusDetail, a.SecretRef, a.TokenExpiresAt, capsJSON(a.CapsOverride), a.CapsProbedAt,
			nullableStr(a.CertFingerprint), string(a.ProxyMode), a.ProxyURL, a.QuotaTotal, a.QuotaUsed,
			a.QuotaFetchedAt, a.Concurrency, boolToInt(a.Readonly), a.SortOrder, a.CreatedAt, a.UpdatedAt,
			string(a.CredKind), a.ProbeIntervalSec, a.ProbeFailStreak, a.NetFailStreak,
			a.LastProbeAt, a.LastProbeOKAt, a.CaptchaChallenges1h, a.CaptchaWindowStartAt,
			a.MembershipTier,
			string(a.Protocol), boolInt(a.ProtocolLocked))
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
		a              model.Account
		capsRaw        sql.NullString
		certFP         sql.NullString
		status         string
		proxyMode      string
		readonly       int
		credKind       string
		member         sql.NullString
		protocol       string
		protocolLocked int
	)
	err := sc.Scan(
		&a.ID, &a.DriveID, &a.Alias, &a.AliasLower, &a.Nickname, &a.AvatarURL, &status, &a.StatusDetail,
		&a.SecretRef, &a.TokenExpiresAt, &capsRaw, &a.CapsProbedAt, &certFP, &proxyMode,
		&a.ProxyURL, &a.QuotaTotal, &a.QuotaUsed, &a.QuotaFetchedAt, &a.Concurrency, &readonly,
		&a.SortOrder, &a.CreatedAt, &a.UpdatedAt,
		&credKind, &a.ProbeIntervalSec, &a.ProbeFailStreak, &a.NetFailStreak,
		&a.LastProbeAt, &a.LastProbeOKAt, &a.CaptchaChallenges1h, &a.CaptchaWindowStartAt, &member,
		&protocol, &protocolLocked,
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
	a.CredKind = model.CredentialKind(credKind)
	a.MembershipTier = member.String
	a.Protocol = model.ProtocolID(protocol)
	a.ProtocolLocked = protocolLocked != 0
	if capsRaw.Valid && capsRaw.String != "" {
		var caps model.Capability
		if jsonErr := json.Unmarshal([]byte(capsRaw.String), &caps); jsonErr == nil {
			a.CapsOverride = &caps
		}
		// 解析失败时降级为 nil（用驱动默认能力），不让一条脏数据把账号页打挂。
	}
	return &a, nil
}

// UpdateProbeState 实现 store.AccountStore（探测记账列的部分更新）。
//
// SET 子句按调用方显式赋值的列动态拼装：nil 指针 = 不写该列。
// 动态拼装的值全部走占位符（无字符串注入面）；列名来自本文件常量白名单。
func (s *accountStore) UpdateProbeState(ctx context.Context, id string, p store.ProbeStateUpdate) error {
	sets := []string{}
	args := []any{}
	add := func(col string, v any) {
		sets = append(sets, col+" = ?")
		args = append(args, v)
	}
	if p.Status != nil {
		add("status", string(*p.Status))
	}
	if p.Detail != nil {
		add("status_detail", *p.Detail)
	}
	if p.CredKind != nil {
		add(accountColCredKind, string(*p.CredKind))
	}
	if p.ProbeIntervalSec != nil {
		add(accountColProbeInterval, *p.ProbeIntervalSec)
	}
	if p.ProbeFailStreak != nil {
		add(accountColProbeFail, *p.ProbeFailStreak)
	}
	if p.NetFailStreak != nil {
		add(accountColNetFail, *p.NetFailStreak)
	}
	if p.LastProbeAt != nil {
		add(accountColLastProbe, *p.LastProbeAt)
	}
	if p.LastProbeOKAt != nil {
		add(accountColLastProbeOK, *p.LastProbeOKAt)
	}
	if p.CaptchaChallenges1h != nil {
		add(accountColCaptchaCount, *p.CaptchaChallenges1h)
	}
	if p.CaptchaWindowStartAt != nil {
		add(accountColCaptchaWindow, *p.CaptchaWindowStartAt)
	}
	if p.MembershipTier != nil {
		tier := *p.MembershipTier // 列 NOT NULL：空串收敛为 'unknown'，不落 NULL
		if tier == "" {
			tier = "unknown"
		}
		add(accountColMembershipTier, tier)
	}
	if len(sets) == 0 {
		return nil // 空更新：语义成功，不做无谓写放大
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, time.Now().UnixMilli(), id)
	q := "UPDATE accounts SET " + strings.Join(sets, ", ") + " WHERE id = ?"
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新探测记账失败: %s", id)
		}
		return nil
	})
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

// UpdateProtocol 实现 store.AccountStore（T-37 双协议降级：只改 protocol 与锁定位）。
func (s *accountStore) UpdateProtocol(ctx context.Context, id string, protocol model.ProtocolID, locked bool) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE accounts SET `+accountColProtocol+` = ?, `+accountColProtocolLocked+` = ?, updated_at = ? WHERE id = ?`,
			string(protocol), boolInt(locked), time.Now().UnixMilli(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新账号协议失败: %s", id)
		}
		return nil
	})
}
