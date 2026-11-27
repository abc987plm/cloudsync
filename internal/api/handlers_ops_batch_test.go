// handlers_ops_batch_test.go：本轮 12 个端点的 API 级用例（sync 5 + transfers 6 + proxy 1）。
//
// 分层原则（避免用例互相重复、也避免"测了等于没测"）：
//   - **本文件只锁 API 层职责**：路由是否可达、状态码映射、参数校验、
//     响应形状、以及"落库了什么"。
//   - 状态机本身（Pause 的在飞/排队分支、Retry 的位图保留、对账暂停的
//     断点续跑）由 `internal/transport/engine_control_test.go` 与
//     `internal/sync/reconcile_progress_test.go` 覆盖——那才是它们的位置。
//   - 因此这里对 Pause/Retry 只断言**非法迁移的 409** 与**不存在的 404**，
//     以及在允许迁移时"接口回报的目标态"，不去抢 worker 的时序。
//
// 覆盖矩阵：
//
//	GET   /transfers/settings                默认值 / effective 段 / 未知键忽略
//	PATCH /transfers/settings                部分更新 / 越界 400 / 零值语义
//	POST  /transfers/{id}/pause|resume|retry 404 / 409 / 允许迁移的回报态
//	POST  /transfers/retry-all               空体 / 过滤 / 计数
//	POST  /conflicts/{id}/resolve            400 非法裁决 / 409 已裁决 / 200 ignored
//	PATCH /sync-roots/{id}                   部分更新 / 404 / 400 方向变更 / 400 越界
//	GET   /sync-roots/{id}/reconcile/progress 无轮次 → idle / 有轮次 → 相位透出
//	POST  /sync-roots/{id}/reconcile/pause    无轮次 409 / 幂等 / 置 paused
//	GET   /proxy/test                        直连成功/失败 / 参数校验（全部本地，不出网）

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	cloudsync "github.com/cloudsync/drive/internal/sync"
)

// mustUnmarshal 把响应 data 解到 v（失败即 Fatal，避免用例在零值上继续跑）。
func mustUnmarshal(t *testing.T, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("data 解析失败: %v\n%s", err, raw)
	}
}

// mustEnvelopeCode 取错误响应壳里的业务码（成功时是数字 0，故按字符串归一）。
func mustEnvelopeCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if s, ok := decodeEnvelope(t, rec.Body.String()).Code.(string); ok {
		return s
	}
	t.Fatalf("响应 code 不是字符串（预期错误响应）: %s", rec.Body.String())
	return ""
}

// urlEncode 把目标地址编码进查询串（httptest 的 URL 含 ":"、"//"）。
func urlEncode(s string) string { return url.QueryEscape(s) }

// seedTransfer 落库一条指定状态的传输任务（不经引擎，避免 worker 抢跑）。
//
// 只用于 failed / paused / done 这些**引擎不会主动消费**的状态；
// 落 queued 会被单 worker 立刻领走，用例就变成测时序了。
//
// MaxAttempt 刻意设为 1：retry / resume 会把任务推回 queued，worker 随即真的
// 去执行它（mock 驱动必然失败）。若沿用默认的 5 次，失败后要按指数退避
// **睡最多 30 秒**——那个 goroutine 会活得比测试久，等 t.TempDir 关掉库之后
// 它还在写，于是在 database/sql 的 Rows.close 里崩（并行跑全仓时随机触发）。
// 设成 1 让首次失败即成终态：状态迁移测到了，退避睡眠不会发生。
func seedTransfer(t *testing.T, a *apiHarness, id string, st model.TransferState) *model.TransferTask {
	t.Helper()
	task := &model.TransferTask{
		ID: id, Kind: model.TransferDownload, AccountID: a.accID,
		SrcPath: a.vpath("src.bin"), DstPath: "/tmp/" + id,
		State: st, Attempt: 3, MaxAttempt: 1,
		Size: 1024, ErrorCode: "NET_TIMEOUT", ErrorDetail: "seed",
	}
	if err := a.svc.Store().Transfers().Create(context.Background(), task); err != nil {
		t.Fatalf("落库传输任务 %s 失败: %v", id, err)
	}
	return task
}

// ---- 1. /transfers/settings ----

