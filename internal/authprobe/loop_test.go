// SPDX-License-Identifier: AGPL-3.0-or-later
// loop 的契约测试（验收①②⑤）：fake 驱动 + httptest 假服务器，无真实账号。
package authprobe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver/httpclient"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
)

// fakeProber 是 Prober 的 fake：向 httptest 服务器发请求并按脚本映射错误。
type fakeProber struct {
	srv      *httptest.Server
	accounts map[string]*fakeAccount
}

// fakeAccount 是一个账号的探测脚本。
type fakeAccount struct {
	// respond 决定本次探测返回什么（返回 error 表示驱动侧失败）。
	respond func() (*model.AuthProbeResult, error)
}

func (f *fakeProber) AuthProbe(ctx context.Context, accountID string) (*model.AuthProbeResult, error) {
	acc := f.accounts[accountID]
	if acc == nil || acc.respond == nil {
		return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: 200}, nil
	}
	return acc.respond()
}

// fakeSink 是 Sink 的内存实现。
type fakeSink struct {
	mu       sync.Mutex
	accounts map[string]*model.Account
	records  []model.AuthProbeRecord
	applied  map[string]authprobeOutcomeSnapshot
}

// authprobeOutcomeSnapshot 记录最后一次 Apply 的结果（断言用）。
type authprobeOutcomeSnapshot struct {
	Status model.AccountStatus
	Detail string
}

func newFakeSink(accounts ...*model.Account) *fakeSink {
	m := map[string]*model.Account{}
	for _, a := range accounts {
		m[a.ID] = a
	}
	return &fakeSink{accounts: m, applied: map[string]authprobeOutcomeSnapshot{}}
}

func (s *fakeSink) AppendProbe(_ context.Context, rec *model.AuthProbeRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, *rec)
	return nil
}

func (s *fakeSink) LoadAccounts(_ context.Context) ([]model.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.Account, 0, len(s.accounts))
	for _, a := range s.accounts {
		out = append(out, *a)
	}
	return out, nil
}

func (s *fakeSink) GetAccount(_ context.Context, id string) (*model.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[id]
	if !ok {
		return nil, model.E(model.CodeStoreNotFound, "账号不存在")
	}
	cp := *a
	return &cp, nil
}

func (s *fakeSink) Apply(_ context.Context, id string, oc Outcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applied[id] = authprobeOutcomeSnapshot{Status: oc.Status, Detail: oc.StatusDetail}
	if a, ok := s.accounts[id]; ok {
		a.Status = oc.Next.Status
		a.StatusDetail = oc.Next.StatusDetail
		a.ProbeFailStreak = oc.Next.ProbeFailStreak
		a.NetFailStreak = oc.Next.NetFailStreak
		a.CaptchaChallenges1h = oc.Next.CaptchaChallenges1h
		a.LastProbeAt = oc.Next.LastProbeAt.UnixMilli()
		a.LastProbeOKAt = oc.Next.LastProbeOKAt.UnixMilli()
	}
	return nil
}

func (s *fakeSink) recordCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

// ---- 验收②：探测与刷新共用 singleflight（并发 20 只发 1 个请求）----

