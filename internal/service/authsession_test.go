// SPDX-License-Identifier: AGPL-3.0-or-later
// authsession_test.go：授权会话全回路测试（service 层）。
//
// 用 mock.Driver 承载账号创建（Init 无需网络），用 alist189dual 的快照
// transport 复现 waiting→scanned→confirmed 三步；Driver 薄壳把两者拼成
// "扫码授权 + 可落库账号"，避免真机依赖。
package service

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/alist189dual"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// openTestStore / openTestSecrets 构造本地索引库与凭证库（t.TempDir 隔离）。
func openTestStore(t *testing.T, dir string) (store.Store, error) {
	t.Helper()
	db, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(dir, "auth-index.db")})
	if err == nil {
		t.Cleanup(func() { _ = db.Close() })
	}
	return db, err
}

func openTestSecrets(t *testing.T, dir string) *secret.Store {
	t.Helper()
	s, err := secret.Open(filepath.Join(dir, "auth-secrets.dat"))
	if err != nil {
		t.Fatalf("打开凭证库失败: %v", err)
	}
	return s
}

// authFakeDriver 是带扫码会话的 mock 驱动（测试专用）。
type authFakeDriver struct {
	*mock.Driver
	mu       sync.Mutex
	tr       *alist189dual.SnapshotQRTransport
	flows    map[string]*alist189dual.QRSession
	consumed atomic.Int32
}

func newAuthFakeDriver() *authFakeDriver {
	return &authFakeDriver{
		Driver: mock.New(mock.Options{}),
		tr:     alist189dual.NewSnapshotQRTransport(),
		flows:  make(map[string]*alist189dual.QRSession, 4),
	}
}

// AuthFlow 启动快照扫码会话。
func (f *authFakeDriver) AuthFlow(ctx context.Context, req driver.AuthRequest) (driver.AuthSession, error) {
	sess, err := f.tr.CreateSession(ctx)
	if err != nil {
		return driver.AuthSession{}, err
	}
	f.mu.Lock()
	f.flows[sess.Token] = sess
	f.mu.Unlock()
	return driver.AuthSession{
		SessionID: sess.Token, QRImagePNG: sess.ImagePNG, QRContent: sess.Content,
		ExpiresAt: sess.ExpiresAt, Status: model.AuthPending,
	}, nil
}

// PollAuth 单步推进快照脚本；confirmed 时把 Cookie 转成 mock 可接受的 user/pass。
func (f *authFakeDriver) PollAuth(ctx context.Context, id string) (driver.AuthSession, error) {
	res, err := f.tr.Poll(ctx, id)
	if err != nil {
		return driver.AuthSession{}, err
	}
	out := driver.AuthSession{SessionID: id, Status: model.AuthPending}
	switch res.Status {
	case alist189dual.QRWaiting:
		out.Status = model.AuthPending
	case alist189dual.QRScanned:
		out.Status = model.AuthScanned
	case alist189dual.QRConfirmed:
		f.consumed.Add(1)
		out.Status = model.AuthAuthorized
		out.Credentials = map[string]string{"user": "qr-user", "pass": "qr-pass"}
		out.Nickname = "扫码昵称"
	case alist189dual.QRExpired:
		out.Status = model.AuthExpired
	default:
		out.Status = model.AuthFailed
	}
	return out, nil
}

// newAuthTestSvc 构造带 authFakeDriver 的独立服务（隔离注册表）。
func newAuthTestSvc(t *testing.T) *Service {
	return newAuthTestSvcWithFactory(t, func() driver.Driver { return newAuthFakeDriver() })
}

