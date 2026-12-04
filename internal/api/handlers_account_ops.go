// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_account_ops.go：账号/驱动的四个"动作型"端点（B 组 T-41）。
//
// 端点面（B4–B7）：
//
//	GET  /accounts/{id}/quota           配额（含 spaceId 回显；不支持 → 501）
//	POST /accounts/{id}/reauthorize     用授权会话替换凭证（含驱动缓存失效）
//	POST /accounts/{id}/diagnose        189 凭证深度诊断（同一账号 30s 内限一次）
//	POST /drivers/{driveId}/reset-breaker  重置该驱动所有实例的熔断器
//
// 四个端点都只做「参数解析 + 服务层调用 + 错误码映射」，业务语义在
// service/accountops.go 与 service/diag189.go（这两处才是判据的唯一定义）。
package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// ---- B4 GET /accounts/{id}/quota ----

// handleAccountQuota 实现 GET /accounts/{id}/quota。
//
// 契约要求响应里带 `spaceId`：多空间账号下"这条配额属于哪个空间"必须由服务端
// 说清楚，前端猜错就会把家庭空间用量显示成个人空间。
//
// **不支持配额 ≠ 配额为零**：驱动返回 model.ErrUnsupported 时映射 501（服务端
// 不支持该功能），而不是 200 + 全零。后者会让界面显示"0 / 0"，用户会以为网盘
// 被清空了——这是假数字，比缺字段危险得多。
func (s *Server) handleAccountQuota(w http.ResponseWriter, r *http.Request) {
	view, err := s.svc.QuotaForAccount(r.Context(), pathParam(r, "id"), queryParam(r, "spaceId"))
	if err != nil {
		WriteError(w, r, unsupportedTo501(err, "该驱动不支持配额查询（不是配额为 0）"))
		return
	}
	WriteOK(w, r, view)
}

// unsupportedTo501 把"驱动不支持该能力"（DRIVER_UNSUPPORTED）重映射成 501。
//
// 为什么只改状态码、不改错误码：错误码表是全局契约（前端按码分支、单测锁死
// 语义），在这里新造一个码会让所有既有处理失效。501 = "服务端不支持该请求
// 所需的功能"，正是"端点挂着但这条链路没有该能力"的语义；用 503（驱动族的
// 默认映射）会让人误以为"过一会儿再试就好了"。
//
// 两个调用方（quota / diagnose）共用它，避免同一类失败出现 501 与 503 两种口径。
func unsupportedTo501(err error, msg string) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, model.ErrUnsupported) {
		return err
	}
	appErr, ok := model.AsAppError(err)
	if !ok {
		return err
	}
	cp := *appErr
	cp.HTTPStatus = http.StatusNotImplemented
	if msg != "" {
		cp.Msg = msg
	}
	return &cp
}

// ---- B5 POST /accounts/{id}/reauthorize ----

// reauthorizeBody 是 POST /accounts/{id}/reauthorize 的请求体。
type reauthorizeBody struct {
	// AuthSessionID 是已完成授权（status=authorized）的会话。
	AuthSessionID string `json:"authSessionId"`
}

