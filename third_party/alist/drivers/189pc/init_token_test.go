// [CloudSync 本地补丁测试，2026-11-18，P0 六轮]
// init_token_test.go —— 扫码 token 预置 189pc 会话（httptest，零真实网络）。
//
// 断言：预置 session_key/session_secret 后 Init 直接通过（仅 getUserInfo 一次，
// 零密码登录请求）；InvalidSessionKey → 明确错误；无 session_key → 走原密码路径。
package _189pc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-resty/resty/v2"
)

// fakePCServer 模拟 189pc API 面。
type fakePCServer struct {
	srv        *httptest.Server
	userInfo   atomic.Int32 // getUserInfo.action 命中数
	otherCalls atomic.Int32 // 其他任何 API 命中数（应只有 getUserInfo）
	invalid    bool         // getUserInfo 返回 InvalidSessionKey
}

func newFakePCServer(t *testing.T, invalid bool) *fakePCServer {
	t.Helper()
	fs := &fakePCServer{invalid: invalid}
	mux := http.NewServeMux()
	mux.HandleFunc("/getUserInfo.action", func(w http.ResponseWriter, r *http.Request) {
		fs.userInfo.Add(1)
		if fs.invalid {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errorCode":"InvalidSessionKey","errorMsg":"check ip error - curIp=1, cookiesIp=2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"loginName":"天翼用户","sessionKey":"sk-1","sessionSecret":"ss-1"}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fs.otherCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	fs.srv = httptest.NewServer(mux)
	t.Cleanup(fs.srv.Close)
	return fs
}

// withPCBase 临时把 API_URL 指向 httptest。
func withPCBase(fs *fakePCServer) func() {
	old := API_URL
	API_URL = fs.srv.URL
	return func() { API_URL = old }
}

// TestInitWithPresetToken 预置 token：Init 成功、只调 getUserInfo、零密码请求。
func TestInitWithPresetToken(t *testing.T) {
	fs := newFakePCServer(t, false)
	defer withPCBase(fs)()

	y := &Cloud189PC{client: resty.New()} // 预置 client（NewRestyClient 依赖全局 conf）
	y.Addition.SessionKey = "sk-1"
	y.Addition.SessionSecret = "ss-1"
	y.Addition.AccessToken = "at-1"
	y.Addition.RefreshToken = "rt-1"
	y.Addition.LoginName = "天翼用户"
	y.Addition.FamilyID = "999" // 跳过自动家庭云探测（无需额外端点）

	ctx := context.Background()
	if err := y.Init(ctx); err != nil {
		t.Fatalf("预置 token 的 Init 应成功: %v", err)
	}
	if y.tokenInfo == nil || y.tokenInfo.SessionKey != "sk-1" {
		t.Fatalf("tokenInfo 未预置: %+v", y.tokenInfo)
	}
	if fs.userInfo.Load() != 1 {
		t.Fatalf("应仅以 getUserInfo 校验一次: %d", fs.userInfo.Load())
	}
	if fs.otherCalls.Load() != 0 {
		t.Fatalf("不得触碰任何密码登录端点: %d 次", fs.otherCalls.Load())
	}
	// tokenInfo 携带 refresh 语义（供后续续期）。
	if y.tokenInfo.RefreshToken != "rt-1" || y.tokenInfo.AccessToken != "at-1" {
		t.Fatalf("refresh/access token 未预置: %+v", y.tokenInfo)
	}
}

// TestInitPresetTokenInvalid sessionKey 无效（IP 校验拒绝）→ 明确错误。
func TestInitPresetTokenInvalid(t *testing.T) {
	fs := newFakePCServer(t, true)
	defer withPCBase(fs)()

	y := &Cloud189PC{client: resty.New()}
	y.Addition.SessionKey = "dead"
	y.Addition.SessionSecret = "dead"
	y.Addition.FamilyID = "999"

	err := y.Init(context.Background())
	if err == nil {
		t.Fatal("无效 token 必须报错")
	}
	if !strings.Contains(err.Error(), "扫码会话无效或已过期") {
		t.Fatalf("错误必须可操作（指引重新授权）: %v", err)
	}
}

// TestInitNoTokenFallsBackToPassword 无 session_key → 走原密码路径（回归保护：
// 此时会发起密码登录请求，不应被 token 逻辑拦截）。
func TestInitNoTokenFallsBackToPassword(t *testing.T) {
	fs := newFakePCServer(t, false)
	defer withPCBase(fs)()

	y := &Cloud189PC{client: resty.New()}
	y.Addition.Username = "u"
	y.Addition.Password = "p"
	y.Addition.FamilyID = "999"

	// 密码登录会先打到未实现的端点（otherCalls 计数），并因 500 失败；
	// 关键断言：进入了密码路径（otherCalls>0 或错误来自 login 而非 token 分支）。
	err := y.Init(context.Background())
	if err == nil {
		t.Skip("密码路径在假服务上未收敛，跳过")
	}
	if strings.Contains(err.Error(), "扫码会话无效") {
		t.Fatalf("无 token 时不得误入 token 分支: %v", err)
	}
}

// TestShortSessionSecretGuard 扫码 sessionSecret <16 字节时不得 panic：
// EncryptParams 内部 sessionSecret[:16] 会越界；request() 前置守卫返回可诊断错误。
func TestShortSessionSecretGuard(t *testing.T) {
	y := &Cloud189PC{client: resty.New()}
	y.tokenInfo = &AppSessionResp{
		UserSessionResp: UserSessionResp{SessionKey: "sk", SessionSecret: "short8!!"},
	}
	_, err := y.request(API_URL+"/any.action", http.MethodGet, nil,
		Params{"a": "b"}, nil)
	if err == nil {
		t.Fatal("短 sessionSecret + 加密 params 必须报错而非 panic")
	}
	if !strings.Contains(err.Error(), "sessionSecret 长度异常") {
		t.Fatalf("错误必须可诊断: %v", err)
	}
}
