// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_mounts.go —— M3 映射盘七端点（契约 8~14，设计 §5）。
//
// api 层只依赖 MountsAPI 窄接口；424/400/500/503 全部由 model.E 的 codeTable 决定。
package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// defaultMountCacheLimit 是契约 POST /mounts 的 `cacheLimit` 默认值：
// -1 = 跟随全局缓存上限（不是"上限为 0"，那会让挂载盘一个字节都缓存不了）。
const defaultMountCacheLimit int64 = -1

// mountsAPI 返回注入后端；未装配时返回 SYS_NOT_BUILT。
func (s *Server) mountsAPI() (MountsAPI, error) {
	if s == nil || s.opt.MountsAPI == nil {
		return nil, model.ErrNotBuilt.WithMsg("挂载后端未装配")
	}
	return s.opt.MountsAPI, nil
}

// handleListMounts 实现 GET /mounts（契约 8）。
func (s *Server) handleListMounts(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err == nil {
		var rows []model.Mount
		rows, err = api.List(r.Context())
		if err == nil {
			if rows == nil {
				rows = []model.Mount{}
			}
			WriteOK(w, r, rows)
			return
		}
	}
	WriteError(w, r, err)
}

// handleCreateMount 实现 POST /mounts（契约 9）。
//
// 契约 required 只有 [cloudPath, driveLetter]，accountId **不是**必填项：
// 缺省时从 cloudPath 的第二段推导（虚拟路径形如 `/drive/account/rel...`）。
// 三种情形：
//   - 只给 cloudPath（可解析）→ 用推导出的账号；
//   - 同时给了 accountId 且与推导值冲突 → 400 PARAM_INVALID（绝不"猜一个"静默覆盖）；
//   - cloudPath 不可解析成虚拟路径、又没给 accountId → 400 PARAM_INVALID
//     （无从推导就直说，不把空 accountId 放行到后端变成更难懂的报错）。
func (s *Server) handleCreateMount(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req MountCreateReq
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	req.CloudPath = strings.TrimSpace(req.CloudPath)
	req.DriveLetter = strings.TrimSpace(req.DriveLetter)
	req.AccountID = strings.TrimSpace(req.AccountID)
	if req.CloudPath == "" || req.DriveLetter == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "cloudPath 与 driveLetter 必填"))
		return
	}
	accountID, relPath, err := normalizeMountTarget(req.AccountID, req.CloudPath)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	req.AccountID = accountID
	req.CloudPath = relPath
	// 契约 default: true —— 省略 autoMount 必须落成 true（Go bool 零值 false 正好相反）。
	// 在 handler 里归一，而不是留给后端：这样任何 MountsAPI 实现拿到的都是已生效的值。
	if req.AutoMount == nil {
		autoMount := true
		req.AutoMount = &autoMount
	}
	// 契约 default: -1 —— 省略 cacheLimit 表示"跟随全局上限"，不是"上限 0"。
	if req.CacheLimit == nil {
		inheritLimit := defaultMountCacheLimit
		req.CacheLimit = &inheritLimit
	}
	row, err := api.Create(r.Context(), req)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.auditWrite(r, model.AuditMountCreate, row.ID,
		fmt.Sprintf("account=%s letter=%s mode=%s", row.AccountID, row.DriveLetter, row.Mode))
	writeJSONStatus(w, r, http.StatusCreated, row)
}

// normalizeMountTarget 决定这次创建用「哪个账号 + 账号内哪条相对路径」。
//
// 显式 accountId 优先；缺省时从 cloudPath 推导（第二段）。两者都给则必须一致。
// 为什么不"以 cloudPath 为准"直接覆盖显式 accountId：用户选了账号 A、却粘了一条
// 账号 B 的路径时，静默按 B 建挂载会得到一个"名字是 A、内容是 B"的映射盘。
//
// cloudPath 的两种合法形态：
//   - 虚拟路径 `/drive/account/rel...` → 账号取第二段，落库的是 rel（mounts.cloud_rel_path
//     按 model.ValidateCloudRelPath 不得以 "/" 开头，账号根是 ""）；
//   - 账号内相对路径（如 UI 传的 `/docs`）→ 解析不出账号段，必须显式给 accountId，
//     落库原样保留（既有行为，不擅自改写用户输入）。
func normalizeMountTarget(explicit, cloudPath string) (accountID, relPath string, err error) {
	cp, parseErr := model.ParseCloudPath(cloudPath)
	if parseErr != nil {
		if explicit != "" {
			return explicit, cloudPath, nil
		}
		return "", "", model.Wrap(model.CodeParamInvalid, parseErr,
			"无法从 cloudPath %q 推导账号，请显式提供 accountId 或使用 /drive/account/rel 形式的虚拟路径",
			cloudPath)
	}
	if explicit != "" && explicit != cp.Account {
		return "", "", model.E(model.CodeParamInvalid,
			"accountId %q 与 cloudPath %q 推导出的账号 %q 不一致", explicit, cloudPath, cp.Account)
	}
	return cp.Account, cp.RelPath, nil
}

// handleMountLetters 实现 GET /mounts/letters（契约 10，无 4xx 错误面）。
// 响应 data 是 `{used: []string, available: []string}`：两者空时必须是 [] 不是 null。
func (s *Server) handleMountLetters(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err == nil {
		var view *LetterView
		view, err = api.Letters(r.Context())
		if err == nil {
			if view == nil {
				view = &LetterView{}
			}
			// 后端可能返回 nil 切片（合法但会序列化成 null），这里统一补成 []。
			if view.Used == nil {
				view.Used = []string{}
			}
			if view.Available == nil {
				view.Available = []string{}
			}
			WriteOK(w, r, view)
			return
		}
	}
	WriteError(w, r, err)
}

// handlePatchMount 实现 PATCH /mounts/{mountId}（契约 11）。
func (s *Server) handlePatchMount(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "mountId")
	if id == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 mountId"))
		return
	}
	var req MountPatchReq
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	row, err := api.Patch(r.Context(), id, req)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, row)
}

// handleDeleteMount 实现 DELETE /mounts/{mountId}（契约 12）。
func (s *Server) handleDeleteMount(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "mountId")
	if id == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 mountId"))
		return
	}
	purge := false
	if raw := queryParam(r, "purgeCache"); raw != "" {
		purge, err = strconv.ParseBool(raw)
		if err != nil {
			WriteError(w, r, model.Wrap(model.CodeParamInvalid, err, "purgeCache 不是布尔值"))
			return
		}
	}
	res, err := api.Delete(r.Context(), id, purge)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.auditWrite(r, model.AuditMountDelete, id, fmt.Sprintf("purgeCache=%v", purge))
	WriteOK(w, r, res)
}

// handleMount 实现 POST /mounts/{mountId}/mount（契约 13）。
func (s *Server) handleMount(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "mountId")
	if id == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 mountId"))
		return
	}
	task, err := api.Mount(r.Context(), id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, task)
}

// handleUnmount 实现 POST /mounts/{mountId}/unmount（契约 14）。
func (s *Server) handleUnmount(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "mountId")
	if id == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 mountId"))
		return
	}
	task, err := api.Unmount(r.Context(), id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, task)
}
