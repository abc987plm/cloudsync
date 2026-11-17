// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_auth.go：授权会话端点（docs/openapi.yaml L370-435 既有契约）。
//
//	POST /auth/sessions             启动会话（扫码/Cookie/凭据校验）
//	GET  /auth/sessions/{sessionId} 单步推进 + 查询状态
//
// 账号创建复用既有 POST /accounts（body.authSessionId 契约已存在），
// 不新增端点。凭证与二维码 PNG 原文均不出现在响应里：PNG 按 openapi 语义
// 编成裸 base64 的 qrPngBase64 字段（UI 侧自行拼 "data:image/png;base64,"
// 前缀，schema 零改动），Credentials map 由 service 内部交给
// CreateAccount 经 DPAPI 落库。
package api

import (
	"encoding/base64"
	"net/http"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// authSessionCreateBody 是 POST /auth/sessions 的请求体（openapi 逐字对齐）。
type authSessionCreateBody struct {
	DriveID string            `json:"driveId"`
	Alias   string            `json:"alias,omitempty"`
	Extra   map[string]string `json:"extra,omitempty"`
}

// authSessionView 是 AuthSession 的对外视图（openapi AuthSession + GET 状态）。
type authSessionView struct {
	SessionID   string `json:"sessionId"`
	QRPngBase64 string `json:"qrPngBase64,omitempty"`
	QRContent   string `json:"qrContent,omitempty"`
	ExpiresAt   int64  `json:"expiresAt"` // Unix 毫秒
	Status      string `json:"status"`
	Nickname    string `json:"nickname,omitempty"`
}

// handleCreateAuthSession 实现 POST /auth/sessions。
func (s *Server) handleCreateAuthSession(w http.ResponseWriter, r *http.Request) {
	var body authSessionCreateBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.DriveID == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 driveId"))
		return
	}
	sess, err := s.svc.StartAuthSession(r.Context(), body.DriveID, body.Alias, body.Extra)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, toAuthSessionView(sess, s.svc.AuthSessionQRPng(sess.SessionID)))
}

// handleGetAuthSession 实现 GET /auth/sessions/{sessionId}
// （每次请求推进一步；终态幂等返回，不重复消费凭证）。
func (s *Server) handleGetAuthSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.svc.PollAuthSession(r.Context(), pathParam(r, "sessionId"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, toAuthSessionView(sess, nil))
}

// toAuthSessionView 组装安全视图（无 Credentials / QRImagePNG 原文）。
func toAuthSessionView(sess *driver.AuthSession, png []byte) authSessionView {
	v := authSessionView{
		SessionID: sess.SessionID,
		QRContent: sess.QRContent,
		ExpiresAt: sess.ExpiresAt.UnixMilli(),
		Status:    string(sess.Status),
		Nickname:  sess.Nickname,
	}
	if len(png) > 0 {
		v.QRPngBase64 = base64.StdEncoding.EncodeToString(png)
	}
	return v
}
