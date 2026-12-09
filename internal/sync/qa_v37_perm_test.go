// qa_v37_perm_test.go —— QA 独立验收（2026-12-10，#37 改动 ⑥：永久拒绝判定收口）。
//
// engineer 的用例只覆盖 reconcile 路径、且只跑一轮、起始状态是 cloud_only。
// 本文件补两条他没覆盖的：
//  1. **连续两轮**对账：版权限制条目必须第一轮就落 failed，第二轮**不得**被重新
//     排成 pending_download（"无限重排"才是用户可见症状：文件一直显示下载中）；
//  2. **engine.recalc（USN 实时路径）**：engine.go 里被改的那一行，reconcile 用例
//     走不到它（两条路径各有一份 permFailed 判定）。
//
// 【QA 变异发现 F2（2026-12-10）】**这两处 permFailed 判定实际不可达**：
// Compute（statecalc.go:107）在链首就做 `LastError != "" → failed`，而 permFailed
// 的前提正是 existing.ErrorCode 非空 ⇒ res.State 恒为 failed ⇒
// `permFailed && (res.State == cloud_only || pending_download)` 永不成立。
// 实测（变异 M6：把 reconcile 改回 `== PERM_DENIED`、以及整段删除）：**零用例变红**；
// 另用探针实测 NET_TIMEOUT / CLOUD_NOT_FOUND 的坏码行同样落 failed。
// 结论：改动 ⑥ 在本轮是**冗余但无害**，真正挡住"无限重排"的是 Compute 的链首规则。
// 下面的用例保留，因为锁的是**用户可见行为**（这两条无论谁在挡都必须成立），
// 而 TestQA_V37_LastErrorDominatesCompute 把上述前提写成断言，防止后人误以为
// permFailed 是有效性来源、或改 Compute 顺序时静默丢掉这道闸。
package sync

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestQA_V37_CopyrightLimitedNotRequeuedAcrossRounds 两轮对账都不得重排下载。
func TestQA_V37_CopyrightLimitedNotRequeuedAcrossRounds(t *testing.T) {
	rc, fc, trans, _, clock := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000
	fc.addFile("", "blocked.txt", 100, mtime)

	// 起始状态故意给 pending_download（真实线上就是"上一轮排队了、下一轮又撞墙"）。
	if err := rc.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "blocked.txt", SyncState: model.StatePendingDownload,
		TransferState: model.SubIdle, CacheState: model.CacheUncached,
		ErrorCode: string(model.CodePermCopyrightLimited), ErrorDetail: "由于版权限制，该文件暂时无法下载",
		UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}

	for round := 1; round <= 2; round++ {
		if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
			t.Fatalf("第 %d 轮对账失败: %v", round, err)
		}
		row, err := rc.opts.Store.SyncStates().Get(ctx, "r1", "blocked.txt")
		if err != nil {
			t.Fatalf("第 %d 轮读状态失败: %v", round, err)
		}
		if row.SyncState != model.StateFailed {
			t.Fatalf("第 %d 轮：版权限制应落 failed 终态，实际 %s（用户看到的是「一直在下载」）", round, row.SyncState)
		}
		if row.ErrorCode != string(model.CodePermCopyrightLimited) {
			t.Fatalf("第 %d 轮：错误码被抹掉，实际 %q（用户看不到真实原因）", round, row.ErrorCode)
		}
		if n := trans.count(model.TransferDownload); n != 0 {
			t.Fatalf("第 %d 轮：永久拒绝不得提交下载任务，实际 %d 个（无限重排）", round, n)
		}
		clock.Advance(60e3) // 推进时钟，确保第二轮不是"同毫秒幂等"造成的假绿
	}
}

// TestQA_V37_EngineRecalcCopyrightLimitedUSN 实时路径（engine.recalc）同口径。
func TestQA_V37_EngineRecalcCopyrightLimitedUSN(t *testing.T) {
	e, db, trans, _, _ := newEngineFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	seedCloudNode(t, db, "blocked.txt", 100, mtime)
	if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "blocked.txt", SyncState: model.StateCloudOnly,
		TransferState: model.SubIdle, CacheState: model.CacheUncached,
		ErrorCode: string(model.CodePermCopyrightLimited), ErrorDetail: "版权限制",
		UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	root, err := db.SyncRoots().Get(ctx, "r1")
	if err != nil {
		t.Fatalf("读同步盘失败: %v", err)
	}
	// 本地不存在（cloud_only 的正常形态），触发 recalc 的"云端有、本地无"分支。
	if err := e.recalc(ctx, root, "blocked.txt", false, 0, 0, ""); err != nil {
		t.Fatalf("recalc 失败: %v", err)
	}
	row, err := db.SyncStates().Get(ctx, "r1", "blocked.txt")
	if err != nil {
		t.Fatalf("读状态失败: %v", err)
	}
	if row.SyncState != model.StateFailed {
		t.Fatalf("USN 路径：版权限制应落 failed，实际 %s", row.SyncState)
	}
	if n := trans.count(model.TransferDownload); n != 0 {
		t.Fatalf("USN 路径：永久拒绝不得提交下载任务，实际 %d 个", n)
	}

	// 反证：可重试码（上传会话不完整）在**上传**侧不是永久拒绝——
	// 若把 IsPermanentCloudReject 写成"所有非网络码"，这条会红。
	if model.IsPermanentCloudReject(model.CodeCloudUploadIncomplete) {
		t.Fatal("CLOUD_UPLOAD_INCOMPLETE 是可续传中间态，不得判为永久拒绝")
	}
}

// TestQA_V37_LastErrorDominatesCompute 记录"任何非空 LastError 都短路成 failed"
// 这一前提（正是它让 reconcile/engine 的 permFailed 判定不可达）。
//
// 为什么值得单独锁：这句话若变化（例如有人让 Compute 对可重试码放行），
// permFailed 这两处才会真正起作用；届时本用例会红，提醒维护者把
// IsPermanentCloudReject 的语义与 Compute 的分支重新对齐。
func TestQA_V37_LastErrorDominatesCompute(t *testing.T) {
	node := &model.Node{Name: "f.txt", Size: 10, SizeKnown: true, MtimeCloud: 1700000000000}
	for _, code := range []model.Code{
		model.CodePermCopyrightLimited, model.CodePermDenied, model.CodeNetTimeout,
		model.CodeCloudUploadIncomplete, model.CodeParamEmptyFileUnsupported,
	} {
		existing := &model.SyncStateRow{
			SyncRootID: "r1", RelPath: "f.txt", SyncState: model.StateCloudOnly,
			TransferState: model.SubIdle, CacheState: model.CacheUncached,
			ErrorCode: string(code),
		}
		in := AssembleStateInput(existing, model.DirBidir, model.DeleteMirror,
			false, 0, 0, "", node)
		if got := Compute(in); got.State != model.StateFailed {
			t.Fatalf("LastError=%s 应短路成 failed，实际 %s —— "+
				"前提变了：reconcile/engine 的 permFailed 判定从此开始起作用，需重新对齐", code, got.State)
		}
	}
}
