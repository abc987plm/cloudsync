// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_auth_test.go：授权会话端点端到端（Envelope/traceId/敏感面/错误映射）。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/alist189dual"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// authFlowFakeDriver 是 API 层的扫码 fake（mock 账号创建 + 快照脚本轮询）。
type authFlowFakeDriver struct {
	*mock.Driver
	tr    *alist189dual.SnapshotQRTransport
	flows map[string]*alist189dual.QRSession
}

func (f *authFlowFakeDriver) AuthFlow(ctx context.Context, req driver.AuthRequest) (driver.AuthSession, error) {
	sess, err := f.tr.CreateSession(ctx)
	if err != nil {
		return driver.AuthSession{}, err
	}
	f.flows[sess.Token] = sess
	return driver.AuthSession{
		SessionID: sess.Token, QRImagePNG: sess.ImagePNG, QRContent: sess.Content,
		ExpiresAt: sess.ExpiresAt, Status: model.AuthPending,
	}, nil
}

func (f *authFlowFakeDriver) PollAuth(ctx context.Context, id string) (driver.AuthSession, error) {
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
		out.Status = model.AuthAuthorized
		out.Credentials = map[string]string{"user": "qr-user", "pass": "qr-pass"}
		out.Nickname = "扫码昵称"
	case alist189dual.QRExpired:
		out.Status = model.AuthExpired
	}
	return out, nil
}

func authFlowDescriptor() driver.Descriptor {
	desc := mock.Descriptor()
	desc.Meta.AuthKinds = []model.AuthKind{model.AuthKindQRCode}
	desc.Factory = func() driver.Driver {
		return &authFlowFakeDriver{
			Driver: mock.New(mock.Options{}),
			tr:     alist189dual.NewSnapshotQRTransport(),
			flows:  map[string]*alist189dual.QRSession{},
		}
	}
	return desc
}

// TestAuthSessionEndpoints 覆盖：启动 → 轮询三步 → POST /accounts 收口 →
// 会话消费后 404；未知驱动/未知会话 404；未授权收口 401；过期 401；
// 响应无凭证字段与 PNG 原文；Envelope/traceId 全链路。
func TestAuthSessionEndpoints(t *testing.T) {
	a := newHarness(t, harnessOptions{authFlow: true})

	// ① 启动会话。
	rec := a.do(http.MethodPost, "/api/v1/auth/sessions", map[string]any{
		"driveId": "mock", "alias": "qr-acc", "extra": map[string]string{},
	})
	data := a.mustStatus(rec, http.StatusOK)
	if env := decodeEnvelope(t, rec.Body.String()); env.TraceID == "" || env.Code != float64(0) {
		t.Fatalf("响应 Envelope 异常: %+v", env)
	}
	for _, forbidden := range []string{`"credentials"`, `"cookie"`, `"qrImagePng"`, `qr-user`, `qr-pass`} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("启动响应泄漏敏感字段 %s: %s", forbidden, data)
		}
	}
	var start struct {
		SessionID   string `json:"sessionId"`
		QRContent   string `json:"qrContent"`
		QRPngBase64 string `json:"qrPngBase64"`
		Status      string `json:"status"`
		ExpiresAt   int64  `json:"expiresAt"`
	}
	if err := json.Unmarshal(data, &start); err != nil {
		t.Fatalf("会话响应解析失败: %v\n%s", err, data)
	}
	if start.SessionID == "" || start.QRPngBase64 == "" || start.Status != "pending" || start.ExpiresAt == 0 {
		t.Fatalf("会话视图异常: %+v", start)
	}
	// qrPngBase64 是 base64，不含 PNG 二进制原文。
	if strings.Contains(string(data), "\x89PNG") {
		t.Fatal("响应包含 PNG 二进制原文")
	}

	// ② 轮询三步：pending → scanned → authorized（终态幂等）。
	want := []string{"pending", "scanned", "authorized"}
	for i, status := range want {
		rec = a.do(http.MethodGet, "/api/v1/auth/sessions/"+start.SessionID, nil)
		data = a.mustStatus(rec, http.StatusOK)
		var v struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(data, &v)
		if v.Status != status {
			t.Fatalf("第 %d 次轮询 = %s, 期望 %s", i+1, v.Status, status)
		}
		if strings.Contains(string(data), "qr-user") || strings.Contains(string(data), `"credentials"`) {
			t.Fatalf("轮询响应泄漏凭证: %s", data)
		}
	}

	// ③ POST /accounts 收口（authSessionId，无凭证字段）。
	rec = a.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "qr-acc", "authSessionId": start.SessionID,
	})
	data = a.mustStatus(rec, http.StatusCreated)
	var acc struct {
		ID    string `json:"id"`
		Alias string `json:"alias"`
	}
	if err := json.Unmarshal(data, &acc); err != nil || acc.ID == "" || acc.Alias != "qr-acc" {
		t.Fatalf("授权收口创建账号异常: %v %s", err, data)
	}
	// 凭证落库断言由 service 层 authsession_test 覆盖（Secrets 为 service 私有面）。

	// ④ 会话已消费 → 404。
	if rec = a.do(http.MethodGet, "/api/v1/auth/sessions/"+start.SessionID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("已消费会话 GET = %d", rec.Code)
	}

	// ⑤ 未知驱动 / 未知会话 → 404。
	rec = a.do(http.MethodPost, "/api/v1/auth/sessions", map[string]any{"driveId": "no-such"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知驱动 POST = %d: %s", rec.Code, rec.Body.String())
	}
	if rec = a.do(http.MethodGet, "/api/v1/auth/sessions/no-such", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知会话 GET = %d", rec.Code)
	}

	// ⑥ 未授权收口 → 401 AUTH_INVALID_GRANT。
	rec = a.do(http.MethodPost, "/api/v1/auth/sessions", map[string]any{"driveId": "mock", "alias": "pending-acc"})
	data = a.mustStatus(rec, http.StatusOK)
	var pending struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(data, &pending)
	rec = a.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "pending-acc", "authSessionId": pending.SessionID,
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未授权收口 = %d: %s", rec.Code, rec.Body.String())
	}
	if code, _ := a.env(rec); code != string(model.CodeAuthInvalidGrant) {
		t.Fatalf("未授权收口 code = %v", code)
	}

	// 过期会话 401 映射由 service 层 AUTH_EXPIRED 用例 + WriteError 通用映射覆盖。
}

// TestAuthSessionCSRF 非 GET 请求缺 X-CSD-Request 被中间件拒绝（既有 CSRF 体系）。
func TestAuthSessionCSRF(t *testing.T) {
	a := newHarness(t, harnessOptions{authFlow: true})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/sessions",
		bytes.NewReader([]byte(`{"driveId":"mock"}`)))
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("缺 CSRF 头却成功启动授权会话")
	}
}