// TestTransferSettingsDefaults 未写过任何设置时返回契约默认值。
func TestTransferSettingsDefaults(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	data := a.mustStatus(a.do(http.MethodGet, "/api/v1/transfers/settings", nil), http.StatusOK)

	var got transferSettings
	mustUnmarshal(t, data, &got)
	if got.UpConcurrency != DefaultTransferConcurrency ||
		got.DownConcurrency != DefaultTransferConcurrency ||
		got.PerAccountConcurrency != DefaultTransferConcurrency ||
		got.ChunkConcurrency != DefaultTransferConcurrency {
		t.Fatalf("四个闸门默认值应为 %d: %+v", DefaultTransferConcurrency, got)
	}
	if got.ChunkSizeDefault != DefaultTransferChunkSize {
		t.Fatalf("chunkSizeDefault = %d，期望 %d", got.ChunkSizeDefault, DefaultTransferChunkSize)
	}
	if got.UpLimitKBps != 0 || got.DownLimitKBps != 0 || got.TaskLimitKBps != 0 {
		t.Fatalf("限速默认应为 0（不限速）: %+v", got)
	}
	// globalConcurrency 是只读汇总（up + down），前端靠它做 1.0/1.1 兼容。
	if got.GlobalConcurrency != got.UpConcurrency+got.DownConcurrency {
		t.Fatalf("globalConcurrency = %d，期望 up+down = %d",
			got.GlobalConcurrency, got.UpConcurrency+got.DownConcurrency)
	}
	// effective 是"展示用派生段"：harness 有 1 个账号，应当出现 1 条。
	if len(got.Effective) != 1 {
		t.Fatalf("effective 应有 1 条（harness 一个账号），实际 %d: %+v",
			len(got.Effective), got.Effective)
	}
	if got.Effective[0].AccountID != a.accID {
		t.Fatalf("effective.accountId = %q，期望 %q", got.Effective[0].AccountID, a.accID)
	}
	// 从未探测过能力快照 → 只能受 global/perAccount 限制，不能自称 driverCap。
	if by := got.Effective[0].LimitedBy; by != "global" && by != "perAccount" {
		t.Fatalf("limitedBy = %q，无能力快照时不应为 driverCap", by)
	}
}

// TestTransferSettingsPatch 部分更新：只改上传并发，其它字段不许被顺手改掉。
func TestTransferSettingsPatch(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	rec := a.do(http.MethodPatch, "/api/v1/transfers/settings",
		map[string]any{"upConcurrency": 2, "upLimitKBps": 512})
	data := a.mustStatus(rec, http.StatusOK)

	var got transferSettings
	mustUnmarshal(t, data, &got)
	if got.UpConcurrency != 2 || got.UpLimitKBps != 512 {
		t.Fatalf("更新未生效: %+v", got)
	}
	if got.DownConcurrency != DefaultTransferConcurrency {
		t.Fatalf("未提供的 downConcurrency 被改成了 %d（应保持默认 %d）",
			got.DownConcurrency, DefaultTransferConcurrency)
	}
	// 再 GET 一次确认真落库了，而不是只在响应里算出来的。
	data = a.mustStatus(a.do(http.MethodGet, "/api/v1/transfers/settings", nil), http.StatusOK)
	mustUnmarshal(t, data, &got)
	if got.UpConcurrency != 2 {
		t.Fatalf("GET 读回 upConcurrency = %d，期望 2", got.UpConcurrency)
	}
}

// TestTransferSettingsPatchRejects 三类越界都必须 400，且**一个键都不写**。
func TestTransferSettingsPatchRejects(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	cases := []struct {
		name string
		body map[string]any
	}{
		{"并发超上限", map[string]any{"upConcurrency": 99}},
		{"并发为 0", map[string]any{"downConcurrency": 0}},
		{"限速为负", map[string]any{"upLimitKBps": -1}},
		{"分片过小", map[string]any{"chunkSizeDefault": 1024}},
		{"同请求里一好一坏", map[string]any{"chunkConcurrency": 3, "perAccountConcurrency": 999}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := a.do(http.MethodPatch, "/api/v1/transfers/settings", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400：%s", rec.Code, rec.Body.String())
			}
		})
	}
	// 关键：上面那个"一好一坏"的请求里 chunkConcurrency=3 是合法值，
	// 但整单被拒，所以它**不能**落库（校验全通过才写，避免半生效配置）。
	data := a.mustStatus(a.do(http.MethodGet, "/api/v1/transfers/settings", nil), http.StatusOK)
	var got transferSettings
	mustUnmarshal(t, data, &got)
	if got.ChunkConcurrency != DefaultTransferConcurrency {
		t.Fatalf("被拒的 PATCH 里的合法字段仍被写入：chunkConcurrency = %d（期望默认 %d）",
			got.ChunkConcurrency, DefaultTransferConcurrency)
	}
}

