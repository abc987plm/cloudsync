// SPDX-License-Identifier: AGPL-3.0-or-later
// accountops.go：账号级的三个"加工型"运维动作（B 组 T-41）。
//
//   - QuotaForAccount：配额查询（含默认空间解析与空空间回显）
//   - ReauthorizeAccount：用已完成的授权会话替换账号凭证（含驱动缓存失效）
//   - ResetBreakers：按 driveId 重置所有账号实例的 panic 熔断器
//
// 三者都放在 service 而不是 handler：它们要碰凭证存储、驱动实例缓存与注册表，
// 这些是服务层的不变式（handler 只做参数与错误码映射）。
package service

import (
	"context"
	"strings"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// QuotaView 是配额响应的视图（model.Quota + 空间回显）。
//
// spaceId 是契约要求的回显字段：多空间账号下"这条配额属于哪个空间"必须
// 由服务端说清楚，不能让前端猜（猜错就会把家庭空间用量显示成个人空间）。
type QuotaView struct {
	model.Quota
	// SpaceID 是本次查询实际使用的空间 ID。
	SpaceID string `json:"spaceId"`
	// Defaulted 表示 SpaceID 是服务端补的默认值（调用方未指定）。
	Defaulted bool `json:"defaulted,omitempty"`
}

// 默认空间 ID（契约 §quota：单空间 = root，多空间 = personal）。
const (
	defaultSpaceSingle     = "root"
	defaultSpaceMultiFirst = "personal"
)

// QuotaForAccount 查询账号某空间的配额。
//
// spaceID 为空时按契约补默认空间：
//   - 驱动不支持多空间 → "root"；
//   - 支持多空间 → 优先 "personal"，否则取第一个可见空间。
//
// 驱动返回 model.ErrUnsupported（不支持配额）时**原样上抛**，由 API 层映射成
// 501 DRIVER_UNSUPPORTED——绝不降级为"全零配额"：那会让前端把"查不到"渲染成
// "配额 0/0"，用户会以为网盘空了。
func (s *Service) QuotaForAccount(ctx context.Context, accountID, spaceID string) (*QuotaView, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, model.E(model.CodeParamInvalid, "缺少账号 ID")
	}
	if _, err := s.opt.Store.Accounts().Get(ctx, accountID); err != nil {
		return nil, err // 404 STORE_NOT_FOUND
	}
	d, err := s.Driver(ctx, accountID)
	if err != nil {
		return nil, err
	}
	space, defaulted, err := s.resolveDefaultSpace(ctx, accountID, spaceID, d)
	if err != nil {
		return nil, err
	}
	q, err := d.Quota(ctx, space)
	if err != nil {
		return nil, err // 含 model.ErrUnsupported（API 层映射 501）
	}
	return &QuotaView{Quota: q, SpaceID: space, Defaulted: defaulted}, nil
}

// resolveDefaultSpace 解析本次查询的空间 ID（显式传入则原样返回）。
func (s *Service) resolveDefaultSpace(ctx context.Context, accountID, spaceID string,
	d driver.Driver) (string, bool, error) {

	if trimmed := strings.TrimSpace(spaceID); trimmed != "" {
		return trimmed, false, nil
	}
	if !d.Capability().SupportsMultiSpace {
		return defaultSpaceSingle, true, nil
	}
	// 多空间：从 /accounts/{id}/spaces 的数据面取（store 优先，失败降级到探测）。
	view, err := s.AccountSpaces(ctx, accountID)
	if err != nil || view == nil || len(view.Spaces) == 0 {
		// 探测失败不阻断配额查询：按契约的"多空间默认 personal"兜底。
		return defaultSpaceMultiFirst, true, nil
	}
	for i := range view.Spaces {
		if view.Spaces[i].SpaceID == defaultSpaceMultiFirst {
			return defaultSpaceMultiFirst, true, nil
		}
	}
	return view.Spaces[0].SpaceID, true, nil
}

