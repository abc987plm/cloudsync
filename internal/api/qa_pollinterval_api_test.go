// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_pollinterval_api_test.go —— 独立回归验证：建盘 pollInterval 的端点行为。
//
// 契约（P0 十七轮：ad286b7 + 73b6430 + cb7b210）：
//   - 未指定 pollInterval → 取设置项 sync.poll_interval_sec（默认 90；**不是** 300）；
//   - 设置项非法/越界（<10 或 >3600）→ 建盘仍 90 成功并留 WARN；
//   - 显式 pollInterval 必须在 10~3600 之间，越界 → 400 PARAM_INVALID；
//   - 显式合法值原样落库（30 不得被钳成 300）。
//
// 本文件额外覆盖实现方用例没打的边界：10 / 3600（闭区间端点）、3601 / 5000
// （上限越界 400）、设置项脏值 "abc" / "3601"。
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// qaCreateRoot 建一个同步盘并返回落库的 root（非 201 直接 Fatal）。
func qaCreateRoot(t *testing.T, a *apiHarness, cloudRel string, pollInterval int) model.SyncRoot {
	t.Helper()
	local := filepath.Join(a.dir, "qa-local-"+cloudRel)
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatalf("建本地根失败: %v", err)
	}
	body := map[string]any{
		"accountId": a.accID, "cloudPath": cloudRel, "localPath": local,
		"direction": "bidir",
	}
	if pollInterval != 0 {
		body["pollInterval"] = pollInterval
	}
	rec := a.do(http.MethodPost, "/api/v1/sync-roots", body)
	data := a.mustStatus(rec, http.StatusCreated)
	var created struct {
		Root model.SyncRoot `json:"root"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("创建响应解析失败: %v %s", err, data)
	}
	return created.Root
}

// TestQASyncRootPollIntervalEndpoints 端点级周期解析（干净库 / 设置 / 显式 / 越界）。
func TestQASyncRootPollIntervalEndpoints(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	// ① 干净库：未指定 → 设置默认 90（**不是** model 的 300）。
	if got := qaCreateRoot(t, a, "qa-poll-default", 0).PollInterval; got != 90 {
		t.Fatalf("干净库建盘未指定周期应为 90，got %d", got)
	}
	// ② 端点值本身合法：10 与 3600 必须原样落库。
	if got := qaCreateRoot(t, a, "qa-poll-min", 10).PollInterval; got != 10 {
		t.Fatalf("显式 pollInterval=10（下限）应保留，got %d", got)
	}
	if got := qaCreateRoot(t, a, "qa-poll-max", 3600).PollInterval; got != 3600 {
		t.Fatalf("显式 pollInterval=3600（上限）应保留，got %d", got)
	}
	// ③ 显式 30 不得被模型层钳成 300（原下限 60 时代的隐性契约违背）。
	if got := qaCreateRoot(t, a, "qa-poll-30", 30).PollInterval; got != 30 {
		t.Fatalf("显式 pollInterval=30 应保留 30，got %d", got)
	}
	// ④ 显式越界（上限）→ 400，且不得落库。
	for _, v := range []int{3601, 5000} {
		local := filepath.Join(a.dir, "qa-local-bad")
		if err := os.MkdirAll(local, 0o755); err != nil {
			t.Fatal(err)
		}
		rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
			"accountId": a.accID, "cloudPath": "qa-poll-bad",
			"localPath": local, "direction": "bidir", "pollInterval": v,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("pollInterval=%d 应 400，got %d %s", v, rec.Code, rec.Body.String())
		}
	}

	// ⑤ 设置项被写成越界值 → 建盘仍 90（不阻断，落默认）。
	ctx := t.Context()
	// 明确覆盖任务口径里的"设置写 5"（低于下限）。
	if err := a.svc.Store().Settings().Set(ctx, SettingKeyPollIntervalSec, "global", "5"); err != nil {
		t.Fatalf("写设置失败: %v", err)
	}
	if got := qaCreateRoot(t, a, "qa-poll-set-under", 0).PollInterval; got != 90 {
		t.Fatalf("设置写 5（低于下限）时建盘应回落 90，got %d", got)
	}
	if err := a.svc.Store().Settings().Set(ctx, SettingKeyPollIntervalSec, "global", "3601"); err != nil {
		t.Fatalf("写设置失败: %v", err)
	}
	if got := qaCreateRoot(t, a, "qa-poll-set-over", 0).PollInterval; got != 90 {
		t.Fatalf("设置越界时建盘应回落 90，got %d", got)
	}
	// ⑥ 设置项是脏值（非整数）→ 建盘仍 90。
	if err := a.svc.Store().Settings().Set(ctx, SettingKeyPollIntervalSec, "global", "abc"); err != nil {
		t.Fatalf("写设置失败: %v", err)
	}
	if got := qaCreateRoot(t, a, "qa-poll-set-dirty", 0).PollInterval; got != 90 {
		t.Fatalf("设置脏值时建盘应回落 90，got %d", got)
	}
	// ⑦ 设置项合法值 → 建盘跟随（生产主路径）。
	if err := a.svc.Store().Settings().Set(ctx, SettingKeyPollIntervalSec, "global", "120"); err != nil {
		t.Fatalf("写设置失败: %v", err)
	}
	if got := qaCreateRoot(t, a, "qa-poll-set-ok", 0).PollInterval; got != 120 {
		t.Fatalf("设置 120 时建盘应落 120，got %d", got)
	}
}

// TestQARestoredFilesGetUploaded 恢复出来的文件必须真的能同步上去（端到端）：
// 建盘 → service 恢复快照文件 → 首次对账把"仅本地"上传 → 云端 stat 可见。
//
// 这一条补齐了"恢复之后呢"的验证：恢复只把文件放回本地，若紧随其后的对账
// 没有把它们当"仅本地"上传，用户看到的就是"文件回来了但没上云"。
func TestQARestoredFilesGetUploaded(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	local := filepath.Join(a.dir, "qa-restore-sync")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	acc, err := a.svc.Store().Accounts().Get(t.Context(), a.accID)
	if err != nil {
		t.Fatalf("读账号失败: %v", err)
	}
	// 造解绑快照（与 unbind.go 同格式）。
	snap := filepath.Join(local, ".cloudsync-trash", "unbind-20260101-120000")
	if err := os.MkdirAll(filepath.Join(snap, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, _ := json.Marshal(map[string]any{
		"version": 1, "at": "2026-01-01T12:00:00Z",
		"cloudRelPath": "qa-restore-sync", "driveId": acc.DriveID,
		"alias": acc.Alias, "localPath": local,
	})
	if err := os.WriteFile(filepath.Join(snap, ".cloudsync-snapshot.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, body := range map[string]string{"back.txt": "BACK", "sub/nested.txt": "NESTED"} {
		p := filepath.Join(snap, filepath.FromSlash(rel))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "qa-restore-sync", "localPath": local,
		"direction": "bidir",
	})
	data := a.mustStatus(rec, http.StatusCreated)
	var created struct {
		LocalRestore struct {
			Restored int  `json:"restored"`
			Skipped  bool `json:"skipped"`
		} `json:"localRestore"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("创建响应解析失败: %v %s", err, data)
	}
	if created.LocalRestore.Skipped || created.LocalRestore.Restored != 2 {
		t.Fatalf("应同步恢复 2 个文件: %+v", created.LocalRestore)
	}

	// 首次对账异步触发：轮询云端 stat，直到两个恢复文件都可见。
	for _, rel := range []string{"back.txt", "sub/nested.txt"} {
		deadline := 30
		ok := false
		for i := 0; i < deadline*4; i++ {
			rec := a.do(http.MethodGet, "/api/v1/files/stat?path="+
				url.QueryEscape(a.vpath("qa-restore-sync/"+rel)), nil)
			if rec.Code == http.StatusOK {
				ok = true
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if !ok {
			t.Fatalf("恢复的文件 %s 在 30s 内未出现在云端（恢复后没有被同步上传）", rel)
		}
	}
}

// TestQAStartCtxCancelDoesNotKillWatching 真实 Start 路径下的关键回归：
// Server.Start(ctx) 把启动 ctx 记进 baseCtx 时必须 `context.WithoutCancel` 化——
// 否则启动 ctx 一旦取消（父 ctx 结束/优雅退出早期），新盘的实时监听又会被
// 建到一个已取消的 ctx 上，症状与 P0 十六轮完全一样。
//
// 为什么必须走真 Start：实现方的 TestSyncRootCreateWatchUsesServiceContext
// 直接 `s.baseCtx = context.WithValue(context.Background(), ...)` 注入，
// 会把 Start 里的 WithoutCancel 整段跳过——把 WithoutCancel 去掉它依然 PASS
// （QA 变异实测），是个"看起来能抓住回归、实际抓不住"的用例。
func TestQAStartCtxCancelDoesNotKillWatching(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	startCtx, cancelStart := context.WithCancel(context.Background())
	startCtx = context.WithValue(startCtx, qaStartCtxKey{}, "start-ctx")
	if _, err := a.s.Start(startCtx); err != nil {
		t.Fatalf("启动服务失败: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = a.s.Shutdown(shutCtx)
	})
	// Start 内部会装配真 watchMgr，这里换成假体以观测 StartRoot 收到的 ctx。
	fake := &fakeWatchMgr{}
	a.s.mu.Lock()
	a.s.watchMgr = fake
	a.s.mu.Unlock()

	cancelStart() // 启动 ctx 被取消（父 ctx 结束）

	local := filepath.Join(a.dir, "qa-start-ctx")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "qa-start-ctx", "localPath": local,
		"direction": "bidir",
	})
	a.mustStatus(rec, http.StatusCreated)

	if len(fake.ctxs) != 1 {
		t.Fatalf("建盘后应启动 1 次监听，实际 %d", len(fake.ctxs))
	}
	got := fake.ctxs[0]
	if got == nil {
		t.Fatal("StartRoot 收到 nil ctx")
	}
	if err := got.Err(); err != nil {
		t.Fatalf("启动 ctx 取消后，StartRoot 收到的 ctx 也已取消（baseCtx 未 WithoutCancel 化）: %v", err)
	}
	if v, _ := got.Value(qaStartCtxKey{}).(string); v != "start-ctx" {
		t.Fatalf("WithoutCancel 必须保留 ctx 值（可用于日志/追踪串联），got %v", v)
	}
}

