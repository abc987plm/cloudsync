// handlers_files_move.go：批量移动与复制（POST /files/move、POST /files/copy，M3）。
//
// 两个 handler 同文件：它们共享解码、请求级校验、幂等包装与错误映射，
// 差异只有 `recursive`（仅 copy）与响应体（`relayTaskIds` / `degraded`）。
//
// 两阶段（增量设计 §R5）：
//  1. **请求级校验**（任一不合法 → 整批 400，任何副作用之前）：
//     `PARAM_MOVE_INTO_SELF` / `PARAM_CLOUD_NESTED` / 跨账号（501）/ 参数形状；
//  2. **逐条顺序执行**，单条失败进 `failed[]` 不中断整批。
//
// 跨账号本期返回 **501**：relay 中转引擎不存在（`transport.Engine.execute` 没有
// relay 分支），建任务只会得到一条立刻 failed 的死任务——那是"假成功"。
package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// idemEndpointMove / Copy 是幂等表的端点前缀（表键带前缀，避免跨端点串味）。
const (
	idemEndpointMove = "files/move"
	idemEndpointCopy = "files/copy"
)

// relocateBody 是 POST /files/move 与 /files/copy 的请求体（copy 多 recursive）。
type relocateBody struct {
	Srcs []string `json:"srcs"`
	// Dst 是目标**目录**虚拟路径（不含文件名）。
	Dst string `json:"dst"`
	// ConflictPolicy 缺省 ask（契约 default=ask）。
	ConflictPolicy model.MoveConflictPolicy `json:"conflictPolicy"`
	// Recursive 只对 copy 有意义（默认 true）；move 忽略该字段。
	Recursive *bool `json:"recursive"`
}

// handleMove 实现 POST /files/move。
func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	var body relocateBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateRelocateBody(&body, false); err != nil {
		WriteError(w, r, err)
		return
	}
	canonical := relocateCanonical(&body, false)
	snap, key, hash, ierr := s.beginIdempotent(r, idemEndpointMove, canonical)
	if ierr != nil {
		WriteError(w, r, ierr)
		return
	}
	if snap != nil {
		replayIdem(w, r, snap)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), batchDeleteTimeout)
	defer cancel()
	res, err := s.svc.MoveBatch(ctx, body.Srcs, body.Dst, body.ConflictPolicy)
	if err != nil {
		// 跨账号（DRIVER_UNSUPPORTED → 501）与 MOVE_INTO_SELF/NESTED 都在这里出去。
		// msg 传空：service 层的每条 ErrUnsupported 都已带精确 msg（"跨账号…" /
		// "该驱动无原生复制…"），在这里统一覆盖只会把差异抹平成一句空话。
		WriteError(w, r, unsupportedTo501(err, ""))
		return
	}
	s.commitIdempotent(idemEndpointMove, key, hash, http.StatusOK, res)
	WriteOK(w, r, res)
}

// handleCopy 实现 POST /files/copy。
func (s *Server) handleCopy(w http.ResponseWriter, r *http.Request) {
	var body relocateBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateRelocateBody(&body, true); err != nil {
		WriteError(w, r, err)
		return
	}
	canonical := relocateCanonical(&body, true)
	snap, key, hash, ierr := s.beginIdempotent(r, idemEndpointCopy, canonical)
	if ierr != nil {
		WriteError(w, r, ierr)
		return
	}
	if snap != nil {
		replayIdem(w, r, snap)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), batchDeleteTimeout)
	defer cancel()
	recursive := true
	if body.Recursive != nil {
		recursive = *body.Recursive
	}
	res, err := s.svc.CopyBatch(ctx, body.Srcs, body.Dst, body.ConflictPolicy, recursive)
	if err != nil {
		// 同 move：保留 service 层精确 msg（跨账号 vs 驱动无原生复制）。
		WriteError(w, r, unsupportedTo501(err, ""))
		return
	}
	s.commitIdempotent(idemEndpointCopy, key, hash, http.StatusOK, res)
	WriteOK(w, r, res)
}

// validateRelocateBody 做与端点形状相关的校验（服务层还会做路径级校验）。
func validateRelocateBody(body *relocateBody, isCopy bool) error {
	if len(body.Srcs) == 0 {
		return model.E(model.CodeParamInvalid, "srcs 不得为空")
	}
	if strings.TrimSpace(body.Dst) == "" {
		return model.E(model.CodeParamInvalid, "dst 不得为空")
	}
	if !body.ConflictPolicy.IsValid() {
		return model.E(model.CodeParamInvalid,
			"非法 conflictPolicy: %s（仅支持 skip/overwrite/rename/ask）", string(body.ConflictPolicy))
	}
	body.ConflictPolicy = body.ConflictPolicy.Normalize()
	if !isCopy {
		// move 忽略 recursive（契约里它只出现在 copy 上）。显式清零是为了让
		// 幂等指纹不会因为"前端顺手带了个 recursive"而变化。
		body.Recursive = nil
	}
	return nil
}

// relocateCanonical 给出参与幂等指纹的规范体。
//
// 只含**影响执行结果**的字段：srcs / dst / conflictPolicy（+ recursive 仅 copy）。
// 任何"纯展示"或"确认凭据"字段都不进来——move/copy 目前没有确认流，
// 但保持这个习惯能防止将来加了字段就悄悄打断重放。
func relocateCanonical(body *relocateBody, isCopy bool) any {
	if !isCopy {
		return struct {
			Srcs   []string                 `json:"srcs"`
			Dst    string                   `json:"dst"`
			Policy model.MoveConflictPolicy `json:"conflictPolicy"`
		}{Srcs: body.Srcs, Dst: body.Dst, Policy: body.ConflictPolicy}
	}
	recursive := true
	if body.Recursive != nil {
		recursive = *body.Recursive
	}
	return struct {
		Srcs      []string                 `json:"srcs"`
		Dst       string                   `json:"dst"`
		Policy    model.MoveConflictPolicy `json:"conflictPolicy"`
		Recursive bool                     `json:"recursive"`
	}{Srcs: body.Srcs, Dst: body.Dst, Policy: body.ConflictPolicy, Recursive: recursive}
}
