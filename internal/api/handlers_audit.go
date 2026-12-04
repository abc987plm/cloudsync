// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_audit.go —— 用户操作审计（M5，openapi `/audit`，SRS FR-39）。
//
// 两个职责：
//  1. `GET /audit`：按 action / 时间区间做 keyset 分页查询（排序 `at DESC, id DESC`）；
//  2. `auditWrite`：各写操作的 best-effort 埋点（失败只记 warn，绝不让主操作失败）。
//
// 埋点的口径是「只记 handler 里**已经解析出来**的字段」：不为拼 detail 去额外查库
// 或再解析一次请求体——审计是旁路，不能改变主路径的耗时与失败面。
package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
)

// auditItemLimit 是 /audit 单页默认条数（与 store 默认值一致）。
const auditItemLimit = 100

// auditItemLimitMax 是 /audit 单页上限。
const auditItemLimitMax = 1000

// auditDetailMaxBytes 是 detail 字段的截断长度（批量删除可能含几十条路径）。
const auditDetailMaxBytes = 512

// auditItem 是 /audit 的列表项（开放字段严格 5 个）。
//
// 刻意**不**返回 actor / ip：本地单用户场景下 actor 恒为 `local_user`，
// ip 恒为回环地址，两个字段都是零信息量，返回它们只会让前端误以为有"多用户"语义。
type auditItem struct {
	ID     int64  `json:"id"`
	Action string `json:"action"`
	Target string `json:"target"`
	Detail string `json:"detail"`
	At     int64  `json:"at"`
}

// handleListAudit 实现 GET /audit。
func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	filter, err := parseAuditFilter(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	entries, next, err := s.svc.Store().AuditLog().List(r.Context(), filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// make(...,0,len) 保证空结果是 `[]` 而不是 `null`（项目不变式）。
	items := make([]auditItem, 0, len(entries))
	for i := range entries {
		items = append(items, auditItem{
			ID:     entries[i].ID,
			Action: entries[i].Action,
			Target: entries[i].Target,
			Detail: entries[i].Detail,
			At:     entries[i].At,
		})
	}
	WriteOK(w, r, map[string]any{"items": items, "nextCursor": next})
}

// parseAuditFilter 解析 /audit 的查询参数（任一非法 → 400 PARAM_INVALID）。
func parseAuditFilter(r *http.Request) (model.AuditFilter, error) {
	var f model.AuditFilter
	f.Action = queryParam(r, "action")

	from, err := queryMs(r, "from")
	if err != nil {
		return f, err
	}
	to, err := queryMs(r, "to")
	if err != nil {
		return f, err
	}
	if from > 0 && to > 0 && from > to {
		return f, model.E(model.CodeParamInvalid, "from 不得大于 to（from=%d to=%d）", from, to)
	}
	f.From, f.To = from, to

	at, id, err := parseAuditCursor(queryParam(r, "cursor"))
	if err != nil {
		return f, err
	}
	f.CursorAt, f.CursorID = at, id
	f.Limit = queryInt(r, "limit", auditItemLimit, auditItemLimitMax)
	return f, nil
}

// queryMs 解析 Unix 毫秒时间参数（缺省 → 0 = 不限；负数视为非法）。
//
// 负数不做"静默当不限"：那是把一个明显的参数错误变成"筛选没生效"，
// 用户会以为区间有结果。
func queryMs(r *http.Request, name string) (int64, error) {
	raw := queryParam(r, name)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, model.Wrap(model.CodeParamInvalid, err, "%s 不是 Unix 毫秒整数: %s", name, raw)
	}
	if n < 0 {
		return 0, model.E(model.CodeParamInvalid, "%s 不得为负数: %s", name, raw)
	}
	return n, nil
}

