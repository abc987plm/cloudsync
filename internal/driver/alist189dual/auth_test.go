// SPDX-License-Identifier: AGPL-3.0-or-later
// auth_test.go —— 扫码会话编排测试（验收① 快照/录制层的 httptest 回放）。
package alist189dual

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// snapshotServer 把 docs/api-snapshots/189 的录制响应挂到 httptest（回放）。
// 脚本 = 轮询状态的响应序列（与快照文件逐字对应）。
type snapshotServer struct {
	srv      *httptest.Server
	polls    atomic.Int32
	creates  atomic.Int32
	script   []string // 轮询响应体序列
	seq      atomic.Int32
	expireAt atomic.Int64 // 非 0 时轮询返回过期
}

func newSnapshotServer(t *testing.T, script []string) *snapshotServer {
	t.Helper()
	s := &snapshotServer{script: script}
	mux := http.NewServeMux()
	// 快照端点 1：POST /api/logbox/oauth2/qrcodeGenerated.do（生成二维码）。
	mux.HandleFunc("/api/logbox/oauth2/qrcodeGenerated.do", func(w http.ResponseWriter, _ *http.Request) {
		s.creates.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"0","data":{"qrCodeToken":"tok-1","qrCodeContent":"https://open.e.189.cn/qr?token=tok-1"}}`))
	})
	// 快照端点 2：POST /api/logbox/oauth2/getQRCodeStatus.do（轮询状态）。
	mux.HandleFunc("/api/logbox/oauth2/getQRCodeStatus.do", func(w http.ResponseWriter, _ *http.Request) {
		i := int(s.seq.Add(1)) - 1
		w.Header().Set("Content-Type", "application/json")
		if s.expireAt.Load() != 0 {
			_, _ = w.Write([]byte(snapQRExpired))
			return
		}
		if i >= len(s.script) {
			_, _ = w.Write([]byte(snapQRWaiting))
			return
		}
		_, _ = w.Write([]byte(s.script[i]))
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// replayTransport 是打真 httptest 服务器的 QRTransport（回放层）。
type replayTransport struct{ s *snapshotServer }

func (r replayTransport) CreateSession(_ context.Context) (*QRSession, error) {
	resp, err := r.s.srv.Client().PostForm(r.s.srv.URL+"/api/logbox/oauth2/qrcodeGenerated.do", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		Data struct {
			QRCodeToken   string `json:"qrCodeToken"`
			QRCodeContent string `json:"qrCodeContent"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return &QRSession{
		Token:     body.Data.QRCodeToken,
		ImagePNG:  []byte{0x89, 'P', 'N', 'G'},
		Content:   body.Data.QRCodeContent,
		ExpiresAt: time.Now().Add(QRSessionTimeout),
	}, nil
}

func (r replayTransport) Poll(_ context.Context, _ string) (*QRPollResult, error) {
	r.s.polls.Add(1)
	resp, err := r.s.srv.Client().PostForm(r.s.srv.URL+"/api/logbox/oauth2/getQRCodeStatus.do", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		Result   string `json:"result"`
		NickName string `json:"nickName"`
		Data     struct {
			QRCodeStatus string            `json:"qrCodeStatus"`
			Cookie       map[string]string `json:"cookie"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	res := &QRPollResult{Status: QRStatus(body.Data.QRCodeStatus), Cookies: body.Data.Cookie, Nickname: body.NickName}
	if res.Status == QRConfirmed && len(res.Cookies) == 0 {
		// 确认成功但快照里 Cookie 为脱敏占位 → 回放层补齐必需键
		//（真实 Cookie 由生产传输层从 redirectUrl 的 Set-Cookie 提取）。
		res.Cookies = map[string]string{QRCookieKey: "replay-session"}
	}
	return res, nil
}

// TestQRFlowReplayAcceptWithin90s 验收①：扫码会话回放——waiting → scanned → confirmed，
// 轮询节奏（快照驱动）与会话产物（Cookie 必需字段 / 昵称 / 刷新计数 0）符合 §5.3.4 M6。
func TestQRFlowReplayAcceptWithin90s(t *testing.T) {
	s := newSnapshotServer(t, []string{snapQRWaiting, snapQRScanned, snapQRConfirmed})
	res, err := RunQRSession(context.Background(), replayTransport{s},
		2*time.Millisecond, QRSessionTimeout, nil) // 测试用 2ms 轮询（真实 2s 由常量约定）
	if err != nil {
		t.Fatalf("扫码编排失败: %v", err)
	}
	if res.Cookies[QRCookieKey] == "" {
		t.Fatalf("确认成功必须携带必需 Cookie %s", QRCookieKey)
	}
	if res.Nickname == "" {
		t.Fatalf("确认成功应回填昵称")
	}
	if res.RefreshedCount != 0 {
		t.Fatalf("一次扫码成功不应刷新二维码: %d", res.RefreshedCount)
	}
	if res.Elapsed > QRAcceptDeadline {
		t.Fatalf("验收耗时 %s 应 ≤ %s（UAT-21 口径）", res.Elapsed, QRAcceptDeadline)
	}
	// 轮询次数 = 快照脚本长度（waiting/scanned/confirmed 各一次）。
	if n := s.polls.Load(); n < 3 {
		t.Fatalf("轮询次数 = %d, 期望 ≥3", n)
	}
	if n := s.creates.Load(); n != 1 {
		t.Fatalf("会话建立 = %d 次, 期望 1", n)
	}
}

// TestQRFlowExpiredRefresh 二维码过期（QRExpired）→ 自动刷新一次并继续到成功。
func TestQRFlowExpiredRefresh(t *testing.T) {
	s := newSnapshotServer(t, []string{snapQRWaiting, snapQRExpired, snapQRScanned, snapQRConfirmed})
	res, err := RunQRSession(context.Background(), replayTransport{s},
		2*time.Millisecond, QRSessionTimeout, nil)
	if err != nil {
		t.Fatalf("刷新后编排失败: %v", err)
	}
	if res.RefreshedCount != 1 {
		t.Fatalf("二维码过期应刷新 1 次, 实际 %d", res.RefreshedCount)
	}
	if n := s.creates.Load(); n != 2 {
		t.Fatalf("会话建立 = %d 次, 期望 2（初始 + 刷新）", n)
	}
}

// TestQRFlowTimeout 120s 超时上限（§5.3.4 M6）：一直 waiting → 会话超时报错。
func TestQRFlowTimeout(t *testing.T) {
	s := newSnapshotServer(t, []string{snapQRWaiting})
	_, err := RunQRSession(context.Background(), replayTransport{s},
		2*time.Millisecond, 30*time.Millisecond, nil) // 测试压缩超时窗
	if err == nil {
		t.Fatalf("超窗应报错")
	}
	ae, ok := model.AsAppError(err)
	if !ok || ae.Code != model.CodeAuthExpired {
		t.Fatalf("超时错误码 = %v, 期望 AUTH_EXPIRED", err)
	}
}

// TestQRFlowCancel ctx 取消立即返回（探测循环/HTTP 请求均可中断）。
func TestQRFlowCancel(t *testing.T) {
	s := newSnapshotServer(t, []string{snapQRWaiting})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := RunQRSession(ctx, replayTransport{s}, 2*time.Millisecond, QRSessionTimeout, nil)
	if err == nil {
		t.Fatalf("已取消的 ctx 应立即返回错误")
	}
}

// TestCookieValidation Cookie 必需字段校验（M6「Cookie 串必需字段校验」）。
func TestCookieValidation(t *testing.T) {
	// ① 确认成功但缺必需字段 → 拒绝接入（宁可失败不留假在线账号）。
	bad := &stubConfirm{cookies: map[string]string{"OTHER": "x"}}
	if _, err := RunQRSession(context.Background(), bad, time.Millisecond, time.Second, nil); err == nil {
		t.Fatalf("缺 %s 的 Cookie 应被拒绝", QRCookieKey)
	}
	// ② 粘贴 Cookie 串路径：缺必需字段同样拒绝。
	if _, err := ValidateCookieString("SESSION_TOKEN=abc; OTHER=x"); err == nil {
		t.Fatalf("Cookie 串缺 %s 应被拒绝", QRCookieKey)
	}
	// ③ 合法 Cookie 串解析往返。
	cookies, err := ValidateCookieString("COOKIE_LOGIN_USER=u1; E_INVITE_TGID=t1")
	if err != nil || cookies[QRCookieKey] != "u1" {
		t.Fatalf("合法 Cookie 串应通过: %v %v", cookies, err)
	}
	round := ParseCookieString(SerializeCookieString(cookies))
	if round[QRCookieKey] != "u1" || round["E_INVITE_TGID"] != "t1" {
		t.Fatalf("Cookie 串序列化/解析往返不一致: %v", round)
	}
}

// stubConfirm 是自定义 Cookie 集合的固定确认传输（校验反例）。
type stubConfirm struct{ cookies map[string]string }

func (s *stubConfirm) CreateSession(context.Context) (*QRSession, error) {
	return &QRSession{Token: "t"}, nil
}

func (s *stubConfirm) Poll(context.Context, string) (*QRPollResult, error) {
	return &QRPollResult{Status: QRConfirmed, Cookies: s.cookies, Nickname: "n"}, nil
}

// TestInitCookiePreValidation 粘贴 Cookie 路径的 Init 预校验（P0）：
// 缺 COOKIE_LOGIN_USER 时必须给出 AUTH_INVALID_GRANT + 明确字段名，
// 而不是两个协议握手都失败后的笼统「请重新授权」。
func TestInitCookiePreValidation(t *testing.T) {
	d := New(Options{}) // 无工厂：预校验必须先于握手
	err := d.Init(context.Background(), model.AccountConfig{
		AccountID:   "acc-cookie-bad",
		Credentials: map[string]string{"cookie": "SESSION_TOKEN=abc; OTHER=x"},
	})
	if model.CodeOf(err) != model.CodeAuthInvalidGrant {
		t.Fatalf("应返回 AUTH_INVALID_GRANT: code=%v err=%v", model.CodeOf(err), err)
	}
	if !strings.Contains(err.Error(), QRCookieKey) {
		t.Fatalf("报错必须点名缺失字段 %s: %v", QRCookieKey, err)
	}

	// 合法 Cookie 串通过预校验（随后因无工厂落入握手失败，证明预校验放行）。
	err = d.Init(context.Background(), model.AccountConfig{
		AccountID:   "acc-cookie-ok",
		Credentials: map[string]string{"cookie": "COOKIE_LOGIN_USER=u1"},
	})
	if model.CodeOf(err) == model.CodeAuthInvalidGrant {
		t.Fatalf("合法 Cookie 不应被预校验拒绝: %v", err)
	}
}

// TestValidateQRCookiesTable 会话 Cookie 双键放宽（P0 三轮）：
// SSON（新版）/ COOKIE_LOGIN_USER（旧版）任一即通过；都缺报错点名字段。
func TestValidateQRCookiesTable(t *testing.T) {
	cases := []struct {
		name    string
		cookies map[string]string
		wantOK  bool
	}{
		{"仅SSON_新版", map[string]string{"SSON": "s-1", "LT": "lt"}, true},
		{"仅COOKIE_LOGIN_USER_旧版", map[string]string{"COOKIE_LOGIN_USER": "u-1"}, true},
		{"两者都有", map[string]string{"SSON": "s", "COOKIE_LOGIN_USER": "u"}, true},
		{"都缺", map[string]string{"GUID": "g", "JSESSIONID": "j"}, false},
		{"空集合", map[string]string{}, false},
		{"值为空视同缺失", map[string]string{"SSON": "", "COOKIE_LOGIN_USER": ""}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateQRCookies(tc.cookies)
			if tc.wantOK && err == nil {
				return
			}
			if !tc.wantOK && err == nil {
				t.Fatal("应拒绝")
			}
			if tc.wantOK && err != nil {
				t.Fatalf("应通过: %v", err)
			}
			// 缺会话字段的错误必须点名两个候选键（用户可操作提示）。
			if len(tc.cookies) > 0 {
				msg := err.Error()
				for _, k := range QRCookieKeys {
					if !strings.Contains(msg, k) {
						t.Fatalf("错误未点名候选键 %s: %v", k, msg)
					}
				}
			}
			if model.CodeOf(err) != model.CodeAuthInvalidGrant {
				t.Fatalf("错误码应为 AUTH_INVALID_GRANT: %v", model.CodeOf(err))
			}
		})
	}
}

// TestSessionCookieKey SSON 优先命中（优先级序）。
func TestSessionCookieKey(t *testing.T) {
	k, ok := SessionCookieKey(map[string]string{"SSON": "s", "COOKIE_LOGIN_USER": "u"})
	if !ok || k != "SSON" {
		t.Fatalf("应优先命中 SSON: key=%q ok=%v", k, ok)
	}
}
