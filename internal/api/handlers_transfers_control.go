// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_transfers_control.go：传输的并发/限速设置（openapi /transfers/settings）。
//
// 端点面：
//
//	GET   /transfers/settings   读取全局闸门 + 各账号实际生效值
//	PATCH /transfers/settings   部分更新全局闸门（字段全可选）
//
// 为什么"设置"不落在 transfer_tasks 上而是 settings 表：这是**全局**配置，
// 与任务行无关；引擎每次派发时按它算闸门，改完下一次派发即生效（契约的
// "3 秒内生效"是给 UI 的宽松承诺，实际是下一次取任务时就生效）。
//
// 与 openapi TransferSettings 的关系：`globalConcurrency` 是 1.0/1.1 客户端
// 的只读汇总字段（= upConcurrency + downConcurrency 的上限校验值），**写入时
// 被忽略**——契约明文如此，这里照办，不因为"看起来能改"就悄悄支持它。
package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// 传输设置项在 settings 表的键（scope 恒为 global）。
const (
	SettingKeyTransferUpConcurrency          = "transfer.up_concurrency"
	SettingKeyTransferDownConcurrency        = "transfer.down_concurrency"
	SettingKeyTransferPerAccountConcurrency  = "transfer.per_account_concurrency"
	SettingKeyTransferChunkConcurrency       = "transfer.chunk_concurrency"
	SettingKeyTransferUpLimitKBps            = "transfer.up_limit_kbps"
	SettingKeyTransferDownLimitKBps          = "transfer.down_limit_kbps"
	SettingKeyTransferTaskLimitKBps          = "transfer.task_limit_kbps"
	SettingKeyTransferChunkSizeDefault       = "transfer.chunk_size_default"
)

// 传输设置的取值边界与默认值（与 openapi TransferSettings 的 minimum/maximum/default 同源）。
const (
	// MinTransferConcurrency / MaxTransferConcurrency 是四类闸门的区间。
	// 上限 16 不是拍脑袋：单线程引擎之外再乘账号与分片两级，16×16 已经
	// 足够把家用带宽与云盘风控打到上限，再大只会更快触发限流。
	MinTransferConcurrency = 1
	MaxTransferConcurrency = 16
	// DefaultTransferConcurrency 是四个闸门的默认值（契约 default: 4）。
	DefaultTransferConcurrency = 4
	// DefaultTransferChunkSize 是默认分片大小（8MB，契约 default: 8388608）。
	DefaultTransferChunkSize = int64(8 * 1024 * 1024)
	// minTransferChunkSize / maxTransferChunkSize 是分片大小的合理区间。
	// 下限 256KB：再小的分片会让大文件的请求数爆炸（4GB/256KB = 16384 片）。
	// 上限 64MB：多数云盘单分片上限在 4~64MB 之间，超过只能靠驱动降级。
	minTransferChunkSize = int64(256 * 1024)
	maxTransferChunkSize = int64(64 * 1024 * 1024)
)

// transferEffective 是单个账号的实际生效闸门（openapi TransferSettings.effective）。
type transferEffective struct {
	AccountID string `json:"accountId"`
	// EffectiveConcurrency 是合并口径（= 上传 + 下载）。
	EffectiveConcurrency int `json:"effectiveConcurrency"`
	EffectiveUpConcurrency   int `json:"effectiveUpConcurrency"`
	EffectiveDownConcurrency int `json:"effectiveDownConcurrency"`
	// LimitedBy ∈ {global, perAccount, driverCap}：告诉 UI"受谁限制"，
	// 用户看到"上传只有 2 个并发"时能立刻知道是账号闸门还是驱动能力。
	LimitedBy string `json:"limitedBy"`
}

// transferSettings 是 GET/PATCH 的响应形状（openapi TransferSettings）。
type transferSettings struct {
	UpConcurrency         int   `json:"upConcurrency"`
	DownConcurrency       int   `json:"downConcurrency"`
	PerAccountConcurrency int   `json:"perAccountConcurrency"`
	ChunkConcurrency      int   `json:"chunkConcurrency"`
	UpLimitKBps           int64 `json:"upLimitKBps"`
	DownLimitKBps         int64 `json:"downLimitKBps"`
	TaskLimitKBps         int64 `json:"taskLimitKBps"`
	ChunkSizeDefault      int64 `json:"chunkSizeDefault"`
	// GlobalConcurrency 是只读汇总（up + down），写入时忽略。
	GlobalConcurrency int                 `json:"globalConcurrency"`
	Effective         []transferEffective `json:"effective"`
}

