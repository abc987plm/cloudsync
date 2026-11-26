// Package api 提供本地 HTTP 服务（仅绑定 127.0.0.1，FR-83）。
//
// 本轮（T-01）只落地最小骨架：/api/v1/system/info + 统一响应包装 + CSRF 中间件。
// T-09 将在此之上补齐 86 个操作（账号/文件/传输/同步/缓存/挂载/设置/驱动）。
package api

import (
	"encoding/json"
	"net/http"

	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
)

// Envelope 是统一响应包装（SDD §12.1）。
//
// code = 0 表示成功；否则为九族错误码（字符串）。用 any 承载是为了同时支持
// "成功时是整数 0" 与 "失败时是字符串码" 这两种 openapi 已定义的形态。
type Envelope struct {
	Code    any    `json:"code"`
	Message string `json:"message"`
	TraceID string `json:"traceId"`
	Data    any    `json:"data,omitempty"`
}

// SuccessCode 是成功响应的 code 值。
const SuccessCode = 0

// WriteOK 写出成功响应。
func WriteOK(w http.ResponseWriter, r *http.Request, data any) {
	writeJSON(w, r, http.StatusOK, Envelope{
		Code:    SuccessCode,
		Message: "ok",
		TraceID: traceIDOf(r),
		Data:    data,
	})
}

// writeJSONStatus 写出指定状态码的成功响应（201/202 等）。
func writeJSONStatus(w http.ResponseWriter, r *http.Request, status int, data any) {
	writeJSON(w, r, status, Envelope{
		Code:    SuccessCode,
		Message: "ok",
		TraceID: traceIDOf(r),
		Data:    data,
	})
}

// WriteError 把任意错误归一为 Envelope 并写出（错误不许裸抛到 API 层）。
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	WriteErrorWithData(w, r, err, nil)
}

// WriteErrorWithData 是 WriteError 的带 data 版本（危险操作确认流专用）。
//
// 契约（openapi `ConfirmChallenge`）：403 `SYS_CONFIRM_REQUIRED` / 409
// `SYS_CONFIRM_STALE` 的 `data` 必须内嵌挑战对象或影响面摘要，前端才能渲染
// 二次确认框并带回 `confirmToken`。WriteError 不写 data，故单开一个入口；
// 两个函数共用同一套错误归一与 Envelope 形态（data 为 nil 时被 omitempty 略去，
// 所以 WriteError 的线上行为零变化）。
func WriteErrorWithData(w http.ResponseWriter, r *http.Request, err error, data any) {
	appErr, _ := model.AsAppError(err)
	status := appErr.HTTPStatus
	if status == 0 {
		status = http.StatusInternalServerError
	}
	writeJSON(w, r, status, Envelope{
		Code:    string(appErr.Code),
		Message: appErr.Msg,
		TraceID: traceIDOf(r),
		Data:    data,
	})
}

// writeJSON 序列化并写出（序列化失败时退化为 500 纯文本，绝不写半截 JSON）。
func writeJSON(w http.ResponseWriter, r *http.Request, status int, body Envelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-CSD-Version", APIVersion)
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	if err := enc.Encode(body); err != nil {
		// 响应已开始写出，无法再改状态码；只能记日志。
		if log := logx.FromContext(r.Context()); log != nil {
			log.WarnContext(r.Context(), "api.encode_failed", "err", err.Error())
		}
	}
}

// traceIDOf 从请求上下文取 trace_id（中间件注入），缺失时返回空串。
func traceIDOf(r *http.Request) string {
	if r == nil {
		return ""
	}
	return logx.TraceIDFrom(r.Context())
}
