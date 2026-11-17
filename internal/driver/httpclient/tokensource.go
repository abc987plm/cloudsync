// SPDX-License-Identifier: AGPL-3.0-or-later
// tokensource.go —— "请求前自动取/刷 token"的中间件面（T-39，增量设计 §8）。
//
// 设计要点（§8.1/§8.2）：
//   - 把「续期」与「存活判定」拆成正交概念，**共用同一把每账号锁**：
//     AccountGate（golang.org/x/sync/singleflight，key=accountID）。
//     authprobe.Loop 的探测与 TokenSource 的刷新都从同一个 gate 取锁，
//     保证同一账号同一时刻只有一次网络操作（验收② 的实现基础）；
//   - 提前刷新（Lead，默认 5min）避免"临期 token 打到一半失效"；
//   - Refresh/Persist 由调用方（驱动适配 / service）注入 —— 本层不持有
//     HTTP 客户端细节，也不落盘凭证（Persist 回调走 secret.Store，DPAPI）；
//   - 刷新失败不静默吞掉：AUTH_EXPIRED / AUTH_INVALID_GRANT 原样上抛，
//     调用方据此标记 need_reauth（验收① 的"失效→重取"回路）。
package httpclient

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"golang.org/x/sync/singleflight"
)

// DefaultTokenLead 是默认提前刷新时长（对齐 model.DefaultCredentialRefreshLead）。
const DefaultTokenLead = 5 * time.Minute

// AccountGate 是每账号的 singleflight 闸门（探测与刷新共用，§8.2）。
//
// 两层语义：
//  1. singleflight（按完整 key 去重）：并发 20 次探测/刷新，底层 HTTP 只发 1 次
//     （共享结果语义 —— 后到者直接拿先到者的结果与错误，验收② 的实现基础）；
//  2. per-account 互斥（按 key 冒号后的账号段串行）：探测（probe:acc）与刷新
//     （token:acc）key 不同、不应共享结果，但同一账号同一时刻只允许一次网络
//     操作 —— 互斥层保证两者串行，不破坏 FR-17 的串行化约束。
type AccountGate struct {
	g   singleflight.Group
	mus sync.Map // accountID -> *sync.Mutex
}

// NewAccountGate 构造闸门。
func NewAccountGate() *AccountGate { return &AccountGate{} }

