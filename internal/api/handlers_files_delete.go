// handlers_files_delete.go：批量删除（POST /files/delete，M3）。
//
// 两步确认流（openapi `ConfirmChallenge`，增量设计 §5.1）：
//
//	首次调用（无 confirmToken）→ 聚合影响面 → 需确认则 403 + 挑战；
//	带 confirmToken 重放 → **重算**影响面 → 校验令牌 → 执行 → 200 BatchResult。
//
// 三条不可放宽的安全约束：
//  1. `mode=trash` 而驱动不支持回收站 → **整批拒绝 501**（绝不静默落到永久删除），
//     且闸门在签发挑战**之前**（不接受"先确认再告诉你做不了"）；
//  2. 影响面从**驱动**递归聚合（不是索引 SUM(size)）——索引可能压根没这个目录，
//     SUM=0 会让 5GB 的删除不触发确认；
//  3. `mode=permanent` 必须带正确的确认词（FR-24 的手输确认在服务端可校验）。
package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
)

// batchDeleteTimeout 是破坏性批操作的执行预算。
//
// 用 `context.WithoutCancel(r.Context())` 派生：请求 ctx 在"响应写完/浏览器断开"
// 时会被取消，把它绑到批量删除上会做出"删了一半 + 没有结果可报"——比慢更糟
// （P0 十六轮同源根因）。
const batchDeleteTimeout = 5 * time.Minute

// batchDeleteBody 是 POST /files/delete 的请求体。
type batchDeleteBody struct {
	Paths []string `json:"paths"`
	// Mode 是 trash（进回收站）或 permanent（永久删除，不可恢复）。
	Mode string `json:"mode"`
	// ConfirmToken 取自 403 响应里的 ConfirmChallenge.confirmToken；首次调用不带。
	ConfirmToken string `json:"confirmToken"`
	// ConfirmWord 是 `mode=permanent` 时用户**手输**的确认词（FR-24）。
	//
	// 契约回写项（增量设计 §8 U2 的风险已闭环）：服务端会与下发过的词比对，
	// 因此前端不能靠"不发请求体字段"绕过手输确认。
	ConfirmWord string `json:"confirmWord"`
}

// deleteMode 是删除模式（与 openapi 枚举逐字一致）。
const (
	deleteModeTrash     = "trash"
	deleteModePermanent = "permanent"
)

// idemEndpointDelete 是幂等表的端点前缀（表键带前缀，避免跨端点串味）。
const idemEndpointDelete = "files/delete"

