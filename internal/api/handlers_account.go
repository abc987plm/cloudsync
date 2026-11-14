// handlers_account.go：账号 CRUD 与连通性测试（T-09）。

package api

import (
	"net/http"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
)

// handleListDrivers GET /drivers（账号添加页的驱动目录）。
func (s *Server) handleListDrivers(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	WriteOK(w, r, s.svc.ListDrivers())
}

// handleListAccounts GET /accounts。
func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accs, err := s.svc.ListAccounts(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, accs)
}

// handleCreateAccount POST /accounts。
func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req service.AccountRequest
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	acc, err := s.svc.CreateAccount(r.Context(), req)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	writeJSONStatus(w, r, http.StatusCreated, acc)
}

// handleGetAccount GET /accounts/{id}。
func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	acc, err := s.svc.GetAccount(r.Context(), pathParam(r, "id"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, acc)
}

// handleUpdateAccount PATCH /accounts/{id}。
func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	var req service.AccountRequest
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	acc, err := s.svc.UpdateAccount(r.Context(), pathParam(r, "id"), req)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, acc)
}

// handleDeleteAccount DELETE /accounts/{id}。
func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.DeleteAccount(r.Context(), pathParam(r, "id")); err != nil {
		WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTestAccount POST /accounts/{id}/test。
func (s *Server) handleTestAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.TestAccount(r.Context(), pathParam(r, "id")); err != nil {
		WriteError(w, r, err)
		return
	}
	writeMsg(w, r, "连接正常")
}