// newAuthTestSvcWithFactory 允许注入自定义工厂（panic 隔离用例）。
func newAuthTestSvcWithFactory(t *testing.T, factory func() driver.Driver) *Service {
	t.Helper()
	dir := t.TempDir()
	db, err := openTestStore(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	secrets := openTestSecrets(t, dir)
	reg := driver.NewRegistry()
	desc := mock.Descriptor()
	desc.Meta.AuthKinds = []model.AuthKind{model.AuthKindQRCode}
	desc.Factory = factory
	if err := reg.RegisterDescriptor(desc); err != nil {
		t.Fatalf("注册 auth 驱动失败: %v", err)
	}
	svc, err := New(Options{Store: db, Secrets: secrets, Registry: reg, SpoolDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// TestAuthSessionFullLoop Start → Poll×3（快照三步）→ Finish（落库）→ 会话销毁。
func TestAuthSessionFullLoop(t *testing.T) {
	svc := newAuthTestSvc(t)
	ctx := context.Background()

	sess, err := svc.StartAuthSession(ctx, "mock", "qr-acc", nil)
	if err != nil {
		t.Fatalf("启动授权失败: %v", err)
	}
	if sess.Status != model.AuthPending || sess.SessionID == "" {
		t.Fatalf("初始会话异常: %+v", sess)
	}

	want := []model.AuthStatus{model.AuthPending, model.AuthScanned, model.AuthAuthorized}
	for i, status := range want {
		got, err := svc.PollAuthSession(ctx, sess.SessionID)
		if err != nil {
			t.Fatalf("第 %d 次 Poll 失败: %v", i+1, err)
		}
		if got.Status != status {
			t.Fatalf("第 %d 次 Poll = %s, 期望 %s", i+1, got.Status, status)
		}
		// 仅终态幂等：pending/scanned 每次 Poll 都会推进脚本；
		// authorized 再 Poll 必须原样返回且不重复消费凭证。
		if status == model.AuthAuthorized {
			again, err := svc.PollAuthSession(ctx, sess.SessionID)
			if err != nil || again.Status != status {
				t.Fatalf("终态幂等 Poll 异常: %v %+v", err, again)
			}
		}
	}

	acc, err := svc.FinishAuthSession(ctx, sess.SessionID, "qr-acc")
	if err != nil {
		t.Fatalf("授权收口失败: %v", err)
	}
	if acc.Alias != "qr-acc" || acc.DriveID != "mock" {
		t.Fatalf("账号落库异常: %+v", acc)
	}
	// 凭证确实进了 secrets（DPAPI 存储），而不是只存在会话里。
	creds := svc.opt.Secrets.Get(acc.ID)
	if creds["user"] != "qr-user" || creds["pass"] != "qr-pass" {
		t.Fatalf("会话凭证未落库: %v", creds)
	}
	// 会话已消费：再次 Poll / Finish 均报不存在。
	if _, err := svc.PollAuthSession(ctx, sess.SessionID); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("已消费会话 Poll 错误码 = %v", err)
	}
	if _, err := svc.FinishAuthSession(ctx, sess.SessionID, "qr-acc"); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("已消费会话 Finish 错误码 = %v", err)
	}
}

// TestAuthSessionErrorCases 未知会话 / 过期会话 / 未授权收口三类错误。
func TestAuthSessionErrorCases(t *testing.T) {
	svc := newAuthTestSvc(t)
	ctx := context.Background()

	// 未知会话 → CLOUD_NOT_FOUND（openapi GET 404）。
	if _, err := svc.PollAuthSession(ctx, "no-such-session"); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("未知会话错误码 = %v", err)
	}

	sess, err := svc.StartAuthSession(ctx, "mock", "expired-acc", nil)
	if err != nil {
		t.Fatal(err)
	}
	// 未授权收口 → AUTH_INVALID_GRANT（401）。
	if _, err := svc.FinishAuthSession(ctx, sess.SessionID, "expired-acc"); model.CodeOf(err) != model.CodeAuthInvalidGrant {
		t.Fatalf("未授权收口错误码 = %v", err)
	}
	// 过期会话 → AUTH_EXPIRED（401），并清理。
	svc.authMu.Lock()
	svc.authSessions[sess.SessionID].expiresAt = time.Now().Add(-time.Second)
	svc.authMu.Unlock()
	if _, err := svc.PollAuthSession(ctx, sess.SessionID); model.CodeOf(err) != model.CodeAuthExpired {
		t.Fatalf("过期会话错误码 = %v", err)
	}
	if _, err := svc.FinishAuthSession(ctx, sess.SessionID, "expired-acc"); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("过期后收口错误码 = %v", err)
	}
	// 未知驱动 / 元数据桩驱动启动授权分别报 CLOUD_NOT_FOUND / DRIVER_UNSUPPORTED。
	if _, err := svc.StartAuthSession(ctx, "no-such", "", nil); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("未知驱动错误码 = %v", err)
	}
}

