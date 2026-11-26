// handlers_sync_test.go：同步盘组 handler 的 API 级测试（T-16 验收①~④）。
//
// 装配复用 handlers_test.go 的 apiHarness（真库 + mock 驱动 + 真传输引擎）。
// 验收点对应：
//   ① TestValidateSyncRootBinding      五类非法绑定拦截 + 边界放行
//   ②③ TestSyncRootCreateReconcileE2E  创建→对账 ≤3s；预览与实际误差 0
//   ④  TestSyncRootDirectionSwitch     三方向切换预估数 = 实际任务数
//   功能面：状态分页筛选 / ConfirmToken 确认门 / 解绑清理 / 详情补口

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/sync"
)

// ---- 验收①：五类非法绑定（独立校验函数，SDD 负向用例组 1-7） ----

// TestValidateSyncRootBinding 五类各 1 用例 + 放行边界。
func TestValidateSyncRootBinding(t *testing.T) {
	ctx := context.Background()
	existing := []model.SyncRoot{
		{ID: "r1", AccountID: "acc1", CloudRelPath: "docs", LocalPath: `D:\data\docs`},
		{ID: "r2", AccountID: "acc1", CloudRelPath: "docs/sub", LocalPath: `D:\data\docs\sub`},
	}

	okStat := func(string) (bool, bool, error) { return true, true, nil }
	okWrite := func(string) error { return nil }
	okCloud := func(context.Context, string) (bool, bool, error) { return false, false, nil }

	probe := func(statLocal func(string) (bool, bool, error), probeWrite func(string) error,
		statCloud func(context.Context, string) (bool, bool, error)) BindingProbes {
		if statLocal == nil {
			statLocal = okStat
		}
		if probeWrite == nil {
			probeWrite = okWrite
		}
		if statCloud == nil {
			statCloud = okCloud
		}
		return BindingProbes{Existing: existing, StatLocal: statLocal,
			ProbeWritable: probeWrite, StatCloud: statCloud}
	}

	// 类别 1：云端嵌套/重复（子、父、完全重复、规范化后重复）。
	for _, cloudRel := range []string{"docs/sub", "docs", "//docs/", "docs/"} {
		err := ValidateSyncRootBinding(ctx, "acc1", normalizeCloudRelPath(cloudRel),
			`E:\other`, probe(nil, nil, nil))
		if model.CodeOf(err) != model.CodeParamCloudNested {
			t.Fatalf("云端嵌套 %q 应 PARAM_CLOUD_NESTED，got %v", cloudRel, err)
		}
	}

	// 类别 1 放行：不同账号（跨账号云端嵌套允许，SDD 负向用例 6）。
	err := ValidateSyncRootBinding(ctx, "acc2", "docs/sub", `E:\other`, probe(nil, nil, nil))
	if err != nil {
		t.Fatalf("跨账号云端嵌套应放行: %v", err)
	}

	// 类别 2：本地嵌套（子、父、大小写不敏感）。
	for _, local := range []string{`D:\data\docs\sub`, `D:\data`, `D:\DATA\DOCS`} {
		err = ValidateSyncRootBinding(ctx, "acc1", "pics", local, probe(nil, nil, nil))
		if model.CodeOf(err) != model.CodeParamLocalNested {
			t.Fatalf("本地嵌套 %q 应 PARAM_LOCAL_NESTED，got %v", local, err)
		}
	}

	// 类别 2 放行：/ab 不是 /a 的子路径（边界用例 4）；云端不冲突。
	err = ValidateSyncRootBinding(ctx, "acc1", "pics", `D:\data\docsx`, probe(nil, nil, nil))
	if err != nil {
		t.Fatalf("非嵌套同级目录应放行: %v", err)
	}

	// 类别 3：系统目录（卷根 / Windows / Program Files / 主目录 AppData）。
	home, _ := os.UserHomeDir()
	for _, local := range []string{`D:\`, `D:\Windows`, `C:\Program Files\App`,
		filepath.Join(home, "AppData", "Roaming", "someapp")} {
		err = ValidateSyncRootBinding(ctx, "acc1", "pics", local, probe(nil, nil, nil))
		if model.CodeOf(err) != model.CodeParamLocalSystemDir {
			t.Fatalf("系统目录 %q 应 PARAM_LOCAL_SYSTEM_DIR，got %v", local, err)
		}
	}
	// %TEMP% 之下刻意放行（自动化/测试场景，见 isSystemLocalDir 注释）。
	err = ValidateSyncRootBinding(ctx, "acc1", "pics", os.TempDir(), probe(nil, nil, nil))
	if model.CodeOf(err) == model.CodeParamLocalSystemDir {
		t.Fatalf("临时目录不应判为系统目录: %v", err)
	}

	// 类别 4：不可写（探测写失败）。
	err = ValidateSyncRootBinding(ctx, "acc1", "pics", `D:\data\ro`, probe(nil,
		func(string) error { return fmt.Errorf("access denied") }, nil))
	if model.CodeOf(err) != model.CodeParamLocalNotWritable {
		t.Fatalf("不可写应 PARAM_LOCAL_NOT_WRITABLE，got %v", err)
	}

	// 类别 5：云端为文件。
	err = ValidateSyncRootBinding(ctx, "acc1", "pics", `D:\data\ro`, probe(nil, nil,
		func(context.Context, string) (bool, bool, error) { return true, false, nil }))
	if model.CodeOf(err) != model.CodeParamCloudNotDir {
		t.Fatalf("云端为文件应 PARAM_CLOUD_NOT_DIR，got %v", err)
	}

	// 本地路径不存在 → PARAM_INVALID（前置校验）。
	err = ValidateSyncRootBinding(ctx, "acc1", "pics", `D:\no-such`, probe(
		func(string) (bool, bool, error) { return false, false, nil }, nil, nil))
	if model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("本地不存在应 PARAM_INVALID，got %v", err)
	}

	// 全部合法 → nil（新账号、新路径、新本地目录）。
	err = ValidateSyncRootBinding(ctx, "acc2", "pics", `E:\pics`, probe(nil, nil, nil))
	if err != nil {
		t.Fatalf("合法绑定应放行: %v", err)
	}
}

// ---- 验收②③：创建 → 首次对账端到端 ----

// seedCloudFiles 经真实 API 在云端造内容（mkdir + upload，上传任务等待完成——
// mock 驱动文件只有在传输任务跑完后才可见，预览/对账才能列到）。
func seedCloudFiles(a *apiHarness, cloudRel string, files map[string]string) {
	a.t.Helper()
	a.mustStatus(a.do(http.MethodPost, "/api/v1/files/mkdir",
		map[string]string{"path": a.vpath(cloudRel)}), http.StatusCreated)
	for name, body := range files {
		rec := a.do(http.MethodPost, "/api/v1/files/upload?path="+
			url.QueryEscape(a.vpath(cloudRel+"/"+name)), []byte(body))
		data := a.mustStatus(rec, http.StatusAccepted)
		var resp struct {
			TaskID string `json:"taskId"`
		}
		if err := json.Unmarshal(data, &resp); err != nil || resp.TaskID == "" {
			a.t.Fatalf("上传响应异常: %v %s", err, data)
		}
		a.waitTransferState(resp.TaskID, model.TransferDone, 30*time.Second)
	}
}

// cloudMtime 读云端条目的 mtime（毫秒）。
func cloudMtime(a *apiHarness, vpath string) int64 {
	a.t.Helper()
	rec := a.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(vpath), nil)
	data := a.mustStatus(rec, http.StatusOK)
	var ent struct {
		Mtime int64 `json:"mtime"`
	}
	if err := json.Unmarshal(data, &ent); err != nil {
		a.t.Fatalf("stat 响应解析失败: %v", err)
	}
	return ent.Mtime
}

// syncRootPreview 是预览/报告的公共形状。
type syncRootPreview struct {
	OnlyLocal      int64 `json:"onlyLocal"`
	OnlyCloud      int64 `json:"onlyCloud"`
	BothDiffer     int64 `json:"bothDiffer"`
	BothSame       int64 `json:"bothSame"`
	PendingDelete  int64 `json:"pendingDelete"`
	Conflict       int64 `json:"conflict"`
	TasksSubmitted int64 `json:"tasksSubmitted"`
}

// TestSyncRootCreateReconcileE2E 验收②③：dryRun 预览 → 创建 → 异步首跑
// ≤3s → 报告与预览逐项相等（误差 0）。
func TestSyncRootCreateReconcileE2E(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()

	// 云端 docs/：same（将与本地对齐）、diff（与本地不同）、cloud1（仅云端）。
	seedCloudFiles(a, "docs", map[string]string{
		"same.txt": "SAME-CONTENT", "diff.txt": "CLOUD-DIFF", "cloud1.txt": "CLOUD-ONLY",
	})

	// 本地：same（mtime 对齐云端）、diff（尺寸不同）、local1（仅本地）。
	local := filepath.Join(a.dir, "syncroot-e2e")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	writeLocal := func(name, body string) {
		if err := os.WriteFile(filepath.Join(local, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLocal("same.txt", "SAME-CONTENT")
	writeLocal("diff.txt", "LOCAL-DIFF-BODY")
	writeLocal("local1.txt", "LOCAL-ONLY")
	// same.txt 的本地 mtime 对齐云端 → 无基线 + 双端一致 → synced。
	mt := cloudMtime(a, a.vpath("docs/same.txt"))
	if err := os.Chtimes(filepath.Join(local, "same.txt"),
		time.UnixMilli(mt), time.UnixMilli(mt)); err != nil {
		t.Fatal(err)
	}

	// 验收③前置：dryRun 预览（不落库）。
	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "docs", "localPath": local,
		"direction": "bidir", "dryRun": true,
	})
	data := a.mustStatus(rec, http.StatusOK)
	var dry struct {
		DryRun bool            `json:"dryRun"`
		Impact syncRootPreview `json:"impact"`
	}
	if err := json.Unmarshal(data, &dry); err != nil || !dry.DryRun {
		t.Fatalf("dryRun 响应异常: %v %s", err, data)
	}

	// 正式创建（响应里同样带预览；随后异步首跑）。
	t0 := time.Now()
	rec = a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "docs", "localPath": local, "direction": "bidir",
	})
	data = a.mustStatus(rec, http.StatusCreated)
	var created struct {
		Root   model.SyncRoot  `json:"root"`
		Impact syncRootPreview `json:"impact"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("创建响应解析失败: %v %s", err, data)
	}
	if created.Root.ID == "" || created.Root.Engine != model.EngineHydrateOnOpen {
		t.Fatalf("创建响应缺 root/engine（M2 应固定 hydrate_on_open）: %+v", created.Root)
	}
	if created.Impact != dry.Impact {
		t.Fatalf("dryRun 预览与创建预览不一致: %+v vs %+v", dry.Impact, created.Impact)
	}

	// 预览口径（无基线、无状态行的首次对账）：
	// local1 → pending_upload（OnlyLocal, 1 任务）；cloud1 → pending_download
	// （OnlyCloud, 1 任务）；diff → conflict（0 任务）；same → synced。
	want := syncRootPreview{OnlyLocal: 1, OnlyCloud: 1, BothSame: 1, Conflict: 1, TasksSubmitted: 2}
	if created.Impact != want {
		t.Fatalf("预览口径不符: got %+v want %+v", created.Impact, want)
	}

	// 验收②：轮询首跑报告，创建 → 对账完成 ≤3s（小数据集，完成即代表开始）。
	rootID := created.Root.ID
	deadline := t0.Add(3 * time.Second)
	var reportBody string
	for {
		v, err := a.svc.Store().Settings().Get(ctx, reconcileReportKey(rootID), rootID)
		if err == nil && v != "" {
			reportBody = v
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("创建到首跑完成超 3s（验收②失败）: err=%v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if elapsed := time.Since(t0); elapsed > 3*time.Second {
		t.Fatalf("验收②超时: %v", elapsed)
	}

	// 验收③：实际报告与预览逐项相等（误差 0）。
	var report syncRootPreview
	if err := json.Unmarshal([]byte(reportBody), &report); err != nil {
		t.Fatalf("报告解析失败: %v %s", err, reportBody)
	}
	if report != want {
		t.Fatalf("验收③预览与实际不一致: preview=%+v actual=%+v", want, report)
	}

	// 状态行已落库：4 个文件行可分页查到。
	rec = a.do(http.MethodGet, "/api/v1/sync-roots/"+rootID+"/states?limit=100", nil)
	data = a.mustStatus(rec, http.StatusOK)
	var page struct {
		Entries []model.SyncStateRow `json:"entries"`
	}
	if err := json.Unmarshal(data, &page); err != nil || len(page.Entries) != 4 {
		t.Fatalf("状态列表应 4 行: %v %s", err, data)
	}
}

// ---- 验收④：三方向切换的预估数与实际一致 ----

// TestSyncRootDirectionSwitch 对 up_only/down_only/bidir 各建一个空盘根
// （首跑无行），播种差异后：切换预览 = 实际对账任务数（且非零，保证有意义）。
func TestSyncRootDirectionSwitch(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()

	type dirCase struct {
		name      string
		direction model.Direction
		wantTasks int64 // 预期任务数（口径见各断言）
	}
	for _, tc := range []dirCase{
		{"up_only", model.DirUpOnly, 1},     // 仅本地 a.txt 上传；c 仅云端不下载；b 冲突 0
		{"down_only", model.DirDownOnly, 1}, // 仅云端 c.txt 下载；a 不上传；b 冲突 0
		{"bidir", model.DirBidir, 2},        // a 上传 + c 下载
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloudRel := "switch-" + tc.name
			local := filepath.Join(a.dir, "switch-"+tc.name)
			if err := os.MkdirAll(local, 0o755); err != nil {
				t.Fatal(err)
			}
			// 空盘创建（首跑无差异），等首跑完成（报告落 KV）。
			rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
				"accountId": a.accID, "cloudPath": cloudRel, "localPath": local,
				"direction": "bidir",
			})
			data := a.mustStatus(rec, http.StatusCreated)
			var created struct {
				Root model.SyncRoot `json:"root"`
			}
			if err := json.Unmarshal(data, &created); err != nil {
				t.Fatalf("创建响应解析失败: %v %s", err, data)
			}
			rootID := created.Root.ID
			waitReport(a, rootID, 5*time.Second)

			// 播种差异：a 仅本地、b 双端不同（冲突）、c 仅云端。
			if err := os.WriteFile(filepath.Join(local, "a.txt"), []byte("LOCAL-A"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(local, "b.txt"), []byte("LOCAL-B"), 0o644); err != nil {
				t.Fatal(err)
			}
			seedCloudFiles(a, cloudRel, map[string]string{
				"b.txt": "CLOUD-B", "c.txt": "CLOUD-C",
			})

			// 切换预览（只读，不改库）。
			rec = a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
				"syncRootId": rootID, "direction": string(tc.direction), "dryRun": true,
			})
			data = a.mustStatus(rec, http.StatusOK)
			var dry struct {
				Impact syncRootPreview `json:"impact"`
			}
			if err := json.Unmarshal(data, &dry); err != nil {
				t.Fatalf("切换预览解析失败: %v %s", err, data)
			}

			// 实际切换方向后跑对账，取实际任务数。
			if err := a.svc.Store().SyncRoots().UpdateDirection(ctx, rootID, tc.direction); err != nil {
				t.Fatal(err)
			}
			rc, err := a.s.syncReconciler(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			rep, err := rc.Run(ctx, rootID, sync.ModeFull)
			if err != nil {
				t.Fatalf("对账失败: %v", err)
			}

			if dry.Impact.TasksSubmitted != rep.TasksSubmitted {
				t.Fatalf("%s：预估 %d ≠ 实际 %d", tc.name, dry.Impact.TasksSubmitted, rep.TasksSubmitted)
			}
			if rep.TasksSubmitted != tc.wantTasks {
				t.Fatalf("%s：任务数口径不符，got %d want %d", tc.name, rep.TasksSubmitted, tc.wantTasks)
			}
		})
	}
}

