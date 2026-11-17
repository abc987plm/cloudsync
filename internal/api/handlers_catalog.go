// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_catalog.go：T-40 驱动目录 / 能力矩阵 / 合规来源 / 账号空间端点。
//
// 端点面（openapi 变更清单随任务报告提交架构师）：
//
//	GET /drivers                     目录（q/category/offset/limit 分页，
//	                                 服务端预计算 restrictedBadge/throttleVerdict）
//	GET /drivers/capability-matrix   能力矩阵（注册表 Matrix 的直出）
//	GET /compliance/source           合规来源台账（关于页三处源码入口的数据源）
//	GET /accounts/{id}/spaces        账号并列根（多空间账号页 + mount 只读判定）
//
// 全部走既有响应包装（WriteOK/WriteError）与 CSRF 中间件（GET 默认豁免）。
package api

import (
	"net/http"

	"github.com/cloudsync/drive/internal/model"
)

// handleListDrivers 实现 GET /drivers（驱动目录，服务端分页首屏 ≤50）。
func (s *Server) handleListDrivers(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	page, err := s.svc.DriverCatalog(r.Context(),
		queryParam(r, "q"), queryParam(r, "category"),
		queryInt(r, "offset", 0, 1000000),
		queryInt(r, "limit", 0, 1000))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, page)
}

// handleCapabilityMatrix 实现 GET /drivers/capability-matrix
// （能力矩阵对比：tier → id 稳定序，无账号上下文即可渲染）。
func (s *Server) handleCapabilityMatrix(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	WriteOK(w, r, map[string]any{
		"drivers": s.svc.Registry().Matrix(),
		"count":   s.svc.Registry().Count(),
	})
}

// handleComplianceSource 实现 GET /compliance/source
// （注册表 Provenance 与 driver_sources 表的双读合并；关于页源码入口）。
func (s *Server) handleComplianceSource(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	view, err := s.svc.ComplianceSources(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, view)
}

// handleAccountSpaces 实现 GET /accounts/{id}/spaces
// （多空间账号页：并列根 + 只读态 + mount 模式判定）。
func (s *Server) handleAccountSpaces(w http.ResponseWriter, r *http.Request) {
	view, err := s.svc.AccountSpaces(r.Context(), pathParam(r, "id"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, view)
}