// accountMu 返回 key 对应账号的互斥锁（key 约定形如 "op:accountID"）。
func (g *AccountGate) accountMu(key string) *sync.Mutex {
	id := key
	if i := strings.IndexByte(key, ':'); i >= 0 {
		id = key[i+1:]
	}
	m, _ := g.mus.LoadOrStore(id, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// Do 在 key 上执行 fn；同 key 并发调用共享第一次的结果（fn 只执行一次），
// 同账号的不同操作（探测/刷新）经账号互斥锁串行。
// shared 返回本次结果是否来自共享（测试断言用）。
//
// 重入约束：fn 内禁止对同一账号再次 Do（互斥锁不可重入，会死锁）。
// 现有 AuthProbe 实现（alistadapter/mock）均直接用注入的 httpclient，
// 不回调 TokenSource，满足该约束。
func (g *AccountGate) Do(key string, fn func() (any, error)) (v any, err error, shared bool) {
	mu := g.accountMu(key)
	return g.g.Do(key, func() (any, error) {
		mu.Lock()
		defer mu.Unlock()
		return fn()
	})
}

// tokenSource 是 TokenSource 的默认实现。
type tokenSource struct {
	mu        sync.RWMutex
	token     string
	expiresAt time.Time
	cfg       TokenConfig
	gate      *AccountGate
	accountID string
}

// TokenConfig 是 TokenSource 的构造参数。
type TokenConfig struct {
	// AccountID 是闸门 key（同一账号的探测与刷新必须共用 gate）。
	AccountID string
	// Initial 是当前持有的令牌（可能为空 = 尚未取得）。
	Initial string
	// ExpiresAt 是 Initial 的过期时刻；零值 = 未知（每次 Token 都会尝试刷新，
	// 由 Refresh 的实现决定是否真的发请求）。
	ExpiresAt time.Time
	// Lead 是提前刷新窗口；0 用 DefaultTokenLead。
	Lead time.Duration
	// Refresh 执行一次刷新（HTTP 细节由驱动提供）；入参是当前令牌。
	// 返回新令牌与新过期时刻。
	Refresh func(ctx context.Context, current string) (token string, expiresAt time.Time, err error)
	// Persist 在刷新成功后落盘（secret.Store / DB），可 nil（纯内存场景）。
	Persist func(ctx context.Context, token string, expiresAt time.Time) error
	// Clock 可注入时钟（测试用）；nil = time.Now。
	Clock func() time.Time
}

// TokenSource 是"请求前自动取/刷 token"的中间件面。
type TokenSource interface {
	// Token 返回当前有效令牌；临期自动刷新（singleflight 共享）。
	Token(ctx context.Context) (string, error)
	// Invalidate 主动作废缓存令牌（探测判定 expired 后由调用方触发，
	// 下一次 Token 必然走刷新路径）。
	Invalidate()
}

// NewTokenSource 构造令牌源。gate 为 nil 时内部新建（单账号场景）。
func NewTokenSource(cfg TokenConfig, gate *AccountGate) TokenSource {
	if gate == nil {
		gate = NewAccountGate()
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return &tokenSource{
		cfg:       cfg,
		gate:      gate,
		accountID: cfg.AccountID,
		token:     cfg.Initial,
		expiresAt: cfg.ExpiresAt,
	}
}

// Token 实现 TokenSource。
func (t *tokenSource) Token(ctx context.Context) (string, error) {
	// 快路径：持锁读，令牌仍有效直接返回（零网络）。
	t.mu.RLock()
	tok, exp, lead := t.token, t.expiresAt, t.lead()
	t.mu.RUnlock()
	if tok != "" && t.validAt(exp, lead) {
		return tok, nil
	}
	// 慢路径：singleflight —— 同账号并发调用共享一次刷新。
	v, err, _ := t.gate.Do("token:"+t.accountID, func() (any, error) {
		return t.refreshLocked(ctx)
	})
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

// Invalidate 实现 TokenSource。
func (t *tokenSource) Invalidate() {
	t.mu.Lock()
	t.expiresAt = time.Time{} // 置零 → 下次 Token 走刷新
	t.mu.Unlock()
}

// refreshLocked 在 singleflight 回调内执行真正的刷新（自身再双检，防边界竞态）。
func (t *tokenSource) refreshLocked(ctx context.Context) (string, error) {
	t.mu.Lock()
	tok, exp := t.token, t.expiresAt
	t.mu.Unlock()
	lead := t.lead()
	if tok != "" && t.validAt(exp, lead) {
		return tok, nil // 双检：别的调用者刚刷完
	}
	if t.cfg.Refresh == nil {
		return "", model.E(model.CodeSysInvalidState, "TokenSource 未配置 Refresh 动作")
	}
	newTok, newExp, err := t.cfg.Refresh(ctx, tok)
	if err != nil {
		// 刷新失败原样上抛（AUTH_* 由调用方分类）；作废缓存避免下次拿到旧值。
		t.Invalidate()
		return "", err
	}
	if newTok == "" {
		return "", model.E(model.CodeAuthFailed, "刷新返回了空令牌")
	}
	t.mu.Lock()
	t.token = newTok
	t.expiresAt = newExp
	t.mu.Unlock()
	if t.cfg.Persist != nil {
		if perr := t.cfg.Persist(ctx, newTok, newExp); perr != nil {
			// 落盘失败不吞令牌：本次请求仍可用（内存有效），但重启后会丢。
			return newTok, model.Wrap(model.CodeStoreIO, perr, "令牌刷新成功但落盘失败")
		}
	}
	return newTok, nil
}

// validAt 判断令牌在"提前 lead 窗口"约束下是否仍可用。
func (t *tokenSource) validAt(exp time.Time, lead time.Duration) bool {
	if exp.IsZero() {
		return false // 过期时刻未知 = 不可信，走刷新
	}
	return t.cfg.Clock().Before(exp.Add(-lead))
}

// lead 返回有效提前量。
func (t *tokenSource) lead() time.Duration {
	if t.cfg.Lead > 0 {
		return t.cfg.Lead
	}
	return DefaultTokenLead
}
