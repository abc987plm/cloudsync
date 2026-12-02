// SPDX-License-Identifier: AGPL-3.0-or-later
// confirm.go —— 危险操作确认流的签发/核验设施（P0 十九轮首次落地，M3 泛化）。
//
// 契约（openapi `ConfirmChallenge`）：危险操作首次调用不带 `confirmToken`，
// 服务端返回 **403 `SYS_CONFIRM_REQUIRED`** 且 `data` 内嵌挑战对象
// `{confirmToken, expiresAt, impact{files,bytes,sample[]}, confirmWord?, reason}`；
// 前端确认后带 `confirmToken` 重放，令牌**单次有效、10 分钟**、绑定影响面摘要；
// 影响面在此期间变化 → **409 `SYS_CONFIRM_STALE`**。
//
// 挑战作用域（`challengeEntry.Scope`）：令牌与**签发对象**绑定，
// 早期只有 `/sync-roots/{id}/direction` 一处签发，作用域就是 rootID；
// M3 起 `/files/delete` 也要签发，两者不能互相顶替（拿"切换方向"的令牌去删文件
// 必须 STALE）。因此作用域改为字符串前缀：
//
//	"root:<rootID>"            方向切换（既有点，语义与测试零变化）
//	"files:delete:trash"       批量删除（回收站）
//	"files:delete:permanent"   批量删除（永久，带确认词）
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/sync"
)

// 作用域前缀（集中定义，避免各处拼字符串拼错）。
const (
	// scopePrefixRoot 是方向切换的作用域前缀（旧 `issueChallenge` 的等价形态）。
	scopePrefixRoot = "root:"
	// scopePrefixFilesDelete 是批量删除的作用域前缀（后接 mode）。
	scopePrefixFilesDelete = "files:delete:"
	// scopePrefixCacheEvict 是 /cache/evict 的作用域前缀（后接 scope:value）。
	// 与方向切换/批量删除隔离：拿别的令牌来淘汰缓存必须 STALE。
	scopePrefixCacheEvict = "cache:evict:"
)

// challengeTTL 是确认令牌有效期（契约写死 10 分钟）。
const challengeTTL = 10 * time.Minute

// challengeSampleLimit 是 impact.sample 的抽样条数上限（契约最多 10 条；
// 方向切换的确认框只需要"含 xxx 等"的观感，取 5 条足够且更省一次查询）。
const challengeSampleLimit = 5

// permanentDeleteConfirmWord 是 `mode=permanent` 下发给用户**手输**的确认词
// （SRS FR-24：4 个汉字、无空格、前端原样展示、禁止自造文案）。
const permanentDeleteConfirmWord = "永久删除"

// challengeEntry 是一条已签发的挑战（服务端侧状态）。
//
// 令牌字符串本身是**影响面摘要**（sha256），既作 map 键也作校验依据：
// 重放时按当前影响面重算一遍，与请求带来的值不等即 STALE。
type challengeEntry struct {
	// Scope 是签发对象（令牌与"哪个端点的哪个对象"绑定，跨作用域重放 → STALE）。
	Scope string
	// ExpiresAt 是过期时刻（Unix 毫秒，直接回给前端）。
	ExpiresAt int64
}

// confirmImpact 是 `ConfirmImpact`（openapi）。
//
// 方向切换的 Bytes 恒为 0（`sync.Report` 只有条目计数）；批量删除由
// service.EstimateDelete 从驱动递归聚合出真实字节数。**不要**在这里臆造数字。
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
	// ConfirmWord 只有"永久删除"这类高危操作才下发；方向切换与回收站删除为 nil。
	ConfirmWord *string `json:"confirmWord,omitempty"`
	// Reason 是一句话人类可读说明（前端禁止自造文案，原样展示）。
	Reason string `json:"reason"`
}

// issueScopedChallenge 登记一条新挑战并返回响应体（token 由调用方按影响面算出）。
//
// 顺手懒清理过期项：客户端是常驻进程，但挑战表至多几条，遍历成本可忽略；
// 刻意**不**起后台 goroutine（那会引入自己的生命周期问题）。
func (s *Server) issueScopedChallenge(scope, token string, impact confirmImpact,
	reason string, word *string) confirmChallenge {

	now := time.Now()
	entry := challengeEntry{Scope: scope, ExpiresAt: now.Add(challengeTTL).UnixMilli()}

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
		ConfirmWord:  word,
		Reason:       reason,
	}
}

// consumeScopedChallenge 校验并**消费**令牌（单次有效）。
//
// currentToken 是调用方按"当前"影响面重算出的摘要：与请求带来的 token 不等
// 即说明确认期间文件被增删（或方向/策略/目标集合变了），必须 STALE 让前端重来。
// 无论校验成败，令牌都从表里摘除——危险操作的重放一律要求重新确认。
func (s *Server) consumeScopedChallenge(scope, token, currentToken string) error {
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
	if entry.Scope != scope {
		return model.E(model.CodeSysConfirmStale, "确认令牌与目标不匹配，请重新获取影响面")
	}
	if currentToken != token {
		return model.E(model.CodeSysConfirmStale, "影响面已变化（期间文件被增删），请重新获取")
	}
	return nil
}

// issueChallenge 是方向切换的薄包装（作用域 = "root:"+rootID，确认词恒为 nil）。
//
// 保留旧签名是为了让 `/sync-roots/{id}/direction` 的行为与既有测试**零变化**：
// 那条端点的语义、令牌、错误码都由这里透传，只有内部多了 6 个字节的前缀。
func (s *Server) issueChallenge(rootID, token string, impact confirmImpact, reason string) confirmChallenge {
	return s.issueScopedChallenge(scopePrefixRoot+rootID, token, impact, reason, nil)
}

// consumeChallenge 是方向切换的薄包装（见 issueChallenge）。
func (s *Server) consumeChallenge(rootID, token, currentToken string) error {
	return s.consumeScopedChallenge(scopePrefixRoot+rootID, token, currentToken)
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

// deleteTokenOf 计算批量删除的影响面摘要令牌。
//
// 为什么必须把**路径集摘要**算进来：只放 files/bytes 的话，"两组完全不同的路径
// 恰好同样多、同样大"会得到同一个 token —— 用户确认了 A 集合，客户端却可以拿
// 这个 token 去删 B 集合。路径集摘要来自 `service.SortedPathDigest`（排序后拼接），
// 保证"同一集合、不同提交顺序"仍然得到同一个 token（否则确认流会被无谓地打断）。
//
// 还要把 `imp.ExpandedDigest`（展开后**完整条目集合**的摘要）拼进来：提交的
// 顶层路径集相同并不等于要删的内容相同。典型绕过是"等量替换"——确认后删掉
// 1 个 1 字节文件、再从别处复制进 1 个 1 字节文件，files/bytes 都没变，用户看到
// 的 sample（5 条）却可能整批被换掉。绑定展开集摘要后，这种情况一律 STALE。
// Incomplete=true 时摘要覆盖的是部分集合，仍然有效（集合一变就失效，方向 fail-safe）。
//
// mode 也进摘要：trash 的令牌不能用来执行 permanent（影响的后果不同）。
func deleteTokenOf(mode string, pathsDigest string, imp *service.DeleteImpact) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|%d|%t|%s",
		mode, pathsDigest, imp.Files, imp.Bytes, imp.Incomplete, imp.ExpandedDigest)
	return hex.EncodeToString(h.Sum(nil))[:32]
}
