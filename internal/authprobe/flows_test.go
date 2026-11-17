// SPDX-License-Identifier: AGPL-3.0-or-later
// 三种 CredentialKind 的完整回路测试（验收①）：
//   - RefreshToken 回路见 driver/httpclient/tokensource_test.go（取凭→临期刷新→失效→重取）；
//   - 本文件走 StaticSecret（401→need_reauth→改配置→OK）与
//     SessionCookie（captcha→captcha_required→OK→expired→重授权→normal）两条闭环，
//     全部经 httptest 假服务器驱动，无真实账号依赖。
package authprobe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
)

// scriptedProbe 是可逐步改编脚本的探测假服务器：每阶段返回不同状态码/错误码。
type scriptedProbe struct {
	srv  *httptest.Server
	hits int32
	// stage 由测试切换：0=失效 1=恢复
	stage atomic.Int32
	// captchaMode 为 true 时返回 captcha 错误（由测试按脚本切换）。
	captchaMode atomic.Bool
}

func newScriptedProbe(t *testing.T) *scriptedProbe {
	t.Helper()
	sp := &scriptedProbe{}
	sp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&sp.hits, 1)
		if sp.captchaMode.Load() {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"needCaptcha":true}`))
			return
		}
		if sp.stage.Load() == 0 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"session_expired"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(sp.srv.Close)
	return sp
}

// TestStaticSecretFlow 验收①（StaticSecret，WebDAV/S3 型）：
// 401 → need_reauth（不暂停、可继续手动探测）→ 用户改配置 → OK → normal。
func TestStaticSecretFlow(t *testing.T) {
	sp := newScriptedProbe(t)
	sink := newFakeSink(&model.Account{
		ID: "acc-webdav", DriveID: "webdav", CredKind: model.CredStaticSecret, Status: model.AccountNormal,
	})
	loop := NewLoop(&fakeProber{accounts: map[string]*fakeAccount{
		"acc-webdav": {respond: func() (*model.AuthProbeResult, error) {
			// 驱动侧把 HTTP 状态翻译成模型错误码：401 → AUTH_EXPIRED。
			resp, err := sp.srv.Client().Get(sp.srv.URL)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				return nil, model.E(model.CodeAuthExpired, "静态凭证 401")
			}
			return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: resp.StatusCode}, nil
		}},
	}}, sink, nil, WithPolicy(Policy{Interval: time.Minute}))

	// ① 静态凭证失效（401）→ need_reauth，fail streak = 1。
	v, _, err := loop.ProbeNow(context.Background(), "acc-webdav", model.ProbeTriggerUser)
	if err != nil || v != model.ProbeExpired {
		t.Fatalf("失效探测 verdict=%v err=%v, 期望 expired", v, err)
	}
	acc, _ := sink.GetAccount(context.Background(), "acc-webdav")
	if acc.Status != model.AccountNeedReauth || acc.ProbeFailStreak != 1 {
		t.Fatalf("401 后 status=%s streak=%d, 期望 need_reauth/1", acc.Status, acc.ProbeFailStreak)
	}
	if paused, _ := loop.Paused("acc-webdav"); paused {
		t.Fatalf("StaticSecret 失效不应暂停调度")
	}

	// ② 用户改配置（服务端恢复 200）→ 下次探测 OK → normal + 清计数。
	sp.stage.Store(1)
	v, _, err = loop.ProbeNow(context.Background(), "acc-webdav", model.ProbeTriggerAfterReauth)
	if err != nil || v != model.ProbeOK {
		t.Fatalf("恢复探测 verdict=%v err=%v, 期望 ok", v, err)
	}
	acc, _ = sink.GetAccount(context.Background(), "acc-webdav")
	if acc.Status != model.AccountNormal || acc.ProbeFailStreak != 0 {
		t.Fatalf("改配置后 status=%s streak=%d, 期望 normal/0", acc.Status, acc.ProbeFailStreak)
	}
	if h := atomic.LoadInt32(&sp.hits); h < 2 {
		t.Fatalf("回路应产生 ≥2 次真实 HTTP 请求, 实际 %d", h)
	}
}

// TestSessionCookieFullLoop 验收①（SessionCookie，天翼 189 型）：
// captcha → captcha_required（计数 1）→ OK → normal（清计数）→
// expired → need_reauth → 用户重授权 → OK → normal，8 态转移闭环。
func TestSessionCookieFullLoop(t *testing.T) {
	sp := newScriptedProbe(t)
	sink := newFakeSink(&model.Account{
		ID: "acc-189", DriveID: "189pc", CredKind: model.CredSessionCookie, Status: model.AccountNormal,
	})
	prober := &fakeProber{accounts: map[string]*fakeAccount{
		"acc-189": {respond: func() (*model.AuthProbeResult, error) {
			resp, err := sp.srv.Client().Get(sp.srv.URL)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusForbidden:
				return nil, model.E(model.CodeAuthCaptchaRequired, "风控验证码")
			case resp.StatusCode == http.StatusUnauthorized:
				return nil, model.E(model.CodeAuthExpired, "SessionKey 失效")
			}
			return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: resp.StatusCode}, nil
		}},
	}}
	mem := notify.NewMemorySink(16)
	t0 := time.Now()
	cur := t0
	loop := NewLoop(prober, sink, nil,
		WithPolicy(Policy{Interval: time.Minute, MaxInterval: time.Hour,
			CaptchaWindow: time.Hour, CaptchaLimit: 3}),
		WithNotifier(notify.New(mem)),
		WithClock(func() time.Time { return cur }))

	// ① captcha → captcha_required，计数 1，不暂停。
	sp.captchaMode.Store(true)
	v, _, err := loop.ProbeNow(context.Background(), "acc-189", model.ProbeTriggerSchedule)
	if err != nil || v != model.ProbeCaptchaRequired {
		t.Fatalf("captcha 探测 verdict=%v err=%v", v, err)
	}
	acc, _ := sink.GetAccount(context.Background(), "acc-189")
	if acc.Status != model.AccountCaptchaRequired || acc.CaptchaChallenges1h != 1 {
		t.Fatalf("captcha 后 status=%s 计数=%d, 期望 captcha_required/1", acc.Status, acc.CaptchaChallenges1h)
	}
	cur = cur.Add(20 * time.Minute)

	// ② 云端放行 → OK → normal，验证码计数清零。
	sp.captchaMode.Store(false)
	sp.stage.Store(1)
	v, _, err = loop.ProbeNow(context.Background(), "acc-189", model.ProbeTriggerSchedule)
	if err != nil || v != model.ProbeOK {
		t.Fatalf("放行探测 verdict=%v err=%v", v, err)
	}
	acc, _ = sink.GetAccount(context.Background(), "acc-189")
	if acc.Status != model.AccountNormal || acc.CaptchaChallenges1h != 0 {
		t.Fatalf("OK 后 status=%s 计数=%d, 期望 normal/0", acc.Status, acc.CaptchaChallenges1h)
	}

	// ③ 会话过期 → need_reauth + 聚合通知。
	sp.stage.Store(0)
	cur = cur.Add(20 * time.Minute)
	v, _, err = loop.ProbeNow(context.Background(), "acc-189", model.ProbeTriggerSchedule)
	if err != nil || v != model.ProbeExpired {
		t.Fatalf("过期探测 verdict=%v err=%v", v, err)
	}
	acc, _ = sink.GetAccount(context.Background(), "acc-189")
	if acc.Status != model.AccountNeedReauth {
		t.Fatalf("过期后 status=%s, 期望 need_reauth", acc.Status)
	}
	if n := mem.Count(notify.KindCredentialNeedReauth); n < 1 {
		t.Fatalf("need_reauth 通知缺失（%d 条）", n)
	}

	// ④ 用户重授权 → OK → normal，回路闭环。
	sp.stage.Store(1)
	cur = cur.Add(20 * time.Minute)
	v, _, err = loop.ProbeNow(context.Background(), "acc-189", model.ProbeTriggerAfterReauth)
	if err != nil || v != model.ProbeOK {
		t.Fatalf("重授权探测 verdict=%v err=%v", v, err)
	}
	acc, _ = sink.GetAccount(context.Background(), "acc-189")
	if acc.Status != model.AccountNormal || acc.ProbeFailStreak != 0 {
		t.Fatalf("重授权后 status=%s streak=%d, 期望 normal/0", acc.Status, acc.ProbeFailStreak)
	}
	if h := atomic.LoadInt32(&sp.hits); h < 4 {
		t.Fatalf("完整回路应产生 ≥4 次真实 HTTP 请求, 实际 %d", h)
	}
}
