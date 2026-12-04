// SPDX-License-Identifier: AGPL-3.0-or-later
// sse_tokens.go —— SSE 一次性令牌表（M4，评审 P1-01 整改；SDD §12.3.1）。
//
// 为什么需要它：浏览器 `EventSource` 不支持自定义请求头，`GET /events` 无法带
// `X-CSD-Token`；若因此把 `/events` 整条豁免鉴权，本机任意进程都能订阅到全部
// 同步状态、文件路径与账号健康信息（等于绕过 FR-83）。故改为
// 「带头的 `POST /events/token` 签发 → query 参数携带一次性令牌建连」。
//
// 令牌规则（SDD §12.3.1 逐条，不得简化）：
//   - TTL 30 秒（只需覆盖「签发 → 建连」窗口，更长只是放大抓包可取的时间窗）；
//   - **单次使用**（EventSource 自动重连会复用旧 URL，前端必须 401 后重新签发）；
//   - 绑定 `sha256(clientIP + "|" + UserAgent)`（同机不同浏览器进程的"防误用"）；
//   - 32 字节 crypto/rand → base64url，不可猜、不含账号信息；
//   - 日志只打前 6 字符（NFR-61 脱敏：令牌等价于一次会话凭证）；
//   - 进程内 map，上限 64 条（超限淘汰最旧）。
//
// 时钟：`now func() time.Time`（不是 time.Time 字段）。过期判定必须取**当前**时刻，
// 不能在入口取一次快照贯穿全过程——webdav 缓存 nudged 过「入口时刻 vs 完成时刻」的坑。
package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

const (
	// sseTokenTTL 是一次性令牌的有效期（契约写死 30 秒）。
	sseTokenTTL = 30 * time.Second
	// sseTokenMaxEntries 是内存表上限（超限按签发顺序淘汰最旧）。
	sseTokenMaxEntries = 64
	// sseTokenEntropy 是令牌随机字节数（32 字节 = 256 位）。
	sseTokenEntropy = 32
	// sseTokenLogPrefix 是日志里允许出现的令牌前缀长度（NFR-61）。
	sseTokenLogPrefix = 6
)

// sseTokenEntry 是表里的一条已签发令牌。
//
// ExpiresAt 与 Used 都保留到条目被清理/淘汰为止：若"消费即删"，服务端就无法
// 区分「令牌不存在」与「令牌已用过」，前端拿到的 401 说明也就无从判断该重签
// 还是该查错（SDD 要求 message 能区分四类）。条目本身有 64 条上限，不会无限涨。
type sseTokenEntry struct {
	// ExpiresAt 是过期时刻。
	ExpiresAt time.Time
	// Binding 是签发时 `sha256(ip + "|" + ua)` 的十六进制串。
	Binding string
	// Used 标记"已被成功消费过"（单次使用）。
	Used bool
	// Seq 是签发顺序（淘汰最旧用）。
	Seq uint64
}

// sseTokenTable 是进程内的 SSE 令牌表（并发安全）。
type sseTokenTable struct {
	mu      sync.Mutex
	entries map[string]*sseTokenEntry
	seq     uint64
	// now 是取时刻函数（测试注入假时钟；默认 time.Now）。
	now func() time.Time
	// log 是脱敏日志出口（nil 时回落 slog.Default）。
	log *slog.Logger
}

// newSSETokenTable 构造空表。
func newSSETokenTable(log *slog.Logger) *sseTokenTable {
	if log == nil {
		log = slog.Default()
	}
	return &sseTokenTable{
		entries: make(map[string]*sseTokenEntry, sseTokenMaxEntries),
		now:     time.Now,
		log:     log,
	}
}

// sseTokenStore 惰性返回服务实例上的令牌表。
//
// 不在 New 里初始化：有测试直接 `&Server{}` 构造（见 server_test.go 的用法），
// 改动 New 的签名或依赖"构造时一定跑过某段代码"都会把它们打翻。
func (s *Server) sseTokenStore() *sseTokenTable {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	if s.sseTokens == nil {
		s.sseTokens = newSSETokenTable(s.opt.Logger)
	}
	return s.sseTokens
}

// issue 签发一条令牌，返回令牌与过期时刻（Unix 毫秒）。
//
// 顺手清理过期项与超限淘汰：表至多 64 条，遍历成本可忽略；刻意不起后台
// goroutine（那会引入自己的生命周期问题，和 confirm.go 的挑战表同口径）。
func (t *sseTokenTable) issue(ip, ua string) (string, int64) {
	raw := make([]byte, sseTokenEntropy)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand 在 Windows 上失败意味着系统级问题，无法签发；
		// 返回空串让调用方按内部错误处理，绝不退回时间戳之类的可猜值。
		t.log.Error("sse.token.rand_failed", "err", err.Error())
		return "", 0
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	now := t.now()
	expiresAt := now.Add(sseTokenTTL)

	t.mu.Lock()
	t.purgeLocked(now)
	for len(t.entries) >= sseTokenMaxEntries {
		t.evictOldestLocked()
	}
	t.seq++
	t.entries[token] = &sseTokenEntry{
		ExpiresAt: expiresAt,
		Binding:   sseBindingHash(ip, ua),
		Seq:       t.seq,
	}
	t.mu.Unlock()

	t.log.Info("sse.token.issued",
		"token", sseMaskToken(token), "expires_at_ms", expiresAt.UnixMilli())
	return token, expiresAt.UnixMilli()
}