// handleReauthorizeAccount 实现 POST /accounts/{id}/reauthorize。
//
// 安全边界（服务层已强制，这里只是不让错误码"降级"）：
// 会话必须属于**该账号的驱动与别名**，否则等于允许"用 A 账号的授权结果覆盖
// B 账号"——跨账号凭证替换。这类错误一律 401 AUTH_INVALID_GRANT，不能用 200
// 或 400 悄悄放过。
//
// 成功后驱动缓存里的旧实例已被替换（service.ReauthorizeAccount 内 swapDriver
// + Close 旧实例），否则旧实例会继续握着过期 cookie 跑传输。
func (s *Server) handleReauthorizeAccount(w http.ResponseWriter, r *http.Request) {
	var body reauthorizeBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	acc, err := s.svc.ReauthorizeAccount(r.Context(), pathParam(r, "id"), body.AuthSessionID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.auditWrite(r, model.AuditAccountReauth, pathParam(r, "id"), "")
	WriteOK(w, r, acc)
}

// ---- B6 POST /accounts/{id}/diagnose ----

// diagMinInterval 是同一账号两次诊断之间的最小间隔。
//
// 诊断会真的打云端（每次 3~4 个请求）。不做限流的话，界面上"点两下"就会把
// 账号推进云端的风控名单——那是**真的会导致封号**的副作用，所以宁可 429。
const diagMinInterval = 30 * time.Second

// handleDiagnoseAccount 实现 POST /accounts/{id}/diagnose。
//
// 幂等性注意：诊断是只读探测，但**不是**免费操作（云端会计次/触发风控），
// 因此按账号做最小间隔限流（429 + Retry-After），而不是严格幂等缓存。
func (s *Server) handleDiagnoseAccount(w http.ResponseWriter, r *http.Request) {
	accountID := pathParam(r, "id")
	if wait, ok := s.reserveDiagnose(accountID); !ok {
		appErr := model.E(model.CodeLimitRate429,
			"诊断过于频繁：同一账号 %d 秒内只能诊断一次（诊断会真实请求云端，避免触发风控）",
			int(diagMinInterval/time.Second))
		appErr = appErr.WithRetryAfter(wait)
		w.Header().Set("Retry-After", strconv.FormatInt(retryAfterSeconds(wait), 10))
		WriteError(w, r, appErr)
		return
	}
	rep, err := s.svc.DiagnoseAccount(r.Context(), accountID)
	if err != nil {
		// 没真的打到云端的失败（账号不存在 / 驱动不支持 / 无凭证）不该吃掉
		// 30 秒配额：否则用户改完配置再点一次会拿到 429，而真正原因（501/401）
		// 被掩盖，排查方向直接被带偏。
		if diagErrorIsLocal(err) {
			s.releaseDiagnose(accountID)
		}
		WriteError(w, r, unsupportedTo501(err, "该驱动不支持 189 深度诊断（不是账号失效）"))
		return
	}
	WriteOK(w, r, map[string]any{
		"accountId": accountID,
		"report":    rep,
		// verdict / exitCode 提到顶层：UI 直接读，不必知道 report 的内部结构。
		"verdict":  rep.Verdict,
		"exitCode": rep.ExitCode(),
		// nextAllowedAt：下一次允许诊断的时刻（Unix ms），UI 用它禁按钮。
		"nextAllowedAt": time.Now().Add(diagMinInterval).UnixMilli(),
	})
}

// reserveDiagnose 尝试占用一次诊断配额；被限流时返回还需等待多久。
//
// 时间戳表按账号 ID 建键（诊断是账号级动作，不是全局动作）。惰性初始化，
// 无需构造期注入——没有 limit 状态的服务器（测试直构造 Server）也能工作。
func (s *Server) reserveDiagnose(accountID string) (time.Duration, bool) {
	now := time.Now()
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	if s.diagLast == nil {
		s.diagLast = make(map[string]time.Time)
	}
	if last, ok := s.diagLast[accountID]; ok {
		if elapsed := now.Sub(last); elapsed < diagMinInterval {
			return diagMinInterval - elapsed, false
		}
	}
	s.diagLast[accountID] = now
	// 顺带清理过期条目：表大小 = 账号数，正常不会涨，但删号不清理会慢慢攒。
	if len(s.diagLast) > 64 {
		for id, ts := range s.diagLast {
			if now.Sub(ts) > 10*diagMinInterval {
				delete(s.diagLast, id)
			}
		}
	}
	return 0, true
}

// retryAfterSeconds 把等待时长折成 Retry-After 的秒数（向上取整，最小 1）。
func retryAfterSeconds(d time.Duration) int64 {
	sec := int64((d + time.Second - 1) / time.Second)
	if sec < 1 {
		sec = 1
	}
	return sec
}

// releaseDiagnose 归还一次诊断配额（服务层在任何网络 I/O 之前就失败的场景）。
func (s *Server) releaseDiagnose(accountID string) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	delete(s.diagLast, accountID)
}

// diagErrorIsLocal 判断该错误是否意味着"根本没请求云端"。
//
// 这三类都不会产生云端请求（用户自己的错），因此不该占用限流窗口：
//   - STORE_NOT_FOUND：账号不存在；
//   - DRIVER_UNSUPPORTED：驱动不是 189；
//   - AUTH_FAILED：账号没持有可诊断的凭证。
func diagErrorIsLocal(err error) bool {
	switch model.CodeOf(err) {
	case model.CodeStoreNotFound, model.CodeDriverUnsupported, model.CodeAuthFailed:
		return true
	default:
		return false
	}
}

// ---- B7 POST /drivers/{driveId}/reset-breaker ----

// handleResetBreaker 实现 POST /drivers/{driveId}/reset-breaker。
//
// 语义（服务层注释有完整推导）：熔断器是**per 驱动实例**的，实例按账号缓存在
// service.drivers 里，所以"重置某个驱动的熔断"只能是遍历该 driveId 的缓存实例
// 逐个重置，返回 `{reset: N}`。
//
// N=0 是**正常结果**（目录里有这个驱动，但当前没有任何已实例化账号），
// 必须 200：用户点"清除熔断"最常遇到的正是这个状态，回 404 会让人以为驱动不存在。
// 只有 driveId 在目录里根本不存在时才 404。
func (s *Server) handleResetBreaker(w http.ResponseWriter, r *http.Request) {
	driveID := pathParam(r, "driveId")
	if driveID == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 driveId"))
		return
	}
	catalogDriver, err := s.findCatalogDriver(r.Context(), driveID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if catalogDriver == nil {
		WriteError(w, r, model.E(model.CodeCloudNotFound, "未知驱动: %s", driveID))
		return
	}
	res := s.svc.ResetBreakers(r.Context(), driveID)
	WriteOK(w, r, map[string]any{
		"driveId":      res.DriveID,
		"reset":        res.Reset,
		"panicCount":   res.PanicCount,
		"breakerState": res.BreakerState,
		// note 解释 N=0 的含义，免得前端把"没有实例"渲染成"重置失败"。
		"note": resetNote(res.Reset),
	})
}

// resetNote 给 N=0 一个不含歧义的解释。
func resetNote(n int) string {
	if n == 0 {
		return "该驱动当前没有已实例化的账号，无需重置（不是失败）"
	}
	return "已重置该驱动全部缓存实例的熔断器"
}