// ReauthorizeAccount 用已完成的授权会话替换账号凭证，并重建驱动实例。
//
// 安全边界（不要顺手放宽）：
//  1. 会话必须属于**该账号的驱动**（session.driveID == account.driveID）；
//     否则等于允许"用 A 账号的授权结果覆盖 B 账号"——跨账号凭证替换。
//  2. 会话带别名时，别名也必须与该账号一致（同驱动下两个账号的会话靠它区分）。
//  3. 会话必须是已完成授权（status=authorized），未完成 → 401 AUTH_INVALID_GRANT。
//  4. 会话**单次有效**：成功替换后立刻销毁，重放同一个 sessionId 会 401。
//
// 驱动缓存失效（最容易漏的一步）：旧实例里握着旧 cookie/旧连接池，不丢弃的话
// 它还会继续用过期凭证跑传输，用户会看到"重新授权成功了但同步还在报 401"。
// 这里走与 UpdateAccount 相同的顺序：先用新凭证建新实例（建失败则旧实例不动，
// 不影响现有同步），成功后再 drop + 替换。
func (s *Service) ReauthorizeAccount(ctx context.Context, accountID, authSessionID string) (*AccountDTO, error) {
	accountID = strings.TrimSpace(accountID)
	authSessionID = strings.TrimSpace(authSessionID)
	if authSessionID == "" {
		return nil, model.E(model.CodeParamInvalid, "缺少 authSessionId")
	}
	acc, err := s.opt.Store.Accounts().Get(ctx, accountID)
	if err != nil {
		return nil, err // 404
	}
	// 驱动归属 + 授权完成态校验（authSessionForAccount 内已判：不存在 → 404
	// CLOUD_NOT_FOUND；未授权 → 401 AUTH_INVALID_GRANT；驱动不符 → 400）。
	st, err := s.authSessionForAccount(authSessionID, acc.DriveID)
	if err != nil {
		return nil, err
	}
	if st.alias != "" && st.alias != acc.Alias {
		return nil, model.E(model.CodeAuthInvalidGrant,
			"授权会话属于别名 %q，不能用于账号 %q（跨账号凭证替换已被拒绝）", st.alias, acc.Alias)
	}

	// 凭证合并：会话凭证覆盖旧凭证（旧值里可能有会话不带的字段，保留）。
	creds := mergeMap(s.opt.Secrets.Get(accountID), st.credentials)
	settings, _ := s.loadSettings(ctx, acc)
	settings = mergeMap(settings, st.settings)
	cfg := model.AccountConfig{
		AccountID:       acc.ID,
		DriveID:         acc.DriveID,
		Alias:           acc.Alias,
		Settings:        settings,
		Credentials:     creds,
		CapsOverride:    acc.CapsOverride,
		Spaces:          nil,
		Readonly:        acc.Readonly,
		CertFingerprint: acc.CertFingerprint,
	}
	d, err := s.reg.New(ctx, cfg)
	if err != nil {
		// 新凭证不可用（过期/被拒）：旧实例与旧凭证一律不动，用户可重新授权。
		return nil, err
	}
	if err := s.saveSettings(ctx, accountID, settings); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := s.opt.Secrets.Put(accountID, creds); err != nil {
		_ = d.Close()
		return nil, err
	}
	// 缓存失效：先换新实例，再释放旧实例（顺序保证任何时刻都有一个可用实例）。
	old := s.swapDriver(accountID, d)
	if old != nil {
		_ = old.Close()
	}
	// 恢复态：重新授权成功即清掉 need_reauth 之类的状态面。
	if err := s.opt.Store.Accounts().UpdateStatus(ctx, accountID, model.AccountNormal, ""); err != nil {
		return nil, err
	}
	// 会话单次有效：成功后才销毁（失败让用户能带着同一会话重试）。
	s.consumeAuthSession(authSessionID)
	return s.GetAccount(ctx, accountID)
}

// swapDriver 原子替换账号的驱动实例，返回被替换下来的旧实例（可能 nil）。
func (s *Service) swapDriver(accountID string, d driver.Driver) driver.Driver {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.drivers[accountID]
	if d == nil {
		delete(s.drivers, accountID)
	} else {
		s.drivers[accountID] = d
	}
	return old
}

// BreakerResetResult 是 `POST /drivers/{driveId}/reset-breaker` 的结果。
type BreakerResetResult struct {
	DriveID string `json:"driveId"`
	// Reset 是本次被重置的实例数（0 = 该驱动当前没有已实例化的账号）。
	Reset int `json:"reset"`
	// PanicCount 是被重置实例累计的连击数（重置前读数，用于"确实清掉了 N 次"）。
	PanicCount int `json:"panicCount"`
	// BreakerState 是重置后的状态（恒 closed，除非实例不受 Guard 保护）。
	BreakerState string `json:"breakerState"`
}

// ResetBreakers 按 driveId 重置所有账号实例的熔断器。
//
// 语义澄清（与契约里"某个驱动的熔断"对齐）：熔断器是**per 驱动实例**的
// （`driver.Guard` 在未注入 Breaker 时自己 New 一个），实例按账号缓存在
// s.drivers 里。所以"重置 driveId 的熔断"只能是"遍历所有该 driveId 的
// 缓存实例逐个重置"，不存在一个可以一键清零的全局开关。
//
// 归属判定用**账号行里的 drive_id**（落库事实），不用驱动自报的
// `Meta().ID`：驱动把 ID 报成注册名以外的值（适配层复用同一个实现类、
// 变体驱动共用 Meta）时，按 Meta 过滤会静默漏掉实例——"点了重置但没生效"
// 是最难排查的一类故障。
//
// 返回 Reset=0 是正常结果（该驱动在目录里存在但当前没有任何已实例化账号），
// 不是错误：用户点"清除熔断"时最可能遇到的就是这个状态。
func (s *Service) ResetBreakers(ctx context.Context, driveID string) BreakerResetResult {
	res := BreakerResetResult{DriveID: driveID, BreakerState: "closed"}
	if driveID == "" {
		return res
	}
	// 先在锁内拍一份快照，出锁再做库读与重置（重置会调 Close 之类，不能持锁）。
	s.mu.Lock()
	insts := make(map[string]driver.Driver, len(s.drivers))
	for id, d := range s.drivers {
		insts[id] = d
	}
	s.mu.Unlock()

	for accountID, d := range insts {
		if d == nil {
			continue
		}
		acc, err := s.opt.Store.Accounts().Get(ctx, accountID)
		if err != nil {
			// 账号行已不在（刚被删除）：实例是残留，重置它没有意义。
			continue
		}
		if acc.DriveID != driveID {
			continue
		}
		streak, ok := driver.ResetBreaker(d)
		if !ok {
			continue // 非 Guard 包装（理论上不会发生），不计入
		}
		res.Reset++
		res.PanicCount += streak
		// 重置后的状态是**读出来**的，不是"我猜它应该是 closed"：
		// 万一某天 Reset 只清连击不清到期时刻，这里会如实暴露。
		if st, _, okState := driver.BreakerState(d); okState {
			res.BreakerState = st
		}
	}
	return res
}
