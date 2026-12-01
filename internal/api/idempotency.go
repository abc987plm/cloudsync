// idempotency.go：批量写端点的幂等保护（M3）。
//
// 既有裁决（SDD 约 2505 行）：**缺 `Idempotency-Key` 不拒绝**，只记
// `files.idempotency.missing` 警告；带头就真的幂等。
//
// 实现是**纯内存表**（不建表、不加迁移）：
//   - 客户端是本地单进程，进程重启 = 全部作废是可接受的——重放最坏结果是
//     "再执行一次"，对 delete 得到逐条 CLOUD_NOT_FOUND、对 move/copy 得到
//     CLOUD_NOT_FOUND，**不产生数据损坏**；
//   - `challenges` 也是纯内存（危险操作本就该重新确认），两处语义一致。
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// idempotencyTTL 与 SDD §7.1 的 idempotency_keys.expires_at（24h）同口径。
const idempotencyTTL = 24 * time.Hour

// idemMaxEntries 是内存表条目上限（超出则先清过期、仍超则放弃缓存 + 警告）。
//
// 客户端若每请求一个新 key，24h 内会无限累积；这个上限是防内存泄漏的闸门，
// 不是业务限制（正常 UI 的批量操作是低频的）。
const idemMaxEntries = 4096

// idemResult 是首次成功的响应快照（data 原样回放）。
type idemResult struct {
	Status int
	Data   json.RawMessage
}

// idemEntry 是一条幂等记录。
type idemEntry struct {
	PayloadHash string
	Result      idemResult
	ExpiresAt   int64
}

// idempotencyTable 是内存幂等表（单进程；进程重启 = 全部作废，可接受）。
type idempotencyTable struct {
	mu sync.Mutex
	m  map[string]idemEntry
}

// idemKey 拼表的键：**必须带端点前缀**。
//
// 同一个 key 被前端复用在 `/files/move` 与 `/files/delete` 上时，两次请求的
// 指纹必然不同，若不区分端点就会互相判成 409 冲突（前端一行 bug 变成用户
// 看到"同一 key 用于不同请求"）。带前缀后两者互不串味。
func idemKey(endpoint, key string) string { return endpoint + "\x00" + key }

// begin 尝试进入一次幂等请求。
//
// 返回：
//   - (nil, nil)          → 首次（或已过期/未启用），调用方正常执行；
//   - (快照, nil)         → 命中且指纹相同，调用方**原样回放**，不再执行；
//   - (nil, 409 错误)     → 命中但指纹不同（同一 key 用于不同请求，属客户端缺陷）。
func (t *idempotencyTable) begin(endpoint, key, hash string) (*idemResult, error) {
	now := time.Now().UnixMilli()
	tk := idemKey(endpoint, key)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = make(map[string]idemEntry, 8)
	}
	entry, ok := t.m[tk]
	if !ok {
		return nil, nil
	}
	if entry.ExpiresAt <= now {
		delete(t.m, tk) // 过期项直接覆盖语义：下一次 commit 会写新值
		return nil, nil
	}
	if entry.PayloadHash != hash {
		return nil, model.E(model.CodeSysIdempotencyConflict,
			"同一 Idempotency-Key 被用于不同的请求（key 前缀 %s，端点 %s）", keyPrefix(key), endpoint)
	}
	snapshot := entry.Result
	return &snapshot, nil
}

// commit 写入首次**成功**的响应快照（只缓存 2xx）。
//
// 为什么只缓存 2xx：非 2xx 也缓存的话，弱网下"首次失败 → 重试"会永远拿回
// 同一个失败，客户端再也不可能成功（而失败响应本身是"未执行"或"部分执行"
// 的不可重放状态，重放它没有任何价值）。
func (t *idempotencyTable) commit(endpoint, key, hash string, status int, data json.RawMessage) {
	if status < 200 || status >= 300 {
		return
	}
	now := time.Now()
	tk := idemKey(endpoint, key)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = make(map[string]idemEntry, 8)
	}
	if len(t.m) >= idemMaxEntries {
		// 先清过期项；仍然满则放弃缓存（只影响幂等强度，不影响本次请求的正确性）。
		for k, e := range t.m {
			if e.ExpiresAt <= now.UnixMilli() {
				delete(t.m, k)
			}
		}
		if len(t.m) >= idemMaxEntries {
			return
		}
	}
	t.m[tk] = idemEntry{
		PayloadHash: hash,
		Result:      idemResult{Status: status, Data: data},
		ExpiresAt:   now.Add(idempotencyTTL).UnixMilli(),
	}
}