// handleBatchDelete 实现 POST /files/delete。
func (s *Server) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	var body batchDeleteBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Mode != deleteModeTrash && body.Mode != deleteModePermanent {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"mode 必须是 trash 或 permanent，实际 %q", body.Mode))
		return
	}
	if len(body.Paths) == 0 {
		WriteError(w, r, model.E(model.CodeParamInvalid, "paths 不得为空"))
		return
	}
	// 归一化在**最前面**：去重 + 祖先覆盖后的集合才是"真正要删的东西"，
	// 影响面聚合、令牌摘要、执行三处必须完全同源。
	kept, err := service.NormalizeDeletePaths(body.Paths)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	permanent := body.Mode == deleteModePermanent

	// 幂等：缺头不拒绝（既有裁决），带头则真幂等。
	// 指纹只含 paths+mode，**排除 confirmToken 与 confirmWord**——否则
	// "首调 403 → 带 token 重放"会被判成同 key 不同 payload → 409，确认流永远走不通。
	canonical := struct {
		Paths []string `json:"paths"`
		Mode  string   `json:"mode"`
	}{Paths: kept, Mode: body.Mode}
	snap, idemKeyVal, idemHash, ierr := s.beginIdempotent(r, idemEndpointDelete, canonical)
	if ierr != nil {
		WriteError(w, r, ierr)
		return
	}
	if snap != nil {
		replayIdem(w, r, snap)
		return
	}

	// 破坏性操作：执行阶段用服务级 ctx（见 batchDeleteTimeout 的说明）。
	execCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), batchDeleteTimeout)
	defer cancel()

	// ① 能力闸门（必须在签发挑战之前）：trash 不支持 → 501，一条都不删。
	if gerr := s.svc.CheckDeleteMode(execCtx, kept, permanent); gerr != nil {
		WriteError(w, r, unsupportedTo501(gerr,
			"该驱动不支持回收站，请改用 mode=permanent 显式确认永久删除"))
		return
	}

	// ② 影响面聚合（驱动递归；预算 5000 条 / 5s）。
	impact, err := s.svc.EstimateDelete(execCtx, kept, permanent)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if impact.Incomplete {
		s.opt.Logger.WarnContext(r.Context(), "files.delete.aggregate_incomplete",
			"paths", len(kept), "reason", "budget")
	}

	// ③ 是否必须二次确认。
	//
	// permanent **无条件**走确认流：确认词（"永久删除"）是在挑战里下发的，
	// 若不进确认流，前端就必须把文案硬编码下来才能通过服务端校验——
	// 那等于让"禁止前端自造文案"这句话失效。永久删除本就不可恢复，
	// 多一次确认符合 FR-24 的意图（安全超集）。
	needsConfirm := permanent || impact.NeedsConfirm(len(kept))
	token := deleteTokenOf(body.Mode, service.SortedPathDigest(kept), impact)
	scope := scopePrefixFilesDelete + body.Mode
	confirm := confirmImpact{Files: impact.Files, Bytes: impact.Bytes, Sample: impact.Sample}

	if needsConfirm {
		replayToken := strings.TrimSpace(body.ConfirmToken)
		if replayToken == "" {
			ch := s.issueScopedChallenge(scope, token, confirm,
				deleteConfirmReason(body.Mode, impact), deleteConfirmWord(permanent))
			s.opt.Logger.InfoContext(r.Context(), "files.delete.confirm_required",
				"mode", body.Mode, "paths", len(kept),
				"files", impact.Files, "bytes", impact.Bytes, "incomplete", impact.Incomplete)
			WriteErrorWithData(w, r, model.E(model.CodeSysConfirmRequired,
				"删除 %d 个条目（%d 字节）不可撤销，请确认后重放", impact.Files, impact.Bytes), ch)
			return
		}
		// 确认词先校验再消费令牌：词错了不该烧掉令牌（用户还得重新拿挑战）。
		if werr := validateDeleteConfirmWord(body.Mode, body.ConfirmWord); werr != nil {
			WriteError(w, r, werr)
			return
		}
		if cerr := s.consumeScopedChallenge(scope, replayToken, token); cerr != nil {
			WriteError(w, r, cerr)
			return
		}
	}
	// 不需要确认的 trash 删除：confirmWord 被忽略（见 validateDeleteConfirmWord）。

	// ④ 逐条执行（顺序、单条失败不中断）。
	start := time.Now()
	res, err := s.svc.DeleteBatch(execCtx, kept, permanent)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.opt.Logger.InfoContext(r.Context(), "files.delete.done",
		"mode", body.Mode, "ok", len(res.Succeeded), "failed", len(res.Failed),
		"dur_ms", time.Since(start).Milliseconds())

	// 一条用户动作 = 一行审计（不是每条路径一行）。sample 取影响面聚合的抽样，
	// 已在 handler 里算过，不为审计再查一次库。n 是提交数、ok/failed 是真实结果——
	// 只记 n 会把"提交 100 条成功 3 条"记成删了 100 条。
	s.auditWrite(r, model.AuditFileDelete, "",
		auditBatchDeleteDetail(len(kept), len(res.Succeeded), len(res.Failed), body.Mode, impact.Sample))

	s.commitIdempotent(idemEndpointDelete, idemKeyVal, idemHash, http.StatusOK, res)
	WriteOK(w, r, res)
}

// deleteConfirmWord 返回本次挑战要下发的确认词（仅 permanent 有）。
func deleteConfirmWord(permanent bool) *string {
	if !permanent {
		return nil
	}
	word := permanentDeleteConfirmWord
	return &word
}

// deleteConfirmReason 组装一句话影响面说明（前端原样展示，禁止自造文案）。
func deleteConfirmReason(mode string, imp *service.DeleteImpact) string {
	verb := "移入回收站"
	if mode == deleteModePermanent {
		verb = "永久删除（云端不可恢复）"
	}
	var b strings.Builder
	b.WriteString("将")
	b.WriteString(verb)
	b.WriteString(" ")
	b.WriteString(strconv.FormatInt(imp.Files, 10))
	b.WriteString(" 个条目")
	if imp.Incomplete {
		b.WriteString("（影响面未完全聚合，可能更多）")
	} else if imp.Bytes > 0 {
		b.WriteString("（")
		b.WriteString(strconv.FormatInt(imp.Bytes, 10))
		b.WriteString(" 字节）")
	}
	if len(imp.Sample) > 0 {
		b.WriteString("，含 ")
		b.WriteString(strings.Join(imp.Sample, "、"))
	}
	return b.String()
}

// validateDeleteConfirmWord 校验手输确认词（只对 permanent 生效）。
//
// trash 忽略该字段（不报错）：前端可能对所有删除都带上同一个输入框的值，
// 为它报错只会制造无意义的失败。
func validateDeleteConfirmWord(mode, word string) error {
	if mode != deleteModePermanent {
		return nil
	}
	trimmed := strings.TrimSpace(word)
	if trimmed == "" {
		return model.E(model.CodeParamInvalid,
			"mode=permanent 需要提供 confirmWord（请让用户手输：%s）", permanentDeleteConfirmWord)
	}
	if trimmed != permanentDeleteConfirmWord {
		return model.E(model.CodeParamInvalid, "确认词不匹配（应为：%s）", permanentDeleteConfirmWord)
	}
	return nil
}
