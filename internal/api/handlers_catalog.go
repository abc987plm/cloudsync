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
	"context"
	"net/http"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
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

// driverDetailPageSize 是"按 driveId 精确取一条"时的翻页步长。
//
// 用目录接口本身翻页查找而不是另建一套驱动元数据查询：目录是**唯一**的驱动
// 视图装配点（restrictedBadge/throttleVerdict/许可证都在那里预计算），
// 详情页另起一套必然漂移——哪天目录加了字段，详情页会安静地少一块。
const driverDetailPageSize = 200 // = service.CatalogMaxLimit

// findCatalogDriver 在驱动目录里按 driveId 精确取一条；不存在返回 (nil, nil)。
func (s *Server) findCatalogDriver(ctx context.Context, driveID string) (*service.CatalogDriver, error) {
	if driveID == "" {
		return nil, model.E(model.CodeParamInvalid, "缺少 driveId")
	}
	for offset := 0; ; {
		page, err := s.svc.DriverCatalog(ctx, "", "", offset, driverDetailPageSize)
		if err != nil {
			return nil, err
		}
		for i := range page.Drivers {
			if page.Drivers[i].ID == driveID {
				hit := page.Drivers[i]
				return &hit, nil
			}
		}
		offset += len(page.Drivers)
		if !page.HasMore || len(page.Drivers) == 0 {
			return nil, nil
		}
	}
}

// handleGetDriver 实现 GET /drivers/{driveId}（驱动详情）。
//
// driveId 是**驱动类型 id**（mock/189pc/aliyun…），不是账号 id——
// 账号详情走 /accounts/{id}，两者不能混。
func (s *Server) handleGetDriver(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	driveID := pathParam(r, "driveId")
	d, err := s.findCatalogDriver(r.Context(), driveID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if d == nil {
		// CLOUD_NOT_FOUND = 404（与"驱动未知"的既有口径一致）。
		WriteError(w, r, model.E(model.CodeCloudNotFound, "未知驱动: %s", driveID))
		return
	}
	WriteOK(w, r, d)
}

// handleGetDriverCapabilities 实现 GET /drivers/{driveId}/capabilities。
//
// 数据源就是能力矩阵的单行切片（Registry.Matrix 按 tier → id 稳定序），
// 返回结构与矩阵项里的 `caps` **完全同形**（model.Capability 直出），
// 不新造 schema：矩阵页与详情页读同一个对象，UI 才不会出现两种口径。
func (s *Server) handleGetDriverCapabilities(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	driveID := pathParam(r, "driveId")
	if driveID == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 driveId"))
		return
	}
	for _, row := range s.svc.Registry().Matrix() {
		if row.ID == driveID {
			WriteOK(w, r, row.Caps)
			return
		}
	}
	WriteError(w, r, model.E(model.CodeCloudNotFound, "未知驱动: %s", driveID))
}