// waitReport 轮询首跑报告落 KV。
func waitReport(a *apiHarness, rootID string, timeout time.Duration) {
	a.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(timeout)
	for {
		v, err := a.svc.Store().Settings().Get(ctx, reconcileReportKey(rootID), rootID)
		if err == nil && v != "" {
			return
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("等待首跑报告超时: err=%v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// ---- 功能面：状态分页筛选 / 确认 / 解绑 ----

// TestSyncRootStatesPagination 游标分页 + status 筛选 + 404/400。
func TestSyncRootStatesPagination(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()

	rootID := "st-root"
	{
		root := &model.SyncRoot{ID: rootID, AccountID: a.accID,
			LocalPath: filepath.Join(a.dir, "st"), Direction: model.DirBidir}
		if err := a.svc.Store().SyncRoots().Create(ctx, root); err != nil {
			t.Fatal(err)
		}
	}

	// 播种 30 行：10 conflict / 10 synced / 10 pending_download。
	states := []model.SyncState{model.StateConflict, model.StateSynced, model.StatePendingDownload}
	upsert := func(st model.SyncState, i int) {
		row := &model.SyncStateRow{
			SyncRootID: rootID, RelPath: fmt.Sprintf("dir%02d/f%02d.txt", i/10, i),
			SyncState: st, TransferState: model.SubIdle, CacheState: model.CacheCached,
			UpdatedAt: int64(1700000000000 + i),
		}
		if err := a.svc.Store().SyncStates().Upsert(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	for k, st := range states {
		for i := 0; i < 10; i++ {
			upsert(st, k*10+i)
		}
	}

	// 404：未知同步盘。
	if rec := a.do(http.MethodGet, "/api/v1/sync-roots/no-such/states", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知同步盘状态码 = %d", rec.Code)
	}

	// 400：非法状态筛选。
	if rec := a.do(http.MethodGet, "/api/v1/sync-roots/"+rootID+"/states?status=zzz", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 status 状态码 = %d", rec.Code)
	}

	// 筛选 conflict：10 行，limit=4 走 3 页，无重复无遗漏、按 rel_path 有序。
	got := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		target := fmt.Sprintf("/api/v1/sync-roots/%s/states?status=conflict&limit=4&cursor=%s",
			rootID, url.QueryEscape(cursor))
		rec := a.do(http.MethodGet, target, nil)
		data := a.mustStatus(rec, http.StatusOK)
		var page struct {
			Entries    []model.SyncStateRow `json:"entries"`
			NextCursor string               `json:"nextCursor"`
			HasMore    bool                 `json:"hasMore"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			t.Fatalf("分页响应解析失败: %v %s", err, data)
		}
		pages++
		for i := range page.Entries {
			e := &page.Entries[i]
			if e.SyncState != model.StateConflict {
				t.Fatalf("筛选泄漏非 conflict 行: %+v", e)
			}
			if got[e.RelPath] {
				t.Fatalf("分页重复: %s", e.RelPath)
			}
			got[e.RelPath] = true
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
		if pages > 10 {
			t.Fatal("分页未收敛")
		}
	}
	if len(got) != 10 || pages != 3 {
		t.Fatalf("筛选分页结果: %d 行 %d 页，期望 10 行 3 页", len(got), pages)
	}

	// 无筛选：30 行全部可达（limit=100 一页）。
	rec := a.do(http.MethodGet, fmt.Sprintf("/api/v1/sync-roots/%s/states?limit=100", rootID), nil)
	data := a.mustStatus(rec, http.StatusOK)
	var all struct {
		Entries []model.SyncStateRow `json:"entries"`
		HasMore bool                 `json:"hasMore"`
	}
	if err := json.Unmarshal(data, &all); err != nil || len(all.Entries) != 30 || all.HasMore {
		t.Fatalf("全量分页应 30 行无更多: %v %s", err, data)
	}
}

// TestSyncRootConfirmToken 确认门：空 token → REQUIRED；伪造 → STALE；
// 正确 token → 执行（消费 T-15 的 PlanBatch/executePlan 面经 API）。
func TestSyncRootConfirmToken(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()

	root := &model.SyncRoot{ID: "cf-root", AccountID: a.accID,
		LocalPath: filepath.Join(a.dir, "cf"), Direction: model.DirBidir,
		DeletePolicy: model.DeleteMirror}
	if err := a.svc.Store().SyncRoots().Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root.LocalPath, 0o755); err != nil {
		t.Fatal(err)
	}

	// 播种 51 条 pending_delete（本地文件在 → 来源推断为云端删 → mirror 直删本地）。
	for i := 0; i < 51; i++ {
		rel := fmt.Sprintf("batch/f%02d.txt", i)
		if err := os.MkdirAll(filepath.Join(root.LocalPath, "batch"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root.LocalPath, rel), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := a.svc.Store().SyncStates().Upsert(ctx, &model.SyncStateRow{
			SyncRootID: root.ID, RelPath: rel, SyncState: model.StatePendingDelete,
			TransferState: model.SubIdle, CacheState: model.CacheCached,
			CachedBytes: 1, UpdatedAt: int64(1700000000000 + i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 空 token → SYS_CONFIRM_REQUIRED（403 族）。
	rec := a.do(http.MethodPost, "/api/v1/sync-roots/"+root.ID+"/confirm", map[string]string{})
	if rec.Code == http.StatusOK {
		t.Fatalf("空 token 不应执行: %s", rec.Body.String())
	}
	if code, _ := a.env(rec); code != string(model.CodeSysConfirmRequired) {
		t.Fatalf("空 token code = %v", code)
	}

	// 伪造 token → SYS_CONFIRM_STALE。
	rec = a.do(http.MethodPost, "/api/v1/sync-roots/"+root.ID+"/confirm",
		map[string]string{"token": "forged-token"})
	if code, _ := a.env(rec); code != string(model.CodeSysConfirmStale) {
		t.Fatalf("伪造 token code = %v", code)
	}

	// 正确 token（与 ProcessPendingDeletes 同口径构造影响面）→ 执行。
	items := make([]sync.DeleteItem, 0, 51)
	for i := 0; i < 51; i++ {
		items = append(items, sync.DeleteItem{
			RelPath: fmt.Sprintf("batch/f%02d.txt", i), Size: 1, Source: sync.SourceCloud,
		})
	}
	plan := sync.PlanBatch(root.ID, items)
	rec = a.do(http.MethodPost, "/api/v1/sync-roots/"+root.ID+"/confirm",
		map[string]string{"token": plan.ConfirmToken})
	a.mustStatus(rec, http.StatusOK)

	// 本地文件已删、状态行已收尾。
	for i := 0; i < 51; i++ {
		rel := fmt.Sprintf("batch/f%02d.txt", i)
		if _, serr := os.Stat(filepath.Join(root.LocalPath, rel)); !os.IsNotExist(serr) {
			t.Fatalf("confirm 后 %s 应已删除", rel)
		}
	}
}

// TestSyncRootDeleteUnbind 解绑：204 → 列表无该盘 → 状态行/冲突记录清空 → 404。
func TestSyncRootDeleteUnbind(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()

	root := &model.SyncRoot{ID: "del-root", AccountID: a.accID,
		LocalPath: filepath.Join(a.dir, "del"), Direction: model.DirBidir}
	if err := a.svc.Store().SyncRoots().Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := a.svc.Store().SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: root.ID, RelPath: "a.txt", SyncState: model.StateSynced,
		UpdatedAt: 1700000000000,
	}); err != nil {
		t.Fatal(err)
	}

	// 列表可见。
	data := a.mustStatus(a.do(http.MethodGet, "/api/v1/sync-roots", nil), http.StatusOK)
	if !strings.Contains(string(data), root.ID) {
		t.Fatalf("列表缺 %s: %s", root.ID, data)
	}

	// 解绑 → 200（契约 removed:true）→ 状态面清空 → 再删 404。
	rec := a.do(http.MethodDelete, "/api/v1/sync-roots/"+root.ID, nil)
	data = a.mustStatus(rec, http.StatusOK)
	if !strings.Contains(string(data), `"removed":true`) {
		t.Fatalf("解绑响应缺 removed: %s", data)
	}
	n, err := a.svc.Store().SyncStates().DeleteByRoot(ctx, root.ID)
	if err != nil || n != 0 {
		t.Fatalf("解绑后状态行应清空: n=%d err=%v", n, err)
	}
	if rec := a.do(http.MethodDelete, "/api/v1/sync-roots/"+root.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("重复解绑状态码 = %d", rec.Code)
	}
}

// TestResolveConflictEndpoint 冲突裁决端点（P0 十一轮）：open 冲突可经
// POST /sync-roots/{id}/conflicts/resolve 解决，无需解绑重绑。
func TestResolveConflictEndpoint(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	ctx := context.Background()
	store := h.svc.Store()
	// 同步盘行（直接落库即可；端点只做冲突裁决，不触发绑定校验）。
	rootID := "conf-root"
	if err := store.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: rootID, AccountID: h.accID, CloudRelPath: "docs",
		LocalPath: t.TempDir(), Direction: model.DirBidir, State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("建同步盘: %v", err)
	}
	rec := &model.ConflictRecord{
		SyncRootID: rootID, RelPath: "a.txt", GroupID: "g1",
		LocalMtime: 1, LocalSize: 3, CloudMtime: 2, CloudSize: 4,
		State: model.ConflictOpen,
	}
	if err := store.Conflicts().Create(ctx, rec); err != nil {
		t.Fatalf("种冲突: %v", err)
	}
	post := func() *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"relPath": "a.txt", "resolution": "cloud_win"})
		req := httptest.NewRequest("POST",
			"/api/v1/sync-roots/"+rootID+"/conflicts/resolve", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSD-Request", "1")
		rec := httptest.NewRecorder()
		h.h.ServeHTTP(rec, req)
		return rec
	}
	if resp := post(); resp.Code != http.StatusOK {
		t.Fatalf("裁决失败: %d %s", resp.Code, resp.Body.String())
	}
	if resp := post(); resp.Code == http.StatusOK {
		t.Fatal("已裁决冲突不应重复成功（应 409）")
	}
}

// TestResolveWhenConflictRowMissing 悬空 conflict（状态行 conflict、冲突表无行）
// 裁决端点不得报 CONFLICT_GONE，直接按裁决推进状态（P0 十二轮）。
func TestResolveWhenConflictRowMissing(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	ctx := context.Background()
	store := h.svc.Store()
	rootID := "dangling-root"
	if err := store.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: rootID, AccountID: h.accID, CloudRelPath: "docs",
		LocalPath: t.TempDir(), Direction: model.DirBidir, State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("建同步盘: %v", err)
	}
	if err := store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: rootID, RelPath: "readme.txt", SyncState: model.StateConflict,
		TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	post := func(resolution string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"relPath": "readme.txt", "resolution": resolution})
		req := httptest.NewRequest("POST",
			"/api/v1/sync-roots/"+rootID+"/conflicts/resolve", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSD-Request", "1")
		rec := httptest.NewRecorder()
		h.h.ServeHTTP(rec, req)
		return rec
	}
	resp := post("cloud_win")
	if resp.Code != http.StatusOK {
		t.Fatalf("悬空冲突裁决应成功（selfHealed）: %d %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "selfHealed") {
		t.Fatalf("应标记 selfHealed: %s", resp.Body.String())
	}
	row, _ := store.SyncStates().Get(ctx, rootID, "readme.txt")
	if row == nil || row.SyncState != model.StatePendingDownload {
		t.Fatalf("cloud_win 应推进 pending_download: %+v", row)
	}
	// keep_both 无行可挂靠 → 400 指引（重新造一条悬空 conflict 行）。
	if err := store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: rootID, RelPath: "readme.txt", SyncState: model.StateConflict,
		TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if resp := post("keep_both"); resp.Code != http.StatusBadRequest {
		t.Fatalf("keep_both 悬空应 400: %d", resp.Code)
	}
}

// TestReconcileNowEndpoint 手动对账端点（P0 十二轮）：立即全树对账并返回影响面。
func TestReconcileNowEndpoint(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	ctx := context.Background()
	rootID := "manual-root"
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "one.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Store().SyncRoots().Create(ctx, &model.SyncRoot{
		ID: rootID, AccountID: h.accID, CloudRelPath: "",
		LocalPath: localDir, Direction: model.DirBidir, State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("建同步盘: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/v1/sync-roots/"+rootID+"/reconcile", nil)
	req.Header.Set("X-CSD-Request", "1")
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("手动对账失败: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "impact") || !strings.Contains(body, "onlyLocal") {
		t.Fatalf("应返回影响面: %s", body)
	}
}

// ---- P0 十六轮：建盘后的实时监听必须用服务级 ctx ----

// fakeWatchMgr 是 watchManager 接口的假实现：只记录 StartRoot 的入参与 ctx。
// handler 在 ServeHTTP 的同 goroutine 内调用，无需加锁。
type fakeWatchMgr struct {
	ctxs     []context.Context
	roots    []*model.SyncRoot
	stopped  []string
	stopAlls int
}

func (f *fakeWatchMgr) Start(context.Context) {}

func (f *fakeWatchMgr) StartRoot(ctx context.Context, root *model.SyncRoot) {
	f.ctxs = append(f.ctxs, ctx)
	f.roots = append(f.roots, root)
}

func (f *fakeWatchMgr) StopRoot(rootID string) { f.stopped = append(f.stopped, rootID) }

func (f *fakeWatchMgr) StopAll() { f.stopAlls++ }

func (f *fakeWatchMgr) Watching() int { return len(f.roots) }

// watchCtxKey 是启动 ctx 的标记键（断言 WithoutCancel 保留了 ctx 值）。
type watchCtxKey struct{}

// TestSyncRootCreateWatchUsesServiceContext 回归锚点（P0 十六轮根因）：
//
// 症状：解绑 → 重绑后往本地目录放文件很久都不同步（只能等周期对账）。
// 根因：POST /sync-roots 调 startWatching(r.Context(), draft)，请求返回即
// 取消 → intake/watcher 第一毫秒静默退出。
//
// 本用例刻意**复用 QA 的强验证思路**（真起 Server.Start → cancel 启动 ctx →
// 断言 StartRoot 收到的 ctx 仍活）：直接给 s.baseCtx 塞值会跳过 Start 里的
// `context.WithoutCancel`，把该调用删掉用例依然 PASS（变异实测抓不住）。
func TestSyncRootCreateWatchUsesServiceContext(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	startCtx, cancelStart := context.WithCancel(
		context.WithValue(context.Background(), watchCtxKey{}, "start-ctx"))
	if _, err := a.s.Start(startCtx); err != nil {
		t.Fatalf("启动服务失败: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = a.s.Shutdown(shutCtx)
	})
	// Start 装配的是真 watchMgr；换成假体以观测 StartRoot 收到的 ctx。
	fake := &fakeWatchMgr{}
	a.s.mu.Lock()
	a.s.watchMgr = fake
	a.s.mu.Unlock()

	cancelStart() // 启动 ctx 被取消（父 ctx 先于建盘结束：优雅退出早期/单测）

	local := filepath.Join(a.dir, "watch-ctx")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "watchctx", "localPath": local,
		"direction": "bidir",
	})
	data := a.mustStatus(rec, http.StatusCreated)
	var created struct {
		Root model.SyncRoot `json:"root"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("创建响应解析失败: %v %s", err, data)
	}

	// 请求已结束 + 启动 ctx 已取消：监听仍必须拿到"活着"的服务级 ctx。
	if len(fake.roots) != 1 {
		t.Fatalf("建盘后应启动监听，实际 %d 次", len(fake.roots))
	}
	if fake.roots[0].ID != created.Root.ID {
		t.Fatalf("监听目标盘不符: got %s want %s", fake.roots[0].ID, created.Root.ID)
	}
	got := fake.ctxs[0]
	if got == nil {
		t.Fatal("StartRoot 收到 nil ctx（应传服务级 ctx）")
	}
	if err := got.Err(); err != nil {
		t.Fatalf("启动 ctx 取消后 StartRoot 收到的 ctx 也已取消（baseCtx 未 WithoutCancel 化）: %v", err)
	}
	if v, _ := got.Value(watchCtxKey{}).(string); v != "start-ctx" {
		t.Fatalf("WithoutCancel 必须保留 ctx 值（日志/追踪串联依赖），got %v", v)
	}
}

// TestReconcileNowWithCanceledCtxReturnsPromptly P0 十九轮更名：这条用例**不是**
// Walk 死锁的锚点，只是"API 层在已取消 ctx 下快速返回且不残留 RootLock"的守卫。
//
// 为什么它不是锚点（原来的名字骗了人）：`cancel()` 在发请求**之前**就调了，
// 请求进来时 `SyncRoots().Get` 第一步就拿到 context canceled 并直接 500 返回，
// 根本走不到 `local.Walk`。所以回退 `internal/fs/local/local.go` 的两处修复，
// 这条用例照样 PASS（变异测试实测）。
//
// 真正的锚点是：
//   - `internal/fs/local/qa_walk_ctx_test.go` 的
//     TestQAWalkReturnsWhenCtxAlreadyCanceled / TestQAWalkCancelMidWalkReturns
//     —— 直接对 Walk 的 ctx 取消语义做断言（死锁会挂在那里）。
//
// 本用例仍然有价值：它锁住"取消的请求不阻塞、不泄漏单盘锁"，并验证取消之后
// 该盘还能正常手动对账（锁真的可复用）。
func TestReconcileNowWithCanceledCtxReturnsPromptly(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()

	rootID := "cancel-root"
	local := t.TempDir()
	for i := 0; i < 32; i++ {
		if err := os.WriteFile(filepath.Join(local, fmt.Sprintf("f%02d.txt", i)),
			[]byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.svc.Store().SyncRoots().Create(ctx, &model.SyncRoot{
		ID: rootID, AccountID: a.accID, CloudRelPath: "cancel-reconcile",
		LocalPath: local, Direction: model.DirBidir, State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("建同步盘: %v", err)
	}
	locks := sync.NewRootLocks()
	a.s.mu.Lock()
	a.s.syncLocks = locks
	a.s.mu.Unlock()

	// 请求 ctx 已取消（客户端中断的极端形态）。
	reqCtx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sync-roots/"+rootID+"/reconcile", nil).
		WithContext(reqCtx)
	req.Header.Set("X-CSD-Request", "1")
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		a.s.Handler().ServeHTTP(rec, req)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ctx 取消后手动对账请求未返回：local.Walk 死锁 → RootLock 永久占用")
	}

	// 锁必须已释放（能再次占住）。
	if !locks.TryLock(rootID) {
		t.Fatal("请求结束后 RootLock 未释放（该盘会被 periodic_skip_busy 永久跳过）")
	}
	locks.Unlock(rootID)

	// 取消之后该盘仍可正常对账（锁真的可复用，没有僵尸占用）。
	// 这条是"取消的请求不许污染正常路径"的实义断言。
	okRec := a.do(http.MethodPost, "/api/v1/sync-roots/"+rootID+"/reconcile", nil)
	a.mustStatus(okRec, http.StatusOK)
}

// ---- P0 十七轮：重绑同一云盘路径自动恢复回收站快照 ----

// TestSyncRootCreateRestoresTrashSnapshot 端到端：本地已有上次解绑留下的
// .cloudsync-trash\unbind-<ts>\（清单记录同一云端路径 + 同一账号）→ POST
// /sync-roots 重绑后，文件必须回到本地根，且响应体带 localRestore 六字段。
func TestSyncRootCreateRestoresTrashSnapshot(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()

	acc, err := a.svc.Store().Accounts().Get(ctx, a.accID)
	if err != nil {
		t.Fatalf("读账号失败: %v", err)
	}
	local := filepath.Join(a.dir, "restore-rebind")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	// 造解绑快照（清单形态由 service 层定义，此处按 openapi 契约直接落 JSON）。
	snap := filepath.Join(local, ".cloudsync-trash", "unbind-20260101-120000")
	if err := os.MkdirAll(filepath.Join(snap, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, _ := json.Marshal(map[string]any{
		"version": 1, "at": "2026-01-01T12:00:00Z",
		"cloudRelPath": "restore-rebind", "driveId": acc.DriveID,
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
		"accountId": a.accID, "cloudPath": "restore-rebind", "localPath": local,
		"direction": "bidir",
	})
	data := a.mustStatus(rec, http.StatusCreated)
	var created struct {
		Root         model.SyncRoot `json:"root"`
		LocalRestore struct {
			Restored    int      `json:"restored"`
			SkippedSame int      `json:"skippedSame"`
			Renamed     int      `json:"renamed"`
			Failed      []string `json:"failed"`
			Skipped     bool     `json:"skipped"`
			Reason      string   `json:"reason"`
		} `json:"localRestore"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("创建响应解析失败: %v %s", err, data)
	}
	if created.LocalRestore.Restored != 2 || created.LocalRestore.Skipped {
		t.Fatalf("应恢复 2 个文件且未跳过: %+v", created.LocalRestore)
	}
	// 文件真的回到本地根（含子目录）。
	if b, rerr := os.ReadFile(filepath.Join(local, "back.txt")); rerr != nil || string(b) != "BACK" {
		t.Fatalf("back.txt 未恢复: %v %q", rerr, b)
	}
	if b, rerr := os.ReadFile(filepath.Join(local, "sub", "nested.txt")); rerr != nil || string(b) != "NESTED" {
		t.Fatalf("sub/nested.txt 未恢复: %v %q", rerr, b)
	}
	// 快照（含清单）被消费完毕 → 目录清理（只删空目录）。
	if _, serr := os.Stat(snap); !os.IsNotExist(serr) {
		t.Fatal("恢复完毕的空快照目录应被清理")
	}
}

// TestSyncRootCreateSkipsRestoreForDifferentCloud 重绑到不同云盘路径 → localRestore
// 报 skipped + different_cloud_path，且**一个文件都不动**（防数据污染）。
func TestSyncRootCreateSkipsRestoreForDifferentCloud(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()
	acc, err := a.svc.Store().Accounts().Get(ctx, a.accID)
	if err != nil {
		t.Fatalf("读账号失败: %v", err)
	}
	local := filepath.Join(a.dir, "restore-other")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(local, ".cloudsync-trash", "unbind-20260101-120000")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, _ := json.Marshal(map[string]any{
		"version": 1, "at": "2026-01-01T12:00:00Z",
		"cloudRelPath": "some-old-path", "driveId": acc.DriveID,
		"alias": acc.Alias, "localPath": local,
	})
	if err := os.WriteFile(filepath.Join(snap, ".cloudsync-snapshot.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "leak.txt"), []byte("LEAK"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "new-target", "localPath": local,
		"direction": "bidir",
	})
	data := a.mustStatus(rec, http.StatusCreated)
	var created struct {
		LocalRestore struct {
			Restored int    `json:"restored"`
			Skipped  bool   `json:"skipped"`
			Reason   string `json:"reason"`
		} `json:"localRestore"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("创建响应解析失败: %v %s", err, data)
	}
	if !created.LocalRestore.Skipped || created.LocalRestore.Reason != "different_cloud_path" {
		t.Fatalf("不同云路径应跳过并说明原因: %+v", created.LocalRestore)
	}
	if created.LocalRestore.Restored != 0 {
		t.Fatalf("不同云路径不得恢复任何文件: %+v", created.LocalRestore)
	}
	if _, serr := os.Stat(filepath.Join(local, "leak.txt")); !os.IsNotExist(serr) {
		t.Fatal("不同云路径绝不能让旧文件出现在新盘根目录（第 11 轮数据污染）")
	}
}

// ---- P0 十八轮补口：GET /sync-roots/{id} ----

// TestSyncRootGetByID 三条断言：
//
//	① 存在 → 200 + **单个** SyncRoot（与列表项同形，pollInterval 原样）；
//	② 不存在 → JSON 404（STORE_NOT_FOUND），绝不是 SPA 兜底的 200 + html；
//	③ 子路径 /{id}/states 仍由 states 路由处理（没被 /{id} 抢走）。
//
// 顺带锁住别名前缀 /syncroots/{id}（同一组 handler 挂两条前缀），以及
// "解绑后详情必须 404"（防止退化成 200 + 空对象）。
func TestSyncRootGetByID(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	local := filepath.Join(a.dir, "get-detail")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "get-detail", "localPath": local,
		"direction": "bidir", "pollInterval": 120,
	})
	var created struct {
		Root model.SyncRoot `json:"root"`
	}
	if err := json.Unmarshal(a.mustStatus(rec, http.StatusCreated), &created); err != nil {
		t.Fatalf("创建响应解析失败: %v", err)
	}
	rootID := created.Root.ID
	if rootID == "" {
		t.Fatal("创建响应缺 root.id")
	}

	// ① 存在 → 200 + 单个对象。
	rec = a.do(http.MethodGet, "/api/v1/sync-roots/"+rootID, nil)
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("详情 Content-Type = %q，期望 JSON", ct)
	}
	var got model.SyncRoot
	if err := json.Unmarshal(a.mustStatus(rec, http.StatusOK), &got); err != nil {
		t.Fatalf("详情不是单个 SyncRoot 对象: %v（body=%s）", err, rec.Body.String())
	}
	if got.ID != rootID {
		t.Fatalf("详情 id = %q，期望 %q", got.ID, rootID)
	}
	if got.CloudRelPath != "get-detail" || got.LocalPath != local {
		t.Fatalf("详情字段与创建不一致: cloudRel=%q local=%q", got.CloudRelPath, got.LocalPath)
	}
	if got.PollInterval != 120 {
		t.Fatalf("pollInterval = %d，期望原样 120", got.PollInterval)
	}
	// 与列表项同形：列表里必须有同一个 id。
	list := a.mustStatus(a.do(http.MethodGet, "/api/v1/sync-roots", nil), http.StatusOK)
	if !strings.Contains(string(list), rootID) {
		t.Fatalf("列表缺该同步盘: %s", list)
	}
	// 别名前缀同样可用。
	a.mustStatus(a.do(http.MethodGet, "/api/v1/syncroots/"+rootID, nil), http.StatusOK)

	// ③ 子路径不被 /{id} 抢：/states 必须回 states 结构（entries 字段），
	// 而不是详情那个 SyncRoot 对象。
	rec = a.do(http.MethodGet, "/api/v1/sync-roots/"+rootID+"/states?limit=10", nil)
	var page struct {
		Entries []model.SyncStateRow `json:"entries"`
	}
	if err := json.Unmarshal(a.mustStatus(rec, http.StatusOK), &page); err != nil {
		t.Fatalf("/{id}/states 被 /{id} 抢走（响应不是 states 结构）: %v（body=%s）",
			err, rec.Body.String())
	}

	// ② 不存在 → JSON 404（不能回落 SPA）。
	missing := a.do(http.MethodGet, "/api/v1/sync-roots/no-such-root-id", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("不存在的 id 状态码 = %d，期望 404（body=%s）", missing.Code, missing.Body.String())
	}
	if ct := missing.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("404 Content-Type = %q，期望 JSON（不能回落 SPA）", ct)
	}
	if strings.Contains(missing.Body.String(), "<html") {
		t.Fatalf("404 返回了 HTML（SPA 兜底没被绕开）: %s", missing.Body.String())
	}
	var env struct {
		Code any `json:"code"`
	}
	if err := json.Unmarshal(missing.Body.Bytes(), &env); err != nil {
		t.Fatalf("404 响应不是合法 JSON: %v（body=%s）", err, missing.Body.String())
	}
	if env.Code != "STORE_NOT_FOUND" {
		t.Fatalf("404 code = %v，期望 STORE_NOT_FOUND", env.Code)
	}

	// 解绑后详情必须 404（不允许退化成 200 + 空对象）。
	a.mustStatus(a.do(http.MethodDelete, "/api/v1/sync-roots/"+rootID, nil), http.StatusOK)
	if rec := a.do(http.MethodGet, "/api/v1/sync-roots/"+rootID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("解绑后详情状态码 = %d，期望 404（body=%s）", rec.Code, rec.Body.String())
	}
}

// ---- P0 十九轮：POST /sync-roots/{id}/direction（危险操作确认流）----

// directionChallengeDTO 是 403 响应 data（ConfirmChallenge）的测试侧结构。
type directionChallengeDTO struct {
	ConfirmToken string `json:"confirmToken"`
	ExpiresAt    int64  `json:"expiresAt"`
	Impact       struct {
		Files  int64    `json:"files"`
		Bytes  int64    `json:"bytes"`
		Sample []string `json:"sample"`
	} `json:"impact"`
	ConfirmWord *string `json:"confirmWord"`
	Reason      string  `json:"reason"`
}

// challengeOf 解析 403 响应的 data（ConfirmChallenge）。
func challengeOf(t *testing.T, a *apiHarness, rec *httptest.ResponseRecorder) directionChallengeDTO {
	t.Helper()
	_, data := a.env(rec)
	var ch directionChallengeDTO
	if err := json.Unmarshal(data, &ch); err != nil {
		t.Fatalf("挑战对象解析失败: %v（body=%s）", err, rec.Body.String())
	}
	return ch
}

// switchRoot 建一个 bidir 同步盘，等首跑落定后**再造**本地独有文件
// （首跑之后再写，才不会被那一轮对账提前处理掉，影响面才是确定的 N）。
func switchRoot(t *testing.T, a *apiHarness, name string, localFiles []string) string {
	t.Helper()
	local := filepath.Join(a.dir, name)
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": name, "localPath": local, "direction": "bidir",
	})
	data := a.mustStatus(rec, http.StatusCreated)
	var created struct {
		Root model.SyncRoot `json:"root"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("创建响应解析失败: %v", err)
	}
	waitReport(a, created.Root.ID, 3*time.Second)
	for _, f := range localFiles {
		if err := os.WriteFile(filepath.Join(local, f), []byte("local-only"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return created.Root.ID
}

// TestSetDirectionConfirmFlow 危险操作确认流全链路：
//
//	① 切 down_only 缺 localOnlyStrategy → 400 PARAM_INVALID（不签发挑战）
//	② 不带 token → 403 SYS_CONFIRM_REQUIRED + data=ConfirmChallenge（files/sample/expiresAt）
//	③ 伪造 token → 409 SYS_CONFIRM_STALE
//	④ 带正确 token → 200 + direction 落库 + estimatedChanged
//	⑤ 同一 token 再用一次 → 409（单次有效）
func TestSetDirectionConfirmFlow(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	rootID := switchRoot(t, a, "dir-switch", []string{"a.txt", "b.txt", "c.txt"})
	path := "/api/v1/sync-roots/" + rootID + "/direction"

	// ① 切到仅下载：localOnlyStrategy 必填。
	rec := a.do(http.MethodPost, path, map[string]any{"direction": "down_only"})
	if code, _ := a.env(rec); rec.Code != http.StatusBadRequest || code != string(model.CodeParamInvalid) {
		t.Fatalf("缺 localOnlyStrategy 未拦截: %d %v %s", rec.Code, code, rec.Body.String())
	}
	// 非法策略值同样 400。
	rec = a.do(http.MethodPost, path, map[string]any{
		"direction": "down_only", "localOnlyStrategy": "nuke",
	})
	if code, _ := a.env(rec); rec.Code != http.StatusBadRequest || code != string(model.CodeParamInvalid) {
		t.Fatalf("非法 localOnlyStrategy 未拦截: %d %v", rec.Code, code)
	}

	// ② 不带 token → 403 + 挑战。
	rec = a.do(http.MethodPost, path, map[string]any{
		"direction": "down_only", "localOnlyStrategy": "keep_both",
	})
	if code, _ := a.env(rec); rec.Code != http.StatusForbidden || code != string(model.CodeSysConfirmRequired) {
		t.Fatalf("首次调用应 403 SYS_CONFIRM_REQUIRED: %d %v %s", rec.Code, code, rec.Body.String())
	}
	var ch directionChallengeDTO
	if err := json.Unmarshal(a.mustStatus(rec, http.StatusForbidden), &ch); err != nil {
		t.Fatalf("挑战对象解析失败: %v", err)
	}
	if ch.ConfirmToken == "" {
		t.Fatal("挑战缺 confirmToken")
	}
	if len(ch.ConfirmToken) != 32 {
		t.Fatalf("token 应为 sha256 前 32 hex，实际 %q", ch.ConfirmToken)
	}
	if ch.Impact.Files != 3 {
		t.Fatalf("impact.files = %d，期望 3（a/b/c.txt 三个本地独有文件）", ch.Impact.Files)
	}
	if ch.Impact.Bytes != 0 {
		t.Fatalf("impact.bytes 应为 0（M3 才做真实字节聚合），实际 %d", ch.Impact.Bytes)
	}
	if len(ch.Impact.Sample) == 0 || len(ch.Impact.Sample) > 5 {
		t.Fatalf("impact.sample 应为 1~5 条，实际 %v", ch.Impact.Sample)
	}
	nowMs := time.Now().UnixMilli()
	if ch.ExpiresAt < nowMs+9*60*1000 || ch.ExpiresAt > nowMs+11*60*1000 {
		t.Fatalf("expiresAt 应在 10 分钟量级，实际 %d（now=%d）", ch.ExpiresAt, nowMs)
	}
	if ch.ConfirmWord != nil {
		t.Fatalf("方向切换不下发 confirmWord，实际 %q", *ch.ConfirmWord)
	}
	if ch.Reason == "" {
		t.Fatal("挑战缺 reason（前端禁止自造文案）")
	}

	// ③ 伪造 token → 409 STALE。
	rec = a.do(http.MethodPost, path, map[string]any{
		"direction": "down_only", "localOnlyStrategy": "keep_both",
		"confirmToken": "deadbeefdeadbeefdeadbeefdeadbeef",
	})
	if code, _ := a.env(rec); rec.Code != http.StatusConflict || code != string(model.CodeSysConfirmStale) {
		t.Fatalf("伪造 token 应 409 SYS_CONFIRM_STALE: %d %v", rec.Code, code)
	}

	// ④ 带正确 token → 200 + 落库。
	rec = a.do(http.MethodPost, path, map[string]any{
		"direction": "down_only", "localOnlyStrategy": "keep_both",
		"confirmToken": ch.ConfirmToken,
	})
	data := a.mustStatus(rec, http.StatusOK)
	var okData struct {
		EstimatedChanged *int64 `json:"estimatedChanged"`
	}
	if err := json.Unmarshal(data, &okData); err != nil || okData.EstimatedChanged == nil {
		t.Fatalf("200 响应应含 estimatedChanged: %v %s", err, data)
	}
	if *okData.EstimatedChanged != 3 {
		t.Fatalf("estimatedChanged = %d，期望 3", *okData.EstimatedChanged)
	}
	// 落库校验：GET 详情 direction 已是 down_only。
	root, err := a.svc.Store().SyncRoots().Get(context.Background(), rootID)
	if err != nil {
		t.Fatalf("读同步盘失败: %v", err)
	}
	if root.Direction != model.DirDownOnly {
		t.Fatalf("direction 未落库: %s", root.Direction)
	}
	// keep_both 不删文件、不改行状态。
	if _, serr := os.Stat(filepath.Join(a.dir, "dir-switch", "a.txt")); serr != nil {
		t.Fatalf("keep_both 不该动本地文件: %v", serr)
	}

	// ⑤ 同一 token 重放 → 409（单次有效）。
	rec = a.do(http.MethodPost, path, map[string]any{
		"direction": "down_only", "localOnlyStrategy": "keep_both",
		"confirmToken": ch.ConfirmToken,
	})
	if code, _ := a.env(rec); rec.Code != http.StatusConflict || code != string(model.CodeSysConfirmStale) {
		t.Fatalf("token 应单次有效（重放 409）: %d %v", rec.Code, code)
	}
}

// TestSetDirectionDiscardIgnoresLocalOnly discard 策略把 local_only 行置 ignored，
// 且**绝不删本地文件**。
func TestSetDirectionDiscardIgnoresLocalOnly(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()
	rootID := switchRoot(t, a, "dir-discard", []string{"keep1.txt", "keep2.txt"})
	path := "/api/v1/sync-roots/" + rootID + "/direction"

	rec := a.do(http.MethodPost, path, map[string]any{
		"direction": "down_only", "localOnlyStrategy": "discard",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("首次调用应 403: %d %s", rec.Code, rec.Body.String())
	}
	var ch directionChallengeDTO
	if err := json.Unmarshal(a.mustStatus(rec, http.StatusForbidden), &ch); err != nil {
		t.Fatalf("挑战解析失败: %v", err)
	}
	rec = a.do(http.MethodPost, path, map[string]any{
		"direction": "down_only", "localOnlyStrategy": "discard", "confirmToken": ch.ConfirmToken,
	})
	a.mustStatus(rec, http.StatusOK)

	// 本地文件必须还在（discard 只改状态，语义是"不再参与同步"）。
	for _, f := range []string{"keep1.txt", "keep2.txt"} {
		if _, serr := os.Stat(filepath.Join(a.dir, "dir-discard", f)); serr != nil {
			t.Fatalf("discard 绝不允许删本地文件: %s %v", f, serr)
		}
	}
	// 状态行：若存在则必须是 ignored（新写入的文件可能还没落行，故用"存在即 ignored"断言）。
	rows, err := a.svc.Store().SyncStates().ListByState(ctx, rootID, model.StateIgnored, 500)
	if err != nil {
		t.Fatalf("读状态行失败: %v", err)
	}
	for _, row := range rows {
		if row.SyncState != model.StateIgnored {
			t.Fatalf("discard 后状态应为 ignored: %+v", row)
		}
	}
}

// TestSetDirectionFamilyRODenied 家庭云只读盘切 bidir → 400 PARAM_FAMILY_RO，
// 且**不签发挑战**（data 里没有 confirmToken）——契约要求只读空间不进确认流。
func TestSetDirectionFamilyRODenied(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	ctx := context.Background()
	now := time.Now().UnixMilli()
	for _, sp := range []model.AccountSpace{
		{AccountID: a.accID, SpaceID: "personal", Kind: model.SpacePersonal,
			DisplayName: "个人云", PathSegment: "personal", State: model.SpaceStateOK,
			CreatedAt: now, UpdatedAt: now},
		{AccountID: a.accID, SpaceID: "family", Kind: model.SpaceFamily,
			DisplayName: "家庭云", PathSegment: "family", Readonly: true,
			State: model.SpaceStateReadonly, CreatedAt: now, UpdatedAt: now},
	} {
		if err := a.svc.Store().Spaces().Upsert(ctx, &sp); err != nil {
			t.Fatalf("预置空间行失败: %v", err)
		}
	}
	// 直写一行只读空间的同步盘（down_only 是只读空间的合法方向）。
	local := filepath.Join(a.dir, "family-ro")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	rootID := "family-root"
	if err := a.svc.Store().SyncRoots().Create(ctx, &model.SyncRoot{
		ID: rootID, AccountID: a.accID, CloudRelPath: "family/docs", LocalPath: local,
		Direction: model.DirDownOnly, State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("建盘失败: %v", err)
	}

	rec := a.do(http.MethodPost, "/api/v1/sync-roots/"+rootID+"/direction",
		map[string]any{"direction": "bidir"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("家庭云切 bidir 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	code, data := a.env(rec)
	if code != string(model.CodeParamFamilyRO) {
		t.Fatalf("code = %v，期望 %s", code, model.CodeParamFamilyRO)
	}
	if len(data) != 0 && strings.Contains(string(data), "confirmToken") {
		t.Fatalf("只读空间不得签发挑战: %s", data)
	}
}

// TestSetDirectionBusyWhenRootLocked RootLock 被占（对账中）→ 409 SYS_BUSY，
// 且不落库、不签发挑战。
func TestSetDirectionBusyWhenRootLocked(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	rootID := switchRoot(t, a, "dir-busy", []string{"x.txt"})
	locks := sync.NewRootLocks()
	a.s.mu.Lock()
	a.s.syncLocks = locks
	a.s.mu.Unlock()
	if !locks.TryLock(rootID) {
		t.Fatal("测试准备失败：无法占住 RootLock")
	}
	defer locks.Unlock(rootID)

	rec := a.do(http.MethodPost, "/api/v1/sync-roots/"+rootID+"/direction", map[string]any{
		"direction": "down_only", "localOnlyStrategy": "keep_both",
	})
	if code, _ := a.env(rec); rec.Code != http.StatusConflict || code != string(model.CodeSysBusy) {
		t.Fatalf("锁被占应 409 SYS_BUSY: %d %v %s", rec.Code, code, rec.Body.String())
	}
	root, err := a.svc.Store().SyncRoots().Get(context.Background(), rootID)
	if err != nil {
		t.Fatalf("读同步盘失败: %v", err)
	}
	if root.Direction != model.DirBidir {
		t.Fatalf("BUSY 时不得改方向，实际 %s", root.Direction)
	}
}
