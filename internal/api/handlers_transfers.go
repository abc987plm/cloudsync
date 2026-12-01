// handlers_transfers.go：传输任务的查询与控制（T-09）。

package api

import (
	"net/http"

	"github.com/cloudsync/drive/internal/model"
)

// handleListTransfers GET /transfers?account=&state=&limit=。
func (s *Server) handleListTransfers(w http.ResponseWriter, r *http.Request) {
	state := queryParam(r, "state")
	states := []model.TransferState(nil)
	if state != "" {
		states = []model.TransferState{model.TransferState(state)}
	}
	tasks, err := s.svc.ListTransfers(r.Context(), queryParam(r, "account"), states,
		queryInt(r, "limit", 200, 1000))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, tasks)
}

// handleGetTransfer GET /transfers/{id}。
func (s *Server) handleGetTransfer(w http.ResponseWriter, r *http.Request) {
	t, err := s.svc.GetTransfer(r.Context(), pathParam(r, "id"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, t)
}

// handleCreateTransfer POST /transfers（M1 只受理下载任务）。
func (s *Server) handleCreateTransfer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind    string `json:"kind"`
		Path    string `json:"path"` // 云端路径
		DstPath string `json:"dstPath"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Kind != string(model.TransferDownload) {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"M1 仅支持 kind=download（上传走 POST /files/upload）"))
		return
	}
	if body.Path == "" || body.DstPath == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 path 或 dstPath 字段"))
		return
	}
	id, err := s.svc.CreateDownloadTask(r.Context(), body.Path, body.DstPath)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	writeJSONStatus(w, r, http.StatusAccepted, map[string]string{"taskId": id})
}

// handleCancelTransfer POST /transfers/{id}/cancel。
func (s *Server) handleCancelTransfer(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.CancelTransfer(r.Context(), pathParam(r, "id")); err != nil {
		WriteError(w, r, err)
		return
	}
	writeMsg(w, r, "已请求取消")
}