// consume 校验并消费令牌（单次使用）。
//
// 无论成功还是失败，错误码都只有 `AUTH_SSE_TOKEN_INVALID`（契约只给了这一个），
// 但 message 必须能区分四类，否则前端/排障无法判断是"重签"还是"参数丢了"：
// 缺失 / 已过期 / 已使用 / 绑定不符。成功即置 Used，连接存续期间不再校验。
func (t *sseTokenTable) consume(token, ip, ua string) error {
	if token == "" {
		return model.E(model.CodeAuthSSETokenInvalid, "SSE 令牌缺失（缺少 streamToken 查询参数）")
	}

	t.mu.Lock()
	entry := t.entries[token]
	if entry == nil {
		t.mu.Unlock()
		t.log.Warn("sse.token.rejected", "token", sseMaskToken(token), "reason", "not_found")
		return model.E(model.CodeAuthSSETokenInvalid,
			"SSE 令牌不存在（未签发或已被淘汰），请重新 POST /events/token")
	}
	// 过期判定取当前时刻（不是入口快照）：调用点可能距离开口很久。
	now := t.now()
	if now.After(entry.ExpiresAt) {
		t.mu.Unlock()
		t.log.Warn("sse.token.rejected", "token", sseMaskToken(token), "reason", "expired")
		return model.E(model.CodeAuthSSETokenInvalid,
			"SSE 令牌已过期（TTL 30 秒），请重新 POST /events/token")
	}
	if entry.Used {
		t.mu.Unlock()
		t.log.Warn("sse.token.rejected", "token", sseMaskToken(token), "reason", "used")
		return model.E(model.CodeAuthSSETokenInvalid,
			"SSE 令牌已使用（一次性），请重新 POST /events/token")
	}
	if entry.Binding != sseBindingHash(ip, ua) {
		t.mu.Unlock()
		t.log.Warn("sse.token.rejected", "token", sseMaskToken(token), "reason", "binding")
		return model.E(model.CodeAuthSSETokenInvalid,
			"SSE 令牌与客户端绑定不符（IP 或 User-Agent 变化），请重新 POST /events/token")
	}
	entry.Used = true
	t.mu.Unlock()

	t.log.Info("sse.token.consumed", "token", sseMaskToken(token))
	return nil
}

// reset 清空整表（仅测试用）。
func (t *sseTokenTable) reset() {
	t.mu.Lock()
	t.entries = make(map[string]*sseTokenEntry, sseTokenMaxEntries)
	t.seq = 0
	t.mu.Unlock()
}

// purgeLocked 惰性清理过期条目（调用方持锁）。
func (t *sseTokenTable) purgeLocked(now time.Time) {
	for tk, e := range t.entries {
		if now.After(e.ExpiresAt) {
			delete(t.entries, tk)
		}
	}
}

// evictOldestLocked 淘汰签发最早的一条（调用方持锁；表空时空转）。
func (t *sseTokenTable) evictOldestLocked() {
	var oldestKey string
	var oldestSeq uint64
	for tk, e := range t.entries {
		if oldestKey == "" || e.Seq < oldestSeq {
			oldestKey, oldestSeq = tk, e.Seq
		}
	}
	if oldestKey != "" {
		delete(t.entries, oldestKey)
	}
}

// size 返回当前表长度（测试断言上限用）。
func (t *sseTokenTable) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

// sseBindingHash 计算 IP+UA 绑定哈希。
func sseBindingHash(ip, ua string) string {
	sum := sha256.Sum256([]byte(ip + "|" + ua))
	return hex.EncodeToString(sum[:])
}

// sseMaskToken 只保留令牌开头几个字符（NFR-61 脱敏）。
//
// 规则：正常令牌（43 字符）露前 **6** 个字符；**短于 6 字符的令牌只露一半**。
// 早前对短令牌直接 `return token + "…"`——那等于把整串写进日志。虽然真实令牌
// 恒为 32 字节 base64url（43 字符），但**拒绝日志里的令牌是客户端提供的任意串**
// （`?streamToken=abc`），长度不受服务端控制：短串会被整串落盘，长串会被当日志
// 内容放大。所以这里对"看清楚是哪张票"和"永不留全串"取交集。
func sseMaskToken(token string) string {
	if token == "" {
		return ""
	}
	n := sseTokenLogPrefix
	if len(token) <= n {
		n = len(token) / 2 // 短令牌只露一半：永远留一半没打印
	}
	if n <= 0 {
		return "…" // 单字符令牌一个字符都不露
	}
	return token[:n] + "…"
}

// clientIP 取客户端 IP（`RemoteAddr` 去端口）。
//
// **不采信 `X-Forwarded-For`**：服务只监听回环地址（FR-83），不存在可信代理；
// 采信该头等于把"绑定 IP"交给调用方随意伪造。
func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	addr := r.RemoteAddr
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.TrimSpace(addr)
	}
	return host
}