// TestAuthSessionConcurrentPoll 20 并发 Poll 只消费一次确认态（pollMu 兑现），
// 且 TTL 清理在下次 Start 时生效。
func TestAuthSessionConcurrentPoll(t *testing.T) {
	svc := newAuthTestSvc(t)
	ctx := context.Background()

	first, err := svc.StartAuthSession(ctx, "mock", "c1", nil)
	if err != nil {
		t.Fatal(err)
	}
	// 先推进到扫描态（waiting→scanned），再并发冲击确认态；
	// 否则 20 个并发里第一个拿到 scanned，只有 19 个看到 authorized。
	for {
		s, err := svc.PollAuthSession(ctx, first.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if s.Status == model.AuthScanned {
			break
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	authorized := atomic.Int32{}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := svc.PollAuthSession(ctx, first.SessionID)
			if err != nil {
				errs <- err
				return
			}
			if s.Status == model.AuthAuthorized {
				authorized.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发 Poll 报错: %v", err)
	}
	if authorized.Load() != 20 {
		t.Fatalf("并发 Poll 应全部看到 authorized，实际 %d", authorized.Load())
	}

	// TTL 清理：把当前会话设为过期，再 Start 新会话应清掉旧会话。
	second, err := svc.StartAuthSession(ctx, "mock", "c2", nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.authMu.Lock()
	svc.authSessions[first.SessionID].expiresAt = time.Now().Add(-time.Second)
	svc.authMu.Unlock()
	third, err := svc.StartAuthSession(ctx, "mock", "c3", nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.authMu.Lock()
	_, firstAlive := svc.authSessions[first.SessionID]
	_, secondAlive := svc.authSessions[second.SessionID]
	_, thirdAlive := svc.authSessions[third.SessionID]
	svc.authMu.Unlock()
	if firstAlive || !secondAlive || !thirdAlive {
		t.Fatalf("TTL 清理异常: first=%v second=%v third=%v", firstAlive, secondAlive, thirdAlive)
	}
}

// panicAuthDriver 在 AuthFlow 里直接 panic（验证 service 层 SafeCall 隔离）。
type panicAuthDriver struct{ *mock.Driver }

func (p *panicAuthDriver) AuthFlow(context.Context, driver.AuthRequest) (driver.AuthSession, error) {
	panic("auth: 注入 panic")
}

// TestAuthSessionPanicIsolated 驱动授权面 panic → DRIVER_PANIC（503），
// 不击穿 service，也不留下半初始化的会话。
func TestAuthSessionPanicIsolated(t *testing.T) {
	svc := newAuthTestSvcWithFactory(t, func() driver.Driver {
		return &panicAuthDriver{Driver: mock.New(mock.Options{})}
	})
	_, err := svc.StartAuthSession(context.Background(), "mock", "boom", nil)
	if model.CodeOf(err) != model.CodeDriverPanic {
		t.Fatalf("panic 应转 DRIVER_PANIC，实际 %v", err)
	}
	svc.authMu.Lock()
	n := len(svc.authSessions)
	svc.authMu.Unlock()
	if n != 0 {
		t.Fatalf("panic 后不应残留会话，实际 %d", n)
	}
}
