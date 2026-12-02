// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_mounts.go —— M3 映射盘七端点（契约 8~14，设计 §5）。
//
// api 层只依赖 MountsAPI 窄接口；424/400/500/503 全部由 model.E 的 codeTable 决定。
package api

import (
	"net/http"
	"strconv"

	"github.com/cloudsync/drive/internal/model"
)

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
	if req.AccountID == "" || req.CloudPath == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "accountId 与 cloudPath 必填"))
		return
	}
	row, err := api.Create(r.Context(), req)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	writeJSONStatus(w, r, http.StatusCreated, row)
}

// handleMountLetters 实现 GET /mounts/letters（契约 10，无 4xx 错误面）。
func (s *Server) handleMountLetters(w http.ResponseWriter, r *http.Request) {
	api, err := s.mountsAPI()
	if err == nil {
		var view *LetterView
		view, err = api.Letters(r.Context())
		if err == nil {
			if view == nil {
				view = &LetterView{Used: []string{}, Available: []string{}}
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