// qaStartCtxKey 是启动 ctx 的标记键。
type qaStartCtxKey struct{}

// ---- 契约面补充断言（按 CONTRACT-DELTA #16/#17 与 openapi 十七轮回写） ----

// TestQARestoreReportContractShape localRestore 必须**恒返回**六字段：
// 首次绑定（回收站无 unbind-*）→ skipped=true / reason=no_snapshot / failed=[]；
// 关闭开关 → skipped=true / reason=disabled，一个文件都不动。
func TestQARestoreReportContractShape(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := t.Context()

	post := func(cloudRel string, local string) map[string]json.RawMessage {
		t.Helper()
		rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
			"accountId": a.accID, "cloudPath": cloudRel, "localPath": local,
			"direction": "bidir",
		})
		data := a.mustStatus(rec, http.StatusCreated)
		var env struct {
			LocalRestore map[string]json.RawMessage `json:"localRestore"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatalf("响应解析失败: %v %s", err, data)
		}
		return env.LocalRestore
	}
	// ① 首次绑定：六字段齐全 + no_snapshot + failed 是 []（不是 null）。
	local := filepath.Join(a.dir, "qa-shape-fresh")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	lr := post("qa-shape-fresh", local)
	for _, k := range []string{"restored", "skippedSame", "renamed", "failed", "skipped", "reason"} {
		if _, ok := lr[k]; !ok {
			t.Fatalf("localRestore 缺字段 %q（契约要求恒返回六字段）: %v", k, lr)
		}
	}
	if string(lr["failed"]) != "[]" {
		t.Fatalf("failed 必须是空数组 []（不能是 null）: %s", lr["failed"])
	}
	if string(lr["skipped"]) != "true" || string(lr["reason"]) != `"no_snapshot"` {
		t.Fatalf("首次绑定应为 skipped/no_snapshot: skipped=%s reason=%s",
			lr["skipped"], lr["reason"])
	}

	// ② 开关关闭：有快照也不动，reason=disabled。
	local2 := filepath.Join(a.dir, "qa-shape-disabled")
	snap := filepath.Join(local2, ".cloudsync-trash", "unbind-20260102-000000")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	acc, err := a.svc.Store().Accounts().Get(ctx, a.accID)
	if err != nil {
		t.Fatalf("读账号失败: %v", err)
	}
	manifest, _ := json.Marshal(map[string]any{
		"version": 1, "cloudRelPath": "qa-shape-disabled", "driveId": acc.DriveID,
	})
	if err := os.WriteFile(filepath.Join(snap, ".cloudsync-snapshot.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "keep.txt"), []byte("KEEP"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.svc.Store().Settings().Set(ctx, "sync.restore_trash_on_rebind", "global", "false"); err != nil {
		t.Fatalf("写开关失败: %v", err)
	}
	lr2 := post("qa-shape-disabled", local2)
	if string(lr2["skipped"]) != "true" || string(lr2["reason"]) != `"disabled"` {
		t.Fatalf("开关关闭应为 skipped/disabled: skipped=%s reason=%s", lr2["skipped"], lr2["reason"])
	}
	if string(lr2["restored"]) != "0" {
		t.Fatalf("开关关闭不得恢复文件: restored=%s", lr2["restored"])
	}
	if _, serr := os.Stat(filepath.Join(local2, "keep.txt")); !os.IsNotExist(serr) {
		t.Fatal("开关关闭时快照文件绝不能被放回同步盘根")
	}
	if _, serr := os.Stat(filepath.Join(snap, "keep.txt")); serr != nil {
		t.Fatalf("开关关闭时快照必须原地保留: %v", serr)
	}
}

// TestQAListSyncRootsEchoesPollInterval 列表端点回显的 pollInterval 必须就是
// "落库生效值"（客户端据此判断实际周期，不能与设置口径脱节）。
//
// 注：契约文档（openapi /sync-roots/{syncRootId} 的 GET「同步盘详情」与 PATCH）
// 在实现里**不存在**（registerSyncRoutes 只有 list/create/delete/states/confirm/
// conflict/reconcile），因此这里退化为用 GET /sync-roots 列表断言。见报告 P2-5。
func TestQAListSyncRootsEchoesPollInterval(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	def := qaCreateRoot(t, a, "qa-echo-default", 0) // 未指定 → 90
	low := qaCreateRoot(t, a, "qa-echo-30", 30)     // 显式 30 → 原样

	data := a.mustStatus(a.do(http.MethodGet, "/api/v1/sync-roots", nil), http.StatusOK)
	var roots []model.SyncRoot
	if err := json.Unmarshal(data, &roots); err != nil {
		t.Fatalf("GET /sync-roots 解析失败: %v %s", err, data)
	}
	got := map[string]int{}
	for _, r := range roots {
		got[r.ID] = r.PollInterval
	}
	if v, ok := got[def.ID]; !ok || v != 90 {
		t.Fatalf("列表回显默认盘应为 90，got %d（存在=%v）", v, ok)
	}
	if v, ok := got[low.ID]; !ok || v != 30 {
		t.Fatalf("列表回显显式 30 的盘应为 30（不得回显 300），got %d（存在=%v）", v, ok)
	}
}