// parseAuditCursor 解析 keyset 游标 `"<at>|<id>"`。
//
// 严格两段、两段都必须是正整数：`abc` / `1` / `1|` / `-1|5` 一律 400，
// 绝不"尽量解析"（把坏游标当首页会静默回到第一页，看起来像分页死循环）。
func parseAuditCursor(raw string) (at, id int64, err error) {
	if raw == "" {
		return 0, 0, nil
	}
	parts := strings.Split(raw, "|")
	if len(parts) != 2 {
		return 0, 0, model.E(model.CodeParamInvalid,
			"cursor 格式应为 \"<at>|<id>\"，实际 %q", raw)
	}
	at, err = strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil || at <= 0 {
		return 0, 0, model.E(model.CodeParamInvalid, "cursor 的 at 段不是正整数: %q", raw)
	}
	id, err = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || id <= 0 {
		return 0, 0, model.E(model.CodeParamInvalid, "cursor 的 id 段不是正整数: %q", raw)
	}
	return at, id, nil
}

// auditWrite 写一条审计（best-effort）。
//
// 约束：`s.svc == nil` 直接返回（系统自检模式没有库）；写入失败**只记 warn**，
// 绝不让主操作失败——审计是旁路，不是前置条件。
func (s *Server) auditWrite(r *http.Request, action, target, detail string) {
	if s == nil || s.svc == nil {
		return
	}
	entry := &model.AuditEntry{
		Actor:  model.DefaultAuditActor,
		Action: action,
		Target: target,
		Detail: detail,
		IP:     clientIP(r),
		// At 留 0：由 store 填 time.Now().UnixMilli()（单一时间源）。
	}
	if err := s.svc.Store().AuditLog().Append(r.Context(), entry); err != nil {
		logger := s.opt.Logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.WarnContext(r.Context(), "api.audit.write_failed",
			"action", action, "target", target, "err", err.Error())
	}
}

// auditChangedKeys 返回"实际生效"的设置键名（排序后逗号拼接）。
//
// **只记键名、绝不记值**：settings 里可能含代理地址、路径甚至凭据类字段，
// 把值落审计表等于把它落进一个"只读历史"里再也删不掉。
func auditChangedKeys(applied map[string]any) string {
	if len(applied) == 0 {
		return ""
	}
	keys := make([]string, 0, len(applied))
	for k := range applied {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// auditBatchDeleteDetail 组装批量删除的 detail：
// `n=<提交数> ok=<成功> failed=<失败> mode=<mode> sample=<p1>;<p2>;…`。
//
// **必须区分 n 与 ok**：`n` 是提交（确认通过）的条数，`ok` 是实际删成的条数。
// 只记 `n` 会让"提交 100 条、成功 3 条"的审计看起来像删掉了 100 条——
// 事后追溯时这正是最需要知道的事。
//
// 批量删除**只写一行**审计（一条用户动作一条记录）：逐条写会把 500 条删除变成
// 500 行审计，既淹没真正的高危动作，也让 /audit 的首屏失去意义。
func auditBatchDeleteDetail(submitted, ok, failed int, mode string, sample []string) string {
	const sampleLimit = 5
	if len(sample) > sampleLimit {
		sample = sample[:sampleLimit]
	}
	detail := fmt.Sprintf("n=%d ok=%d failed=%d mode=%s", submitted, ok, failed, mode)
	if len(sample) > 0 {
		detail += " sample=" + strings.Join(sample, ";")
	}
	return truncateAuditDetail(detail, auditDetailMaxBytes)
}

// auditUnbindDetail 组装解绑的 detail：**只记计数与开关，绝不展开 Failed 路径清单**。
//
// `UnbindCleanupReport.Failed` 是失败路径清单，一次大批量解绑可能上千条；
// 用 `%v` 打印整个报告会把 detail 撑成 MB 级（审计行变成半个日志文件，
// 还能把首屏查询拖垮）。这与批量删除的 detail 同一条纪律：只记"量"，不记"清单"。
func auditUnbindDetail(cl *service.UnbindCleanupReport) string {
	if cl == nil {
		return ""
	}
	return truncateAuditDetail(fmt.Sprintf(
		"deleted=%d trashed=%d failed=%d keptRoot=%v skipped=%v",
		cl.Deleted, cl.Trashed, len(cl.Failed), cl.KeptRoot, cl.Skipped), auditDetailMaxBytes)
}

// truncateAuditDetail 按**字节**上限截断，且不切断 UTF-8 字符。
func truncateAuditDetail(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
