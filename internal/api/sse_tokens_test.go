// SPDX-License-Identifier: AGPL-3.0-or-later
// sse_tokens_test.go —— M4 SSE 一次性令牌的单元 + HTTP 级用例。
//
// 覆盖 SDD §12.3.1 里每一条"不得简化"的规则：TTL 30s、单次使用、IP+UA 绑定、
// 上限 64 条（淘汰最旧）、未启用访问令牌时返回空令牌且 /events 照常建连。
// 时钟全部注入，不靠 sleep 30 秒。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// newLeanServer 装配一套"只有服务层"的最小环境：全新的空库、无预置账号。
//
// 与 newHarness 的区别：不预置账号（审计表因此是真正空的）、不启动传输引擎
// （SSE/审计都不需要）。mutate 可在 New 之前改 Options（如注入访问令牌）。
func newLeanServer(t *testing.T, mutate func(*Options)) (*Server, store.Store) {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets, err := secret.Open(filepath.Join(dir, "secrets.dat"))
	if err != nil {
		t.Fatalf("打开凭证库失败: %v", err)
	}
	spool := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatalf("创建暂存目录失败: %v", err)
	}
	svc, err := service.New(service.Options{Store: db, Secrets: secrets, SpoolDir: spool})
	if err != nil {
		t.Fatalf("构造服务层失败: %v", err)
	}
	opt := Options{Services: svc}
	if mutate != nil {
		mutate(&opt)
	}
	return New(opt), db
}

// fixedClock 返回一个可推进的假时钟（注入 sseTokenTable.now）。
func fixedClock(start time.Time) (func() time.Time, func(time.Duration)) {
	var mu sync.Mutex
	cur := start
	read := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}
	return read, advance
}

// newTestTokenTable 构造注入了假时钟的令牌表。
func newTestTokenTable(t *testing.T) (*sseTokenTable, func(time.Duration)) {
	t.Helper()
	tbl := newSSETokenTable(nil)
	read, advance := fixedClock(time.Unix(1700000000, 0))
	tbl.now = read
	return tbl, advance
}

// TestSSETokenIssueConsumeOnce 覆盖"签发 → 消费成功 → 二次消费 401"。
func TestSSETokenIssueConsumeOnce(t *testing.T) {
	tbl, _ := newTestTokenTable(t)

	tok, exp := tbl.issue("127.0.0.1", "UA-1")
	if tok == "" {
		t.Fatal("签发出的令牌不得为空")
	}
	if exp != time.Unix(1700000000, 0).Add(sseTokenTTL).UnixMilli() {
		t.Fatalf("expiresAt = %d，期望 30 秒后", exp)
	}
	if tbl.size() != 1 {
		t.Fatalf("签发后表长度 = %d，期望 1", tbl.size())
	}

	if err := tbl.consume(tok, "127.0.0.1", "UA-1"); err != nil {
		t.Fatalf("首次消费应成功: %v", err)
	}
	err := tbl.consume(tok, "127.0.0.1", "UA-1")
	if err == nil {
		t.Fatal("同一令牌二次消费必须失败（一次性）")
	}
	if got := codeOf(t, err); got != "AUTH_SSE_TOKEN_INVALID" {
		t.Fatalf("错误码 = %s，期望 AUTH_SSE_TOKEN_INVALID", got)
	}
	if !strings.Contains(err.Error(), "已使用") {
		t.Fatalf("二次消费的 message 应说明「已使用」，实际: %v", err)
	}
}

// TestSSETokenExpired 覆盖 TTL：快进 30s+1ms 即失效（不 sleep）。
func TestSSETokenExpired(t *testing.T) {
	tbl, advance := newTestTokenTable(t)

	tok, _ := tbl.issue("127.0.0.1", "UA-1")
	advance(sseTokenTTL + time.Millisecond)
	err := tbl.consume(tok, "127.0.0.1", "UA-1")
	if err == nil {
		t.Fatal("过期令牌必须失败")
	}
	if !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("message 应说明「已过期」，实际: %v", err)
	}
}