// transferSettingsPatch 是 PATCH 的请求体（全字段可选，nil = 不改）。
//
// 刻意不含 globalConcurrency：契约写明它写入时被忽略，与其静默丢弃，
// 不如让 JSON 里多余字段无从表达（decodeJSON 对未知字段宽容，前端传了
// 也不会报错，只是不生效——这是契约已声明的行为）。
type transferSettingsPatch struct {
	UpConcurrency         *int   `json:"upConcurrency"`
	DownConcurrency       *int   `json:"downConcurrency"`
	PerAccountConcurrency *int   `json:"perAccountConcurrency"`
	ChunkConcurrency      *int   `json:"chunkConcurrency"`
	UpLimitKBps           *int64 `json:"upLimitKBps"`
	DownLimitKBps         *int64 `json:"downLimitKBps"`
	TaskLimitKBps         *int64 `json:"taskLimitKBps"`
	ChunkSizeDefault      *int64 `json:"chunkSizeDefault"`
}

// readSettingInt 读取一个整数设置项；缺失/非法/越界一律回落 def 并记 WARN。
//
// 为什么不报错：设置表是用户手改也会碰的地方（settings 页、直接改库）。
// 一个越界值不该让"读取传输设置"整个 500——那会让用户连改回来的入口都没了。
func (s *Server) readSettingInt(ctx context.Context, key string, def, min, max int64) int64 {
	raw := ""
	if st := s.svc.Store(); st != nil && st.Settings() != nil {
		if v, err := st.Settings().Get(ctx, key, "global"); err == nil {
			raw = strings.TrimSpace(v)
		}
	}
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < min || n > max {
		s.opt.Logger.Warn("transfer.settings.invalid",
			"key", key, "value", raw, "fallback", def, "min", min, "max", max)
		return def
	}
	return n
}

// writeSettingInt 写入一个整数设置项。
func (s *Server) writeSettingInt(ctx context.Context, key string, v int64) error {
	if st := s.svc.Store(); st == nil || st.Settings() == nil {
		return model.E(model.CodeSysInternal, "设置存储未装配")
	}
	return s.svc.Store().Settings().Set(ctx, key, "global",
		strconv.FormatInt(v, 10))
}

// loadTransferSettings 读出当前全局闸门并发起 effective 计算。
func (s *Server) loadTransferSettings(ctx context.Context) transferSettings {
	lim := func(key string) int64 {
		// 限速与分片大小没有上界（0 = 不限速），用一个足够宽的区间。
		return s.readSettingInt(ctx, key, 0, 0, 1<<40)
	}
	conc := func(key string) int {
		return int(s.readSettingInt(ctx, key,
			DefaultTransferConcurrency, MinTransferConcurrency, MaxTransferConcurrency))
	}
	out := transferSettings{
		UpConcurrency:         conc(SettingKeyTransferUpConcurrency),
		DownConcurrency:       conc(SettingKeyTransferDownConcurrency),
		PerAccountConcurrency: conc(SettingKeyTransferPerAccountConcurrency),
		ChunkConcurrency:      conc(SettingKeyTransferChunkConcurrency),
		UpLimitKBps:           lim(SettingKeyTransferUpLimitKBps),
		DownLimitKBps:         lim(SettingKeyTransferDownLimitKBps),
		TaskLimitKBps:         lim(SettingKeyTransferTaskLimitKBps),
		ChunkSizeDefault: s.readSettingInt(ctx, SettingKeyTransferChunkSizeDefault,
			DefaultTransferChunkSize, minTransferChunkSize, maxTransferChunkSize),
	}
	out.GlobalConcurrency = out.UpConcurrency + out.DownConcurrency
	out.Effective = s.transferEffective(ctx, out)
	return out
}

// transferEffective 计算各账号的实际生效闸门。
//
// 有效并发 = min(全局方向闸门, 账号闸门, 驱动能力)（SDD §4.3）。
//
// **刻意不调 svc.Driver**：Driver() 是懒装配，未命中缓存时会真的去
// Init 驱动（建连接池、探能力，甚至发网络请求）。一个"看设置"的 GET
// 把全账号驱动都 Init 一遍，代价和副作用都不该由只读接口承担。
// 改用**账号行里的能力快照**（accounts.caps_override，探测时写入）：
// 快照可能是 nil（从未探测），那就只按全局/账号两级算，并在 limitedBy
// 上如实体现——不假装知道驱动能力。
func (s *Server) transferEffective(ctx context.Context, cur transferSettings) []transferEffective {
	if s.svc == nil || s.svc.Store() == nil {
		return nil
	}
	accounts, err := s.svc.Store().Accounts().List(ctx)
	if err != nil {
		// 列举账号失败不阻断设置读取：effective 是"展示用"的派生段，
		// 让它整段缺席（省略）比让 GET /transfers/settings 500 更合理。
		s.opt.Logger.Warn("transfer.settings.effective_skipped", "err", err.Error())
		return nil
	}
	out := make([]transferEffective, 0, len(accounts))
	for i := range accounts {
		acc := accounts[i]
		capUp, capDown := 0, 0
		if c := acc.CapsOverride; c != nil {
			capUp, capDown = c.MaxConcurrentUpload, c.MaxConcurrentDownload
		}
		up, upBy := gateOf(cur.UpConcurrency, cur.PerAccountConcurrency, capUp)
		down, downBy := gateOf(cur.DownConcurrency, cur.PerAccountConcurrency, capDown)
		// limitedBy 取两个方向里"更受限"的那一个；同级时偏向上传
		// （用户最常调的是上传并发，报 global 比报 perAccount 更可操作）。
		by := upBy
		if rankLimitedBy(downBy) > rankLimitedBy(upBy) {
			by = downBy
		}
		out = append(out, transferEffective{
			AccountID:                acc.ID,
			EffectiveConcurrency:     up + down,
			EffectiveUpConcurrency:   up,
			EffectiveDownConcurrency: down,
			LimitedBy:                by,
		})
	}
	return out
}