// TestTransferSettingsIgnoresGlobalConcurrency 契约：globalConcurrency 写入被忽略。
func TestTransferSettingsIgnoresGlobalConcurrency(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	rec := a.do(http.MethodPatch, "/api/v1/transfers/settings",
		map[string]any{"globalConcurrency": 32})
	data := a.mustStatus(rec, http.StatusOK)
	var got transferSettings
	mustUnmarshal(t, data, &got)
	if got.UpConcurrency != DefaultTransferConcurrency ||
		got.DownConcurrency != DefaultTransferConcurrency {
		t.Fatalf("globalConcurrency 不该影响方向闸门: %+v", got)
	}
}

// ---- 2. /transfers/{id}/pause|resume|retry ----

// TestTransferControlNotFound 三个控制端点对不存在的任务都回 404。
func TestTransferControlNotFound(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	for _, act := range []string{"pause", "resume", "retry"} {
		rec := a.do(http.MethodPost, "/api/v1/transfers/nope/"+act, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s 不存在的任务状态码 = %d，期望 404：%s",
				act, rec.Code, rec.Body.String())
		}
	}
}

// TestTransferControlInvalidTransitions 已结束的任务不许暂停/恢复/重试（409）。
func TestTransferControlInvalidTransitions(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedTransfer(t, a, "t-done", model.TransferDone)
	seedTransfer(t, a, "t-failed", model.TransferFailed)

	// done → pause 应 409（已结束的任务没有"暂停"语义）。
	if rec := a.do(http.MethodPost, "/api/v1/transfers/t-done/pause", nil); rec.Code != http.StatusConflict {
		t.Fatalf("暂停已完成任务状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
	// failed → resume 应 409（要重试请走 retry，不是 resume）。
	if rec := a.do(http.MethodPost, "/api/v1/transfers/t-failed/resume", nil); rec.Code != http.StatusConflict {
		t.Fatalf("恢复失败任务状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
	// done → retry 应 409（只有 failed/canceled 可重试）。
	if rec := a.do(http.MethodPost, "/api/v1/transfers/t-done/retry", nil); rec.Code != http.StatusConflict {
		t.Fatalf("重试已完成任务状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
}

// TestTransferResumeAndRetryReturnTargetState 合法迁移：接口回报目标态。
//
// 只断言**响应里的 state**，不再去 GET 复核：retry 会把任务推回 queued，
// 单 worker 可能立刻领走它（列表 end-to-end 的行为由 transport 包锁）。
func TestTransferResumeAndRetryReturnTargetState(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedTransfer(t, a, "t-paused", model.TransferPaused)
	seedTransfer(t, a, "t-fail", model.TransferFailed)

	data := a.mustStatus(a.do(http.MethodPost, "/api/v1/transfers/t-paused/resume", nil), http.StatusOK)
	var got map[string]any
	mustUnmarshal(t, data, &got)
	if got["state"] != string(model.TransferQueued) {
		t.Fatalf("resume 回报 state = %v，期望 queued", got["state"])
	}
	if got["taskId"] != "t-paused" {
		t.Fatalf("resume 回报 taskId = %v，期望 t-paused", got["taskId"])
	}

	data = a.mustStatus(a.do(http.MethodPost, "/api/v1/transfers/t-fail/retry", nil), http.StatusOK)
	mustUnmarshal(t, data, &got)
	if got["state"] != string(model.TransferQueued) {
		t.Fatalf("retry 回报 state = %v，期望 queued", got["state"])
	}
}

// TestRetryAllEmptyBodyAndFilter 空体=全量重试；带过滤只重试匹配项。
func TestRetryAllEmptyBodyAndFilter(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedTransfer(t, a, "t-f1", model.TransferFailed)
	seedTransfer(t, a, "t-f2", model.TransferFailed)
	seedTransfer(t, a, "t-ok", model.TransferDone)

	// 空体：契约里 requestBody 非 required。
	data := a.mustStatus(a.do(http.MethodPost, "/api/v1/transfers/retry-all", nil), http.StatusOK)
	var got map[string]any
	mustUnmarshal(t, data, &got)
	if n, _ := got["retried"].(float64); int(n) != 2 {
		t.Fatalf("空体 retry-all 重试 %v 条，期望 2（两条 failed，done 不算）", got["retried"])
	}

	// 带过滤：错误码不匹配 → 0 条。
	seedTransfer(t, a, "t-f3", model.TransferFailed)
	data = a.mustStatus(a.do(http.MethodPost, "/api/v1/transfers/retry-all",
		map[string]any{"filter": map[string]any{"code": "NO_SUCH_CODE"}}), http.StatusOK)
	mustUnmarshal(t, data, &got)
	if n, _ := got["retried"].(float64); int(n) != 0 {
		t.Fatalf("错误码不匹配时重试 %v 条，期望 0", got["retried"])
	}
}

// ---- 3. POST /conflicts/{conflictId}/resolve ----

// seedConflict 落库一条 open 冲突。
func seedConflict(t *testing.T, a *apiHarness, id, rootID, relPath string) {
	t.Helper()
	rec := &model.ConflictRecord{
		ID: id, SyncRootID: rootID, RelPath: relPath,
		State: model.ConflictOpen, Strategy: model.ConflictManual,
		CreatedAt: 1700000000000,
	}
	if err := a.svc.Store().Conflicts().Create(context.Background(), rec); err != nil {
		t.Fatalf("落库冲突 %s 失败: %v", id, err)
	}
}

// TestResolveConflictByID 按 id 裁决：400 / 404→409 / 200 ignored / 重复裁决 409。
func TestResolveConflictByID(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-c", "docsC", model.DirBidir)
	seedConflict(t, a, "c-1", "r-c", "dup.txt")

	// 非法裁决 → 400（先校验再查库，不存在的 id 也不该先撞 409）。
	rec := a.do(http.MethodPost, "/api/v1/conflicts/nope/resolve",
		map[string]any{"resolution": "maybe_win"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法裁决状态码 = %d，期望 400：%s", rec.Code, rec.Body.String())
	}

	// 不存在的冲突 → 409 SYS_CONFLICT_GONE（契约写 410，全局码表是 409，
	// 与按路径裁决的既有端点保持一致；见 handlers_conflicts.go 注释）。
	rec = a.do(http.MethodPost, "/api/v1/conflicts/nope/resolve",
		map[string]any{"resolution": "ignore"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("不存在的冲突状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
	if code := mustEnvelopeCode(t, rec); code != string(model.CodeSysConflictGone) {
		t.Fatalf("错误码 = %s，期望 SYS_CONFLICT_GONE", code)
	}

	// 正常裁决 ignore：只改状态，不动文件（这也是本用例选 ignore 的原因）。
	data := a.mustStatus(a.do(http.MethodPost, "/api/v1/conflicts/c-1/resolve",
		map[string]any{"resolution": "ignore"}), http.StatusOK)
	var got map[string]any
	mustUnmarshal(t, data, &got)
	if got["state"] != string(model.ConflictIgnored) {
		t.Fatalf("ignore 后 state = %v，期望 ignored", got["state"])
	}
	if got["relPath"] != "dup.txt" {
		t.Fatalf("响应应回带 relPath 便于前端定位，实际 %v", got["relPath"])
	}

	// 再裁一次 → 已不是 open → 409。
	rec = a.do(http.MethodPost, "/api/v1/conflicts/c-1/resolve",
		map[string]any{"resolution": "ignore"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复裁决状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
}

// ---- 4. PATCH /sync-roots/{id} ----

// TestUpdateSyncRootPartial 只改排除规则：其它配置与运行时状态一律不动。
func TestUpdateSyncRootPartial(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	root := seedRoot(t, a, "r-edit", "docsEdit", model.DirBidir)
	// 先写一条错误状态，验证"改配置不会顺手清掉故障线索"。
	if err := a.svc.Store().SyncRoots().UpdateState(context.Background(), root.ID,
		model.SyncRootError, model.PausedByNone, "NET_TIMEOUT", "上次失败原因"); err != nil {
		t.Fatalf("预置错误状态失败: %v", err)
	}

	data := a.mustStatus(a.do(http.MethodPatch, "/api/v1/sync-roots/r-edit",
		map[string]any{"excludeRules": "*.tmp\nnode_modules/**"}), http.StatusOK)
	var got model.SyncRoot
	mustUnmarshal(t, data, &got)
	if got.ExcludeRules == "" {
		t.Fatalf("excludeRules 未写入: %+v", got)
	}
	if got.State != model.SyncRootError || got.ErrorCode != "NET_TIMEOUT" {
		t.Fatalf("运行时状态被配置更新污染: state=%s code=%s", got.State, got.ErrorCode)
	}
	if got.Direction != model.DirBidir || got.DeletePolicy != root.DeletePolicy {
		t.Fatalf("未提供的字段被改动: direction=%s deletePolicy=%s", got.Direction, got.DeletePolicy)
	}
}

// TestUpdateSyncRootRejectsDirection 方向变更必须走确认流端点，这里 400。
func TestUpdateSyncRootRejectsDirection(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-dir", "docsDir", model.DirBidir)
	rec := a.do(http.MethodPatch, "/api/v1/sync-roots/r-dir",
		map[string]any{"direction": "down_only"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH 改方向状态码 = %d，期望 400（应引导到 /direction 确认流）：%s",
			rec.Code, rec.Body.String())
	}
	// 同值不算变更：允许（前端整对象回填时会带上 direction）。
	if rec := a.do(http.MethodPatch, "/api/v1/sync-roots/r-dir",
		map[string]any{"direction": "bidir", "autoStart": false}); rec.Code != http.StatusOK {
		t.Fatalf("同值 direction 应被接受，状态码 = %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateSyncRootValidationAndNotFound 越界 400 / 不存在 404。
func TestUpdateSyncRootValidationAndNotFound(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-val", "docsVal", model.DirBidir)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"pollInterval 越界", map[string]any{"pollInterval": 5}},
		{"debounceMs 过小", map[string]any{"debounceMs": 100}},
		{"cacheLimit 为负", map[string]any{"cacheLimit": -1}},
		{"conflictPolicy 非法", map[string]any{"conflictPolicy": "whatever"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := a.do(http.MethodPatch, "/api/v1/sync-roots/r-val", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400：%s", rec.Code, rec.Body.String())
			}
		})
	}

	if rec := a.do(http.MethodPatch, "/api/v1/sync-roots/nope",
		map[string]any{"autoStart": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的盘状态码 = %d，期望 404：%s", rec.Code, rec.Body.String())
	}
}

// ---- 5. 对账进度与暂停/续跑 ----

// TestReconcileProgressIdle 没跑过对账 → idle + total=-1（不是 404）。
func TestReconcileProgressIdle(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-prog", "docsProg", model.DirBidir)

	data := a.mustStatus(a.do(http.MethodGet,
		"/api/v1/sync-roots/r-prog/reconcile/progress", nil), http.StatusOK)
	var got reconcileProgressView
	mustUnmarshal(t, data, &got)
	if got.Phase != phaseIdle {
		t.Fatalf("phase = %q，期望 idle", got.Phase)
	}
	if got.Total != -1 {
		t.Fatalf("total = %d，未知时必须是 -1（0 会被 UI 当成'总量为零'）", got.Total)
	}
	if got.ETAms != nil {
		t.Fatalf("idle 不该有 etaMs: %v", *got.ETAms)
	}

	// 不存在的盘 → 404（与其余同步盘端点同口径）。
	if rec := a.do(http.MethodGet, "/api/v1/sync-roots/nope/reconcile/progress", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的盘状态码 = %d，期望 404", rec.Code)
	}
}

// TestReconcilePauseResumeWithoutRun 没有在飞轮次时两个动作都 409。
func TestReconcilePauseResumeWithoutRun(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-np", "docsNP", model.DirBidir)

	if rec := a.do(http.MethodPost, "/api/v1/sync-roots/r-np/reconcile/pause", nil); rec.Code != http.StatusConflict {
		t.Fatalf("无轮次暂停状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
	if rec := a.do(http.MethodPost, "/api/v1/sync-roots/r-np/reconcile/resume", nil); rec.Code != http.StatusConflict {
		t.Fatalf("无轮次续跑状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
}

// TestReconcilePauseMarksTrackPaused 白盒：登记一个在飞轮次，暂停应
// ①回报 phase=paused、②真正调用 cancel（否则对账根本停不下来）、③幂等。
func TestReconcilePauseMarksTrackPaused(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	seedRoot(t, a, "r-run", "docsRun", model.DirBidir)

	canceled := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { // 模拟"对账正在跑"：等 cancel 后退出
		<-ctx.Done()
		close(canceled)
	}()
	a.s.beginReconcileTrack("r-run", "full", cancel)
	a.s.noteReconcileProgress("r-run", cloudsync.ReconcileProgress{
		Phase: phaseScanCloud, Scanned: 120, Total: -1,
	})

	// 进度可见。
	data := a.mustStatus(a.do(http.MethodGet,
		"/api/v1/sync-roots/r-run/reconcile/progress", nil), http.StatusOK)
	var got reconcileProgressView
	mustUnmarshal(t, data, &got)
	if got.Phase != phaseScanCloud || got.Scanned != 120 {
		t.Fatalf("进度未透出: %+v", got)
	}

	// 暂停。
	data = a.mustStatus(a.do(http.MethodPost,
		"/api/v1/sync-roots/r-run/reconcile/pause", nil), http.StatusOK)
	mustUnmarshal(t, data, &got)
	if got.Phase != phasePaused {
		t.Fatalf("暂停后 phase = %q，期望 paused", got.Phase)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("暂停没有真正取消对账 ctx（对账会继续跑到结束）")
	}

	// 幂等：再按一次仍是 200 + paused。
	data = a.mustStatus(a.do(http.MethodPost,
		"/api/v1/sync-roots/r-run/reconcile/pause", nil), http.StatusOK)
	mustUnmarshal(t, data, &got)
	if got.Phase != phasePaused {
		t.Fatalf("重复暂停后 phase = %q，期望 paused", got.Phase)
	}
}

// ---- 6. GET /proxy/test（全部本地，不出网） ----

// TestProxyTestDirect 用本地 httptest 服务端当目标，验证直连成功与失败两种结果。
func TestProxyTestDirect(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	data := a.mustStatus(a.do(http.MethodGet,
		"/api/v1/proxy/test?mode=direct&url="+urlEncode(srv.URL), nil), http.StatusOK)
	var got map[string]any
	mustUnmarshal(t, data, &got)
	if got["ok"] != true {
		t.Fatalf("直连本地服务应 ok=true: %+v", got)
	}
	if code, _ := got["statusCode"].(float64); int(code) != http.StatusNoContent {
		t.Fatalf("statusCode = %v，期望 204", got["statusCode"])
	}
	if _, ok := got["durMs"]; !ok {
		t.Fatalf("响应缺少 durMs: %+v", got)
	}

	// 关掉的端口 → ok=false 且仍回 200（"测出不通"是正常业务结果）。
	srv.Close()
	data = a.mustStatus(a.do(http.MethodGet,
		"/api/v1/proxy/test?mode=direct&url="+urlEncode(srv.URL), nil), http.StatusOK)
	mustUnmarshal(t, data, &got)
	if got["ok"] != false {
		t.Fatalf("目标不可达时 ok 应为 false: %+v", got)
	}
	if _, hasErr := got["error"]; !hasErr {
		t.Fatalf("失败时应回带 error 原文（排障需要）: %+v", got)
	}
}

// TestProxyTestValidation 参数校验：非法 url / 非法 mode / custom 缺 proxy。
func TestProxyTestValidation(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	cases := []struct {
		name  string
		query string
		want  int
	}{
		{"非 http url", "?url=ftp://example.com", http.StatusBadRequest},
		{"非法 mode", "?mode=weird&url=http://example.com", http.StatusBadRequest},
		{"custom 缺 proxy", "?mode=custom&url=http://example.com", http.StatusBadRequest},
		{"socks5 不支持", "?mode=custom&proxy=socks5://127.0.0.1:1080&url=http://example.com", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := a.do(http.MethodGet, "/api/v1/proxy/test"+tc.query, nil)
			if rec.Code != tc.want {
				t.Fatalf("状态码 = %d，期望 %d：%s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