// TestSSETokenBindingMismatch 覆盖 IP/UA 绑定不符。
func TestSSETokenBindingMismatch(t *testing.T) {
	tbl, _ := newTestTokenTable(t)

	tok, _ := tbl.issue("127.0.0.1", "UA-1")
	err := tbl.consume(tok, "127.0.0.1", "UA-2")
	if err == nil {
		t.Fatal("换 User-Agent 必须失败")
	}
	if !strings.Contains(err.Error(), "绑定不符") {
		t.Fatalf("message 应说明「绑定不符」，实际: %v", err)
	}

	// 换 IP 同样失败（同一条令牌已被上面的失败消费保留为未使用）。
	err = tbl.consume(tok, "127.0.0.2", "UA-1")
	if err == nil {
		t.Fatal("换 IP 必须失败")
	}

	// 缺失（空串）也必须能区分出来。
	if err := tbl.consume("", "127.0.0.1", "UA-1"); err == nil ||
		!strings.Contains(err.Error(), "缺失") {
		t.Fatalf("空令牌的 message 应说明「缺失」，实际: %v", err)
	}
}

// TestSSETokenCapacityEvictsOldest 覆盖 64 条上限：65 条后最旧失效、最新可用。
func TestSSETokenCapacityEvictsOldest(t *testing.T) {
	tbl, _ := newTestTokenTable(t)

	tokens := make([]string, 0, sseTokenMaxEntries+1)
	for i := 0; i < sseTokenMaxEntries+1; i++ {
		tok, _ := tbl.issue("127.0.0.1", "UA-1")
		tokens = append(tokens, tok)
	}
	if got := tbl.size(); got > sseTokenMaxEntries {
		t.Fatalf("表长度 = %d，超过上限 %d", got, sseTokenMaxEntries)
	}
	if err := tbl.consume(tokens[0], "127.0.0.1", "UA-1"); err == nil {
		t.Fatal("最旧一条应已被淘汰，消费必须失败")
	}
	if err := tbl.consume(tokens[len(tokens)-1], "127.0.0.1", "UA-1"); err != nil {
		t.Fatalf("最新一条应可消费: %v", err)
	}
}

// ---- HTTP 级 ----

// sseRecorder 是一个能在首帧写出时发信号的 ResponseWriter（SSE 是长连接，
// httptest.ResponseRecorder 读不到"已建立"的中间态）。
type sseRecorder struct {
	header http.Header
	mu     sync.Mutex
	code   int
	buf    bytes.Buffer
	signal chan struct{}
	once   sync.Once
}

func newSSERecorder() *sseRecorder {
	return &sseRecorder{header: make(http.Header), signal: make(chan struct{})}
}

func (r *sseRecorder) Header() http.Header { return r.header }

func (r *sseRecorder) WriteHeader(code int) {
	r.mu.Lock()
	if r.code == 0 {
		r.code = code
	}
	r.mu.Unlock()
}

func (r *sseRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.once.Do(func() { close(r.signal) })
	return r.buf.Write(p)
}

func (r *sseRecorder) Flush() {}

func (r *sseRecorder) status() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.code
}