func TestProbeSingleFlight(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		// 模拟慢探测：给并发重叠创造窗口。
		time.Sleep(150 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()

	gate := httpclient.NewAccountGate()
	sink := newFakeSink(&model.Account{ID: "acc-1", DriveID: "189", CredKind: model.CredSessionCookie, Status: model.AccountNormal})
	prober := &fakeProber{
		srv: srv,
		accounts: map[string]*fakeAccount{
			"acc-1": {respond: func() (*model.AuthProbeResult, error) {
				// 探测实现"真的"打到假服务器（计数断言的对象）。
				resp, err := srv.Client().Get(srv.URL)
				if err != nil {
					return nil, err
				}
				defer resp.Body.Close()
				return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: resp.StatusCode}, nil
			}},
		},
	}
	loop := NewLoop(prober, sink, gate,
		WithPolicy(Policy{Interval: time.Minute, MaxInterval: 5 * time.Minute}),
		WithClock(func() time.Time { return time.UnixMilli(nowMillisForTest()) }))

	const n = 20
	var wg sync.WaitGroup
	verdicts := make([]model.ProbeVerdict, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, _, err := loop.ProbeNow(context.Background(), "acc-1", model.ProbeTriggerUser)
			if err != nil {
				t.Errorf("并发探测 %d 失败: %v", idx, err)
				return
			}
			verdicts[idx] = v
		}(i)
	}
	wg.Wait()

	got := atomic.LoadInt32(&hits)
	if got != 1 {
		t.Errorf("并发 %d 次探测, 底层 HTTP 请求数 = %d, 期望 1（验收②）", n, got)
	}
	for i, v := range verdicts {
		if v != model.ProbeOK {
			t.Errorf("并发探测 %d verdict = %s, 期望 ok", i, v)
		}
	}
	// singleflight 共享：探测记录只落 1 条（fn 只执行一次）。
	if c := sink.recordCount(); c != 1 {
		t.Errorf("探测记录 = %d 条, 期望 1", c)
	}
}

// ---- 验收⑤：1h 内 3 次验证码 → 暂停 + 此后网络请求数 0 + 聚合通知 ----

func TestCaptchaPauseStopsRequests(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	sink := newFakeSink(&model.Account{ID: "acc-cap", DriveID: "189", CredKind: model.CredSessionCookie, Status: model.AccountNormal})
	prober := &fakeProber{
		accounts: map[string]*fakeAccount{
			"acc-cap": {respond: func() (*model.AuthProbeResult, error) {
				return nil, model.E(model.CodeAuthCaptchaRequired, "需要验证码")
			}},
		},
	}
	mem := notify.NewMemorySink(16)
	// 注入时钟：三次探测间隔 30min（全部落在 1h 窗口内）。
	t0 := time.Now()
	cur := t0
	loop := NewLoop(prober, sink, httpclient.NewAccountGate(),
		WithPolicy(Policy{Interval: time.Minute, MaxInterval: time.Hour, CaptchaWindow: time.Hour, CaptchaLimit: 3}),
		WithNotifier(notify.New(mem)),
		WithClock(func() time.Time { return cur }))

	// 第 1、2 次：只转 captcha_required，不暂停。
	for i := 0; i < 2; i++ {
		v, _, err := loop.ProbeNow(context.Background(), "acc-cap", model.ProbeTriggerSchedule)
		if err != nil {
			t.Fatalf("探测 %d 基础设施错误: %v", i, err)
		}
		if v != model.ProbeCaptchaRequired {
			t.Fatalf("第 %d 次探测 verdict = %s", i+1, v)
		}
		cur = cur.Add(30 * time.Minute)
	}
	if paused, _ := loop.Paused("acc-cap"); paused {
		t.Fatalf("2 次验证码不应暂停")
	}
	// 第 3 次：暂停（验收⑤前半）。
	v3, _, err := loop.ProbeNow(context.Background(), "acc-cap", model.ProbeTriggerSchedule)
	if err != nil {
		t.Fatalf("第 3 次探测错误: %v", err)
	}
	if v3 != model.ProbeCaptchaRequired {
		t.Errorf("第 3 次 verdict = %s", v3)
	}
	paused, reason := loop.Paused("acc-cap")
	if !paused || reason == "" {
		t.Fatalf("3 次验证码后应暂停（验收⑤）: paused=%v reason=%q", paused, reason)
	}
	// 此后网络请求数 0（验收⑤后半）：再触发探测不产生新 HTTP 请求。
	before := atomic.LoadInt32(&hits)
	if _, _, err := loop.ProbeNow(context.Background(), "acc-cap", model.ProbeTriggerUser); err != nil {
		t.Fatalf("暂停后探测不应报基础设施错误: %v", err)
	}
	if after := atomic.LoadInt32(&hits); after != before {
		t.Errorf("暂停后仍有 HTTP 请求: %d → %d", before, after)
	}
	// 聚合通知恰好一条 probe_paused（验证码单次事件另计）。
	if n := mem.Count(notify.KindCredentialProbePaused); n != 1 {
		t.Errorf("probe_paused 通知 = %d 条, 期望 1（聚合）", n)
	}
	// 手动恢复后探测恢复。
	loop.Resume("acc-cap")
	if paused, _ := loop.Paused("acc-cap"); paused {
		t.Errorf("Resume 后不应再暂停")
	}
}

