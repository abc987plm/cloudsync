// SPDX-License-Identifier: AGPL-3.0-or-later
// TokenSource 测试（验收① RefreshToken 回路 + 验收② 刷新侧 singleflight）。
package httpclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// newTokenServer 构造一个 OAuth 刷新端点假服务器：计数 + 返回新令牌或错误。
type tokenServer struct {
	srv    *httptest.Server
	hits   int32
	fail   atomic.Bool // true 时返回 invalid_grant
	failT  atomic.Int32
	lastRT string
	mu     sync.Mutex
}

func newTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	ts := &tokenServer{}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&ts.hits, 1)
		_ = r.ParseForm()
		ts.mu.Lock()
		ts.lastRT = r.FormValue("refresh_token")
		ts.mu.Unlock()
		time.Sleep(80 * time.Millisecond) // 给并发重叠创造窗口
		if ts.fail.Load() {
			ts.failT.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-2","expires_in":3600}`))
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

// TestTokenSourceFullLoop 验收①（RefreshToken）：取凭→临期刷新→失效→重取 完整回路。
func TestTokenSourceFullLoop(t *testing.T) {
	ts := newTokenServer(t)
	var persists int32
	var persistedTok string

	now := time.Now()
	clock := now
	src := NewTokenSource(TokenConfig{
		AccountID: "acc-rt",
		Initial:   "tok-1",
		ExpiresAt: now.Add(10 * time.Minute), // 10min 后过期，Lead=5min
		Lead:      5 * time.Minute,
		Refresh: func(ctx context.Context, current string) (string, time.Time, error) {
			// 模拟驱动侧刷新：打到假服务器。
			resp, err := ts.srv.Client().PostForm(ts.srv.URL+"/token", nil)
			if err != nil {
				return "", time.Time{}, err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusBadRequest {
				return "", time.Time{}, model.E(model.CodeAuthInvalidGrant, "invalid_grant")
			}
			return "tok-2", clock.Add(time.Hour), nil
		},
		Persist: func(ctx context.Context, token string, expiresAt time.Time) error {
			atomic.AddInt32(&persists, 1)
			persistedTok = token
			return nil
		},
		Clock: func() time.Time { return clock },
	}, NewAccountGate())

	// ① 初始有效：零网络请求。
	tok, err := src.Token(context.Background())
	if err != nil || tok != "tok-1" {
		t.Fatalf("初始 Token = %q err=%v, 期望 tok-1 无错误", tok, err)
	}
	if h := atomic.LoadInt32(&ts.hits); h != 0 {
		t.Fatalf("初始有效不应发请求, hits=%d", h)
	}

	// ② 推进时钟进入 Lead 窗口 → 自动刷新（取凭回路）。
	clock = now.Add(6 * time.Minute)
	tok, err = src.Token(context.Background())
	if err != nil || tok != "tok-2" {
		t.Fatalf("临期刷新 Token = %q err=%v, 期望 tok-2", tok, err)
	}
	if h := atomic.LoadInt32(&ts.hits); h != 1 {
		t.Fatalf("临期应刷新 1 次, hits=%d", h)
	}
	if got := atomic.LoadInt32(&persists); got != 1 || persistedTok != "tok-2" {
		t.Fatalf("Persist 应被调用 1 次且写入 tok-2, got=%d tok=%q", got, persistedTok)
	}

	// ③ 刷新端点失效（invalid_grant）→ 原样上抛 AUTH_INVALID_GRANT。
	ts.fail.Store(true)
	clock = now.Add(70 * time.Minute) // 令牌过期
	_, err = src.Token(context.Background())
	if ae, ok := model.AsAppError(err); !ok || ae.Code != model.CodeAuthInvalidGrant {
		t.Fatalf("invalid_grant 应上抛 AUTH_INVALID_GRANT, got %v", err)
	}

	// ④ 服务端恢复 → 下次 Token 自动重取（失效→重取回路闭合）。
	ts.fail.Store(false)
	tok, err = src.Token(context.Background())
	if err != nil || tok != "tok-2" {
		t.Fatalf("重取 Token = %q err=%v", tok, err)
	}
}

// TestTokenSourceRefreshSingleFlight 验收②（刷新侧）：20 并发 Token 只刷 1 次。
func TestTokenSourceRefreshSingleFlight(t *testing.T) {
	ts := newTokenServer(t)
	now := time.Now()
	src := NewTokenSource(TokenConfig{
		AccountID: "acc-sf",
		Initial:   "tok-1",
		ExpiresAt: now.Add(-time.Second), // 已过期 → 必走刷新
		Refresh: func(ctx context.Context, current string) (string, time.Time, error) {
			resp, err := ts.srv.Client().PostForm(ts.srv.URL+"/token", nil)
			if err != nil {
				return "", time.Time{}, err
			}
			defer resp.Body.Close()
			return "tok-2", now.Add(time.Hour), nil
		},
		Clock: func() time.Time { return now },
	}, NewAccountGate())

	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = src.Token(context.Background())
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("并发 Token %d 失败: %v", i, e)
		}
	}
	if h := atomic.LoadInt32(&ts.hits); h != 1 {
		t.Fatalf("并发 %d 次 Token, 刷新请求 = %d, 期望 1（验收②）", n, h)
	}
}

// TestTokenSourceGateSharedWithProbe 验证探测与刷新经同一 gate 串行：
// 刷新持有闸门时同账号探测等待（不并发打云端）。
func TestTokenSourceGateSharedWithProbe(t *testing.T) {
	gate := NewAccountGate()
	now := time.Now()
	var order []string
	var mu sync.Mutex

	src := NewTokenSource(TokenConfig{
		AccountID: "acc-shared",
		Initial:   "", // 无初始令牌 → 必走刷新
		Refresh: func(ctx context.Context, current string) (string, time.Time, error) {
			time.Sleep(50 * time.Millisecond) // 占住闸门
			mu.Lock()
			order = append(order, "refresh")
			mu.Unlock()
			return "tok", now.Add(time.Hour), nil
		},
		Clock: func() time.Time { return now },
	}, gate)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = src.Token(context.Background()) }()
	time.Sleep(10 * time.Millisecond) // 确保 refresh 先进闸门

	// 探测路径：同 key 进闸门 → 等 refresh 完成后再执行。
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = gate.Do("probe:acc-shared", func() (any, error) {
			mu.Lock()
			order = append(order, "probe")
			mu.Unlock()
			return nil, nil
		})
	}()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "refresh" || order[1] != "probe" {
		t.Fatalf("闸门应串行 refresh→probe, order=%v", order)
	}
}