func (r *sseRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// openSSEStream 发起 GET /events 并断言"流已建立"，随后立刻取消。
func openSSEStream(t *testing.T, h http.Handler, target string) *sseRecorder {
	t.Helper()
	rec := newSSERecorder()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	defer cancel()

	select {
	case <-rec.signal:
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatalf("SSE 流未建立（status=%d body=%s）", rec.status(), rec.body())
	}
	if rec.status() != http.StatusOK {
		t.Fatalf("建流状态码 = %d，期望 200", rec.status())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("取消后 SSE 流未退出")
	}
	return rec
}

// issueTokenHTTP 走 HTTP 签发一次令牌。
func issueTokenHTTP(t *testing.T, h http.Handler, accessToken string) (streamToken string, expiresAt int64, ipBound bool) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/events/token", nil)
	req.Header.Set("X-CSD-Request", "1")
	if accessToken != "" {
		req.Header.Set("X-CSD-Token", accessToken)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("签发令牌失败: %d %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Data struct {
			StreamToken string `json:"streamToken"`
			ExpiresAt   int64  `json:"expiresAt"`
			IPBound     bool   `json:"ipBound"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("签发响应不是合法 JSON: %v\n%s", err, rec.Body.String())
	}
	return env.Data.StreamToken, env.Data.ExpiresAt, env.Data.IPBound
}

// TestSSETokenDisabledModeReturnsEmptyToken 覆盖"未启用访问令牌"分支：
// 空令牌 + ipBound=false，且 /events 不带 token 也照常建连（开发期便利）。
func TestSSETokenDisabledModeReturnsEmptyToken(t *testing.T) {
	s, _ := newLeanServer(t, nil)
	h := s.Handler()

	tok, exp, bound := issueTokenHTTP(t, h, "")
	if tok != "" || exp != 0 || bound {
		t.Fatalf("未启用模式下应返回空令牌，实际 token=%q expiresAt=%d ipBound=%v", tok, exp, bound)
	}
	if s.sseTokens != nil && s.sseTokens.size() != 0 {
		t.Fatalf("未启用模式不得存储令牌，表长度 = %d", s.sseTokens.size())
	}

	// 不带 streamToken 也建立流。
	rec := openSSEStream(t, h, "/api/v1/events")
	if !strings.Contains(rec.body(), "connected") {
		t.Fatalf("SSE 首帧应含 connected，实际: %s", rec.body())
	}
}

// TestSSETokenHTTPEnabled 覆盖启用令牌模式下的四种 401 与正常建连/复用。
func TestSSETokenHTTPEnabled(t *testing.T) {
	const secretToken = "s3cret"
	s, _ := newLeanServer(t, func(o *Options) { o.AccessToken = secretToken })
	h := s.Handler()

	// ① POST /events/token 不带 X-CSD-Token → 401 AUTH_FAILED（该端点走正常鉴权）。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/events/token", nil)
	req.Header.Set("X-CSD-Request", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("不带 X-CSD-Token 的状态码 = %d，期望 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "AUTH_FAILED") {
		t.Fatalf("应返回 AUTH_FAILED，实际: %s", rec.Body.String())
	}

	// ② 正常签发。
	tok, exp, bound := issueTokenHTTP(t, h, secretToken)
	if tok == "" || exp <= 0 || !bound {
		t.Fatalf("启用模式下令牌无效: token=%q expiresAt=%d ipBound=%v", tok, exp, bound)
	}

	// ③ 无 token / 坏 token → 401 AUTH_SSE_TOKEN_INVALID（连接不建立）。
	for _, target := range []string{"/api/v1/events", "/api/v1/events?streamToken=nope"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s 的状态码 = %d，期望 401", target, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "AUTH_SSE_TOKEN_INVALID") {
			t.Fatalf("%s 应返回 AUTH_SSE_TOKEN_INVALID，实际: %s", target, rec.Body.String())
		}
	}

	// ④ 带有效令牌建连成功。
	stream := openSSEStream(t, h, "/api/v1/events?streamToken="+tok)
	if !strings.Contains(stream.body(), "connected") {
		t.Fatalf("SSE 首帧应含 connected，实际: %s", stream.body())
	}

	// ⑤ 复用同一令牌（模拟 EventSource 自动重连）→ 401。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/events?streamToken="+tok, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("复用令牌的状态码 = %d，期望 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "AUTH_SSE_TOKEN_INVALID") {
		t.Fatalf("复用令牌应返回 AUTH_SSE_TOKEN_INVALID，实际: %s", rec.Body.String())
	}
}

// codeOf 取错误的 model 码字符串。
func codeOf(t *testing.T, err error) string {
	t.Helper()
	appErr, ok := model.AsAppError(err)
	if !ok {
		t.Fatalf("错误不是 AppError: %v", err)
	}
	return string(appErr.Code)
}

// TestSSEMaskTokenNeverPrintsWholeShortToken 锁住 NFR-61 的边界：
// **拒绝日志里的令牌是客户端提供的任意串**（`?streamToken=abc`），长度不受服务端
// 控制。早前实现对「长度 ≤6」的令牌直接 `token + "…"`，等于整串落日志（QA 实测
// `token=abcdef…` 命中）。这里逐个长度断言：日志里出现的掩码**永远短于原串**。
func TestSSEMaskTokenNeverPrintsWholeShortToken(t *testing.T) {
	for n := 1; n <= 12; n++ {
		token := strings.Repeat("x", n)
		masked := sseMaskToken(token)
		if strings.HasPrefix(masked, token) {
			t.Fatalf("长度 %d 的令牌被整串写入日志掩码：%q", n, masked)
		}
		if !strings.HasSuffix(masked, "…") {
			t.Fatalf("长度 %d 的掩码缺少省略号：%q", n, masked)
		}
	}
	// 正常令牌（43 字符）仍保持「前 6 + …」的可辨识度。
	full := strings.Repeat("y", 43)
	if got := sseMaskToken(full); got != "yyyyyy…" {
		t.Fatalf("正常令牌掩码 = %q，期望 yyyyyy…", got)
	}
	if got := sseMaskToken(""); got != "" {
		t.Fatalf("空令牌掩码应为空串，实际 %q", got)
	}
}