// gateOf 返回单向实际并发与"受谁限制"。cap <= 0 表示驱动能力未知（不参与取小）。
func gateOf(global, perAccount, cap int) (int, string) {
	best, by := global, "global"
	if perAccount < best {
		best, by = perAccount, "perAccount"
	}
	if cap > 0 && cap < best {
		best, by = cap, "driverCap"
	}
	if best < MinTransferConcurrency {
		best = MinTransferConcurrency
	}
	return best, by
}

// rankLimitedBy 给限制来源排序（越大越"硬"，用于合并两个方向的结论）。
func rankLimitedBy(by string) int {
	switch by {
	case "driverCap":
		return 2
	case "perAccount":
		return 1
	default:
		return 0
	}
}

// handleGetTransferSettings 实现 GET /transfers/settings。
func (s *Server) handleGetTransferSettings(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	WriteOK(w, r, s.loadTransferSettings(r.Context()))
}

// handlePatchTransferSettings 实现 PATCH /transfers/settings。
//
// 先整体校验再落库（**不是**边校验边写）：部分写入会让用户拿到"一半生效"
// 的配置，而 UI 又没法知道哪一半生效了。校验失败时一个键都不写。
func (s *Server) handlePatchTransferSettings(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	var p transferSettingsPatch
	if err := decodeJSON(w, r, &p); err != nil {
		WriteError(w, r, err)
		return
	}
	ctx := r.Context()

	type kv struct {
		key string
		val int64
	}
	var wrote []kv

	conc := func(key string, v *int, name string) error {
		if v == nil {
			return nil
		}
		if *v < MinTransferConcurrency || *v > MaxTransferConcurrency {
			return model.E(model.CodeParamOutOfRange,
				"%s 必须在 %d~%d 之间（当前 %d）",
				name, MinTransferConcurrency, MaxTransferConcurrency, *v)
		}
		wrote = append(wrote, kv{key, int64(*v)})
		return nil
	}
	rate := func(key string, v *int64, name string) error {
		if v == nil {
			return nil
		}
		if *v < 0 {
			return model.E(model.CodeParamOutOfRange,
				"%s 不得为负（0 = 不限速，当前 %d）", name, *v)
		}
		wrote = append(wrote, kv{key, *v})
		return nil
	}

	// ---- 校验阶段：一个错误就整体放弃，绝不半写 ----
	if err := conc(SettingKeyTransferUpConcurrency, p.UpConcurrency, "upConcurrency"); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := conc(SettingKeyTransferDownConcurrency, p.DownConcurrency, "downConcurrency"); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := conc(SettingKeyTransferPerAccountConcurrency, p.PerAccountConcurrency, "perAccountConcurrency"); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := conc(SettingKeyTransferChunkConcurrency, p.ChunkConcurrency, "chunkConcurrency"); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := rate(SettingKeyTransferUpLimitKBps, p.UpLimitKBps, "upLimitKBps"); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := rate(SettingKeyTransferDownLimitKBps, p.DownLimitKBps, "downLimitKBps"); err != nil {
		WriteError(w, r, err)
		return
	}
	if err := rate(SettingKeyTransferTaskLimitKBps, p.TaskLimitKBps, "taskLimitKBps"); err != nil {
		WriteError(w, r, err)
		return
	}
	if p.ChunkSizeDefault != nil {
		if *p.ChunkSizeDefault < minTransferChunkSize || *p.ChunkSizeDefault > maxTransferChunkSize {
			WriteError(w, r, model.E(model.CodeParamOutOfRange,
				"chunkSizeDefault 必须在 %d~%d 字节之间（当前 %d）",
				minTransferChunkSize, maxTransferChunkSize, *p.ChunkSizeDefault))
			return
		}
		wrote = append(wrote, kv{SettingKeyTransferChunkSizeDefault, *p.ChunkSizeDefault})
	}

	// ---- 落库阶段 ----
	for _, it := range wrote {
		if err := s.writeSettingInt(ctx, it.key, it.val); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	WriteOK(w, r, s.loadTransferSettings(ctx))
}

// ---- 任务级控制：暂停 / 续跑 / 重试 / 批量重试 ----
//
// 端点面：
//
//	POST /transfers/{taskId}/pause
//	POST /transfers/{taskId}/resume
//	POST /transfers/{taskId}/retry
//	POST /transfers/retry-all
//
// 用窄接口而不是直接吃 *transport.Engine：本层只需要这四个动作，
// 不需要 QueueDepth/Events/Submit 等等。接口窄了才好注入 fake 做单测，
// 也顺手挡住"在 handler 里顺手调引擎别的方法"的诱惑。

// transferController 是传输控制面（*transport.Engine 满足）。
type transferController interface {
	Pause(ctx context.Context, id string) (model.TransferState, error)
	Resume(ctx context.Context, id string) (model.TransferState, error)
	Retry(ctx context.Context, id string) (model.TransferState, error)
	RetryAll(ctx context.Context, accountID, errorCode string) (int, error)
}

// transferCtl 取传输控制面；未装配返回错误（由调用方转成 500）。
func (s *Server) transferCtl() (transferController, error) {
	if s.svc == nil {
		return nil, model.E(model.CodeSysInternal, "服务层未装配")
	}
	eng := s.svc.Engine()
	if eng == nil {
		return nil, model.E(model.CodeSysInternal, "传输引擎未装配")
	}
	return eng, nil
}

// writeTransferState 统一回 `{state, taskId}`（契约 data.properties.state）。
func writeTransferState(w http.ResponseWriter, r *http.Request, id string, st model.TransferState) {
	WriteOK(w, r, map[string]any{"state": string(st), "taskId": id})
}

// handlePauseTransfer 实现 POST /transfers/{taskId}/pause。
//
// 语义（契约）："保留位图与会话，可续传"。所以暂停**不是**取消——
// 分片位图与远端 uploadId 全部保留，续跑时从下一片继续，不重传。
func (s *Server) handlePauseTransfer(w http.ResponseWriter, r *http.Request) {
	eng, err := s.transferCtl()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "id")
	st, perr := eng.Pause(r.Context(), id)
	if perr != nil {
		WriteError(w, r, perr)
		return
	}
	WriteOK(w, r, map[string]any{"state": string(st), "taskId": id})
}

