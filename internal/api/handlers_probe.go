// SPDX-License-Identifier: AGPL-3.0-or-later
// probe 端点（T-39）：账号探测状态查询与手动触发。
//
// 复用既有响应包装（WriteOK/WriteError）与鉴权/CSRF 体系（server.go 中间件），
// 本文件只做参数解析与 service 调用——业务语义全部在 service/probe.go。
package api

import (
	"net/http"
)

// handleGetProbeStatus 实现 GET /accounts/{id}/probe：
// 返回账号探测记账快照（last probe / 失败计数 / 验证码窗口 / 暂停态）。
func (s *Server) handleGetProbeStatus(w http.ResponseWriter, r *http.Request) {
	view, err := s.svc.ProbeAccountView(r.Context(), pathParam(r, "id"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, view)
}

// handleTriggerProbe 实现 POST /accounts/{id}/probe：
// 手动触发一次探测（trigger=user；singleflight 共享并发触发），
// 响应含本次探测结论（verdict + 错误面，绝不含凭证）。
func (s *Server) handleTriggerProbe(w http.ResponseWriter, r *http.Request) {
	view, err := s.svc.ProbeAccount(r.Context(), pathParam(r, "id"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, view)
}