// keyPrefix 只回显 key 的前 8 位（日志与错误文案里不落完整 key）。
func keyPrefix(key string) string {
	if len(key) <= 8 {
		return key
	}
	return key[:8]
}

// idemFingerprint 计算请求指纹：sha256(endpoint || 规范化请求体)。
//
// **规范化请求体由调用方显式给出**（每个端点一个只含"影响执行结果"的字段结构），
// 而不是反射整个 body：这样"哪些字段参与指纹"是一眼可见的代码，不会因为
// 以后给 body 加了个纯展示字段就把所有历史重放判成冲突。
func idemFingerprint(endpoint string, canonical any) string {
	raw, err := json.Marshal(canonical)
	if err != nil {
		// 序列化失败不该让请求失败：退回"每次都不同"的指纹会让 begin 永不命中
		// （等价于本次不幂等），这是安全的降级方向。
		raw = []byte(time.Now().String())
	}
	h := sha256.New()
	h.Write([]byte(endpoint))
	h.Write([]byte{0})
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

// idemTable 返回（惰性初始化的）幂等表。
func (s *Server) idemTable() *idempotencyTable {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idem == nil {
		s.idem = &idempotencyTable{m: make(map[string]idemEntry, 8)}
	}
	return s.idem
}

// beginIdempotent 是 handler 的公共入口：取头 → （缺失则警告并跳过）→ begin。
//
// 返回 (快照, true, nil) 时调用方必须原样回放并 return；
// 返回 (nil, false, nil) 时正常执行，并在 2xx 后调 commitIdempotent。
func (s *Server) beginIdempotent(r *http.Request, endpoint string, canonical any) (*idemResult, string, string, error) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		// 既有裁决：缺头**不拒绝**。记警告是为了让"前端忘了带"可观测，
		// 而不是把它变成用户可见的失败（老客户端仍要能用）。
		s.opt.Logger.WarnContext(r.Context(), "files.idempotency.missing",
			"endpoint", endpoint, "idem_missing", true)
		return nil, "", "", nil
	}
	hash := idemFingerprint(endpoint, canonical)
	snap, err := s.idemTable().begin(endpoint, key, hash)
	if err != nil {
		s.opt.Logger.WarnContext(r.Context(), "files.idempotency.conflict",
			"endpoint", endpoint, "key_prefix", keyPrefix(key))
		return nil, "", "", err
	}
	if snap != nil {
		s.opt.Logger.InfoContext(r.Context(), "files.idempotency.replay",
			"endpoint", endpoint, "key_prefix", keyPrefix(key))
		return snap, "", "", nil
	}
	return nil, key, hash, nil
}

// commitIdempotent 在成功响应写出后登记快照。
//
// data 是响应里的 `data` 字段原文（各 handler 自己序列化），因为它要原样回放。
func (s *Server) commitIdempotent(endpoint, key, hash string, status int, data any) {
	if key == "" {
		return // 未启用幂等（缺头）
	}
	raw, err := json.Marshal(data)
	if err != nil {
		s.opt.Logger.Warn("files.idempotency.encode_failed", "endpoint", endpoint, "err", err.Error())
		return
	}
	s.idemTable().commit(endpoint, key, hash, status, raw)
}

// replayIdem 原样回放首次结果（traceId 用**本次**的，其余不动）。
func replayIdem(w http.ResponseWriter, r *http.Request, snap *idemResult) {
	writeJSON(w, r, snap.Status, Envelope{
		Code:    SuccessCode,
		Message: "ok",
		TraceID: traceIDOf(r),
		Data:    snap.Data,
	})
}
