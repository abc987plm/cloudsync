// SPDX-License-Identifier: AGPL-3.0-or-later
// confirm.go —— 危险操作确认流的签发/核验设施（P0 十九轮首次落地）。
//
// 契约（openapi `ConfirmChallenge`）：危险操作首次调用不带 `confirmToken`，
// 服务端返回 **403 `SYS_CONFIRM_REQUIRED`** 且 `data` 内嵌挑战对象
// `{confirmToken, expiresAt, impact{files,bytes,sample[]}, confirmWord?, reason}`；
// 前端确认后带 `confirmToken` 重放，令牌**单次有效、10 分钟**、绑定影响面摘要；
// 影响面在此期间变化 → **409 `SYS_CONFIRM_STALE`**。
//
// 此前这条流的"验证侧"已存在（`sync.PlanBatch` + `ProcessPendingDeletes` 会核
// token），但**没有任何端点签发过挑战**——`/sync-roots/{id}/direction` 是第一处。
// 后续 `/files/delete`、`/cache/evict` 照抄本文件即可（差异只在"影响面怎么算"
// 与"确认词要不要"）。
//
// 存储是**纯内存**的：客户端是本地单进程，进程重启 = 所有未确认操作作废，
// 这正是危险操作该有的语义（不需要持久化，也不该持久化）。
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/sync"
)

// challengeTTL 是确认令牌有效期（契约写死 10 分钟）。
const challengeTTL = 10 * time.Minute

// challengeSampleLimit 是 impact.sample 的抽样条数上限（契约最多 10 条；
// 方向切换的确认框只需要"含 xxx 等"的观感，取 5 条足够且更省一次查询）。
const challengeSampleLimit = 5

// challengeEntry 是一条已签发的挑战（服务端侧状态）。
//
// 令牌字符串本身是**影响面摘要**（sha256），既作 map 键也作校验依据：
// 重放时按当前影响面重算一遍，与请求带来的值不等即 STALE。
type challengeEntry struct {
	// RootID 是签发对象（令牌与同步盘绑定，跨盘重放 → STALE）。
	RootID string
	// ExpiresAt 是过期时刻（Unix 毫秒，直接回给前端）。
	ExpiresAt int64
}

// confirmImpact 是 `ConfirmImpact`（openapi）。
//
// Bytes 恒为 0：`sync.Report` 只有条目计数、`SyncStateRow` 也没有 size 字段，
// 真实字节聚合已由架构师在契约里标为 M3。**不要**在这里臆造数字，也不要为此
// 改动 sync.Report / 加 store 方法。
type confirmImpact struct {
	Files  int64    `json:"files"`
	Bytes  int64    `json:"bytes"`
	Sample []string `json:"sample"`
}

// confirmChallenge 是 `ConfirmChallenge`（openapi）的响应体。
type confirmChallenge struct {
	ConfirmToken string        `json:"confirmToken"`
	ExpiresAt    int64         `json:"expiresAt"`
	Impact       confirmImpact `json:"impact"`
	// ConfirmWord 只有"永久删除/清理缓存"这类高危操作才下发；方向切换为 nil。
	ConfirmWord *string `json:"confirmWord,omitempty"`
	// Reason 是一句话人类可读说明（前端禁止自造文案，原样展示）。
	Reason string `json:"reason"`
}

// issueChallenge 登记一条新挑战并返回响应体（token 由调用方按影响面算出）。
//
// 顺手懒清理过期项：客户端是常驻进程，但挑战表至多几条，遍历成本可忽略；
// 刻意**不**起后台 goroutine（那会引入自己的生命周期问题）。
func (s *Server) issueChallenge(rootID, token string, impact confirmImpact, reason string) confirmChallenge {
	now := time.Now()
	entry := challengeEntry{RootID: rootID, ExpiresAt: now.Add(challengeTTL).UnixMilli()}

	s.chMu.Lock()
	if s.challenges == nil {
		s.challenges = make(map[string]challengeEntry)
	}
	for tk, e := range s.challenges {
		if e.ExpiresAt <= now.UnixMilli() {
			delete(s.challenges, tk)
		}
	}
	s.challenges[token] = entry
	s.chMu.Unlock()

	return confirmChallenge{
		ConfirmToken: token,
		ExpiresAt:    entry.ExpiresAt,
		Impact:       impact,
		Reason:       reason,
	}
}

// consumeChallenge 校验并**消费**令牌（单次有效）。
//
// currentToken 是调用方按"当前"影响面重算出的摘要：与请求带来的 token 不等
// 即说明确认期间文件被增删（或方向/策略变了），必须 STALE 让前端重来。
// 无论校验成败，令牌都从表里摘除——危险操作的重放一律要求重新确认。
func (s *Server) consumeChallenge(rootID, token, currentToken string) error {
	s.chMu.Lock()
	entry, ok := s.challenges[token]
	if ok {
		delete(s.challenges, token)
	}
	s.chMu.Unlock()

	if !ok {
		return model.E(model.CodeSysConfirmStale, "确认令牌无效或已被使用，请重新获取影响面")
	}
	if entry.ExpiresAt <= time.Now().UnixMilli() {
		return model.E(model.CodeSysConfirmStale, "确认令牌已过期，请重新获取影响面")
	}
	if entry.RootID != rootID {
		return model.E(model.CodeSysConfirmStale, "确认令牌与目标同步盘不匹配，请重新获取影响面")
	}
	if currentToken != token {
		return model.E(model.CodeSysConfirmStale, "影响面已变化（期间文件被增删），请重新获取")
	}
	return nil
}

// directionTokenOf 计算方向切换的影响面摘要令牌（sha256 前 32 hex）。
//
// 九项拼接：id|direction|strategy|files|onlyCloud|bothDiffer|bothSame|
// pendingDelete|conflict —— 换任意一项 token 必变，从而"同影响面同 token、
// 影响面变了必变"。方向与策略也进摘要：否则拿 down_only 的令牌重放 bidir 会通过。
func directionTokenOf(rootID string, d model.Direction, st localOnlyStrategy, rep *sync.Report) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%d|%d|%d|%d|%d|%d",
		rootID, string(d), string(st),
		rep.OnlyLocal, rep.OnlyCloud, rep.BothDiffer, rep.BothSame,
		rep.PendingDelete, rep.Conflict)
	return hex.EncodeToString(h.Sum(nil))[:32]
}
