// SPDX-License-Identifier: AGPL-3.0-or-later
// protocolevent.go —— 双协议切换审计（T-37，FR-1B「切换审计：时间、原因码」）。
//
// 每一次协议迁移（含接入时的首次握手落定）写一行 protocol_events，
// 由 alist189dual 的 service 适配层落库（store 单写者）；审计行只含
// 协议标识与原因码，绝不含凭证内容（FR-17 脱敏边界）。
package model

import "time"

// ProtocolID 已在 capability.go 定义（Proto189PC / Proto189）。

// ProtocolEventReason 是协议迁移原因码（selector.go 的迁移决策依据）。
type ProtocolEventReason string

// 原因码枚举（SDD §5.3.4（3）状态机全部迁移边）。
const (
	// ReasonProtocolInit 接入时的首次握手落定（auto=true）。
	ReasonProtocolInit ProtocolEventReason = "init"
	// ReasonParseFailLimit 连续 N 次解析失败（默认 3 次）→ 自动降级。
	ReasonParseFailLimit ProtocolEventReason = "parse_fail_limit"
	// ReasonFailureRateHour 1h 窗口失败率超阈值（默认 50%）→ 自动降级。
	ReasonFailureRateHour ProtocolEventReason = "failure_rate_hour"
	// ReasonUserLocked 用户手动锁定协议（锁定/解锁动作本身）。
	ReasonUserLocked ProtocolEventReason = "user_locked"
	// ReasonUpgradeRetryOK 24h 静默重试成功 → 自动恢复增强模式。
	ReasonUpgradeRetryOK ProtocolEventReason = "upgrade_retry_ok"
	// ReasonManualUpgrade 用户点「重试增强模式」→ 手动恢复。
	ReasonManualUpgrade ProtocolEventReason = "manual_upgrade"
)

// IsValid 判断原因码是否已登记（审计行禁止未登记原因）。
func (r ProtocolEventReason) IsValid() bool {
	switch r {
	case ReasonProtocolInit, ReasonParseFailLimit, ReasonFailureRateHour,
		ReasonUserLocked, ReasonUpgradeRetryOK, ReasonManualUpgrade:
		return true
	}
	return false
}

// ProtocolEvent 是一次协议迁移的审计行（protocol_events 表）。
type ProtocolEvent struct {
	// ID 是自增主键（Append 后回填）。
	ID int64 `json:"id"`
	// AccountID 是账号 ID（降级不改变它——审计行的意义就是证明这一点）。
	AccountID string `json:"accountId"`
	// At 是迁移时刻（Unix ms）。
	At int64 `json:"at"`
	// FromProtocol 是迁移前协议（首次落定为空串）。
	FromProtocol ProtocolID `json:"fromProtocol,omitempty"`
	// ToProtocol 是迁移后协议。
	ToProtocol ProtocolID `json:"toProtocol"`
	// ReasonCode 是迁移原因（ProtocolEventReason 枚举）。
	ReasonCode ProtocolEventReason `json:"reasonCode"`
	// Auto 为 true 表示自动切换（用户锁定时不自动切换）。
	Auto bool `json:"auto"`
}

// NewProtocolEvent 构造审计行并填默认 At（当前时刻）。
func NewProtocolEvent(accountID string, from, to ProtocolID, reason ProtocolEventReason, auto bool, now time.Time) *ProtocolEvent {
	if r := now; r.IsZero() {
		r = time.Now()
	}
	return &ProtocolEvent{
		AccountID:    accountID,
		At:           now.UnixMilli(),
		FromProtocol: from,
		ToProtocol:   to,
		ReasonCode:   reason,
		Auto:         auto,
	}
}