// handleResumeTransfer 实现 POST /transfers/{taskId}/resume。
func (s *Server) handleResumeTransfer(w http.ResponseWriter, r *http.Request) {
	eng, err := s.transferCtl()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "id")
	st, rerr := eng.Resume(r.Context(), id)
	if rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	writeTransferState(w, r, id, st)
}

// handleRetryTransfer 实现 POST /transfers/{taskId}/retry。
//
// 契约的"重置 retry_count"落在 `Attempt=0` 与 `NextRetryAt=nil` 上；
// 分片位图**不清**——重试的语义是"再试一次没传完的部分"，不是"从头再来"。
func (s *Server) handleRetryTransfer(w http.ResponseWriter, r *http.Request) {
	eng, err := s.transferCtl()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "id")
	st, rerr := eng.Retry(r.Context(), id)
	if rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	writeTransferState(w, r, id, st)
}

// retryAllBody 是 POST /transfers/retry-all 的请求体（**整体可选**）。
//
// 契约里 requestBody 不是 required：不带体的 `POST /transfers/retry-all`
// 表示"重试全部失败任务"。所以这里不能直接用 decodeJSON（空体即 400），
// 要先判 ContentLength。
type retryAllBody struct {
	Filter struct {
		AccountID string `json:"accountId"`
		Code      string `json:"code"`
	} `json:"filter"`
}

// handleRetryAllTransfers 实现 POST /transfers/retry-all。
func (s *Server) handleRetryAllTransfers(w http.ResponseWriter, r *http.Request) {
	eng, err := s.transferCtl()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var body retryAllBody
	if r.Body != nil && r.ContentLength != 0 {
		if derr := decodeJSON(w, r, &body); derr != nil {
			WriteError(w, r, derr)
			return
		}
	}
	n, rerr := eng.RetryAll(r.Context(), body.Filter.AccountID, body.Filter.Code)
	if rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	s.opt.Logger.Info("transfer.retry_all",
		"account", body.Filter.AccountID, "code", body.Filter.Code, "retried", n)
	WriteOK(w, r, map[string]any{"retried": n})
}