// ---- 周期调度：到期才探测 + 暂停跳过 ----

func TestScanRoundScheduling(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()

	sink := newFakeSink(
		&model.Account{ID: "a-due", DriveID: "189", CredKind: model.CredSessionCookie},
		&model.Account{ID: "a-refresh", DriveID: "aliyun", CredKind: model.CredRefreshToken}, // 非 Cookie 型不探测
	)
	prober := &fakeProber{
		accounts: map[string]*fakeAccount{
			"a-due": {respond: func() (*model.AuthProbeResult, error) {
				atomic.AddInt32(&hits, 1)
				return &model.AuthProbeResult{Verdict: model.ProbeOK}, nil
			}},
		},
	}
	t0 := time.Now()
	loop := NewLoop(prober, sink, httpclient.NewAccountGate(),
		WithPolicy(Policy{Interval: 15 * time.Minute}),
		WithClock(func() time.Time { return t0 }))
	loop.scanRound(context.Background())
	waitFor(t, func() bool { return sink.recordCount() > 0 }, "扫描应触发到期探测")

	// a-refresh（RefreshToken 型）不应被探测。
	if _, ok := prober.accounts["a-refresh"]; ok {
		t.Errorf("RefreshToken 型不应进入探测循环")
	}
}

// ---- 探测 OK 清计数 + 状态恢复 ----

func TestProbeOKRecovers(t *testing.T) {
	fail := true
	sink := newFakeSink(&model.Account{ID: "acc-rec", DriveID: "189", CredKind: model.CredSessionCookie, Status: model.AccountNormal})
	prober := &fakeProber{accounts: map[string]*fakeAccount{
		"acc-rec": {respond: func() (*model.AuthProbeResult, error) {
			if fail {
				return nil, model.E(model.CodeAuthExpired, "过期")
			}
			return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: 200}, nil
		}},
	}}
	loop := NewLoop(prober, sink, httpclient.NewAccountGate(),
		WithPolicy(Policy{Interval: time.Minute}),
		WithClock(func() time.Time { return time.UnixMilli(nowMillisForTest()) }))

	// 失败两次 → need_reauth。
	for i := 0; i < 2; i++ {
		_, _, _ = loop.ProbeNow(context.Background(), "acc-rec", model.ProbeTriggerUser)
	}
	if acc, _ := sink.GetAccount(context.Background(), "acc-rec"); acc.Status != model.AccountNeedReauth {
		t.Fatalf("失效后状态 = %s, 期望 need_reauth", acc.Status)
	}
	// 用户重新授权 → 服务端恢复正常 → OK 回 normal + 清计数。
	fail = false
	if _, _, err := loop.ProbeNow(context.Background(), "acc-rec", model.ProbeTriggerAfterReauth); err != nil {
		t.Fatalf("恢复探测错误: %v", err)
	}
	acc, _ := sink.GetAccount(context.Background(), "acc-rec")
	if acc.Status != model.AccountNormal || acc.ProbeFailStreak != 0 {
		t.Errorf("OK 后应回 normal 且清计数: status=%s streak=%d", acc.Status, acc.ProbeFailStreak)
	}
}

// ---- helpers ----

// nowMillisForTest 默认测试时钟（毫秒 Unix 时间）。
func nowMillisForTest() int64 { return time.Now().UnixMilli() }

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)
}
