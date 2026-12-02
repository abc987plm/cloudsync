// SPDX-License-Identifier: AGPL-3.0-or-later
// pinstate.go —— pin 状态双路径的公共抽象（M3 T-21，SDD §4.1 ④）。
//
// DB 是唯一事实源；系统侧（CfAPI 属性 / L1 稀疏位）只是快路径缓存，
// 冲突一律 DB 胜并记 WARN（由 pinreconcile 负责）。时间口径统一 Unix 毫秒：
// ExpireAtMs = 0 未钉 / -1 永久 / >0 到期时刻，禁止秒。
package pinstate

import (
	"context"

	"github.com/cloudsync/drive/internal/model"
)

// State 是跨路径统一的 pin 状态。
type State struct {
	Pinned     bool
	Permanent  bool   // true = DB 的 -1（永久钉住）
	ExpireAtMs int64  // 0=未钉住；-1=永久；>0=Unix 毫秒，禁止秒
	Source     string // "db" | "cfapi" | "reconciled"
}

// PathRef 是三路径共用的文件定位键。
type PathRef struct {
	AbsPath string // CfAPI 调用所需本地路径
	KeyHash string // cache_entries / placeholder_pin 联结键
}

// Backend 是系统侧的 pin 读写面（原生 CfAPI 与 L1 各一份实现）。
type Backend interface {
	Get(ctx context.Context, ref PathRef) (State, error)
	Set(ctx context.Context, ref PathRef, s State) error
	Clear(ctx context.Context, ref PathRef) error
}

// FromRecord 把 DB 行转成 State（nowMs 决定"已过期但未清行"的语义）。
func FromRecord(rec model.PinRecord, nowMs int64) State {
	return State{
		Pinned: rec.Pinned(nowMs), Permanent: rec.PinExpireAt == -1,
		ExpireAtMs: rec.PinExpireAt, Source: "db",
	}
}

// ToRecord 把 State 转成 DB 行（AbsPath 由调用方提供）。
func ToRecord(ref PathRef, s State, nowMs int64) model.PinRecord {
	expire := int64(0)
	switch {
	case s.Permanent || s.ExpireAtMs == -1:
		expire = -1
	case s.Pinned:
		expire = s.ExpireAtMs
	}
	return model.PinRecord{
		FilePath: ref.AbsPath, KeyHash: ref.KeyHash,
		PinExpireAt: expire, UpdatedAt: nowMs,
	}
}

// EffectiveExpire 计算状态实际应落库的到期值（0 / -1 / Unix ms）。
func EffectiveExpire(s State) int64 {
	if s.Permanent {
		return -1
	}
	if !s.Pinned {
		return 0
	}
	return s.ExpireAtMs
}
