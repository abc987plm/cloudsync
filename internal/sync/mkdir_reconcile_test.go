// SPDX-License-Identifier: AGPL-3.0-or-later
// mkdir_reconcile_test.go —— 本地独有目录 → 建目录任务 + 父目录缺失失败自愈
// （P0 十六轮）。
//
// 实测背景：D:/Docs 上 3 个本地新建目录永远是 local_only（没有任何任务），
// 其下的 5 个 txt 全部 failed(CLOUD_NOT_FOUND) 且再也不会重试。
package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestLocalOnlyDirCreatesMkdirTask 本地独有目录必须产出 mkdir 任务，
// 且按深度升序提交（父目录先于子目录，目录先于文件）。
func TestLocalOnlyDirCreatesMkdirTask(t *testing.T) {
	rc, _, mock, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	// 本地：经典阅读/ 与 经典阅读/子集/ 两级目录 + 一个文件；云端空。
	if err := os.MkdirAll(filepath.Join(dir, "经典阅读", "子集"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, dir, "经典阅读/readme.txt", "hi", mtime)

	rep, err := rc.Run(ctx, "r1", ModeFull)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if got := mock.count(model.TransferMkdir); got != 2 {
		t.Fatalf("应提交 2 个建目录任务，实际 %d（tasks=%v）", got, dumpKinds(mock))
	}

	// 顺序：深度升序 → 经典阅读 在 经典阅读/子集 之前。
	var order []string
	for _, task := range mock.tasks {
		if task.Kind == model.TransferMkdir {
			order = append(order, task.DstPath)
		}
	}
	if len(order) != 2 || order[0] != "经典阅读" || order[1] != "经典阅读/子集" {
		t.Fatalf("建目录顺序错误（父先于子）: %v", order)
	}
	// 目录任务不得抢在文件上传之前/之后打乱深度：文件深度 1 应排在 经典阅读 之后。
	for i, task := range mock.tasks {
		if task.Kind == model.TransferUpload && i == 0 {
			t.Fatalf("提交顺序错误：上传任务排在最前: %v", dumpKinds(mock))
		}
	}

	// 状态行：目录落 pending_upload（任务已入队），文件同理。
	row, err := rc.opts.Store.SyncStates().Get(ctx, "r1", "经典阅读")
	if err != nil || row == nil {
		t.Fatalf("目录状态行缺失: %v", err)
	}
	if row.SyncState != model.StatePendingUpload || row.TransferState != model.SubQueued {
		t.Fatalf("目录应 pending_upload/queued: %s/%s", row.SyncState, row.TransferState)
	}
	if !row.IsDir {
		t.Fatal("目录行 IsDir 应为 true")
	}
	if rep.OnlyLocal != 3 { // 两个目录 + 一个文件
		t.Fatalf("only_local 计数错误: %+v", rep)
	}
}

// TestLocalOnlyDirNoTaskWhenReadonly 只读（仅下载）同步盘不产 mkdir 任务。
func TestLocalOnlyDirNoTaskWhenReadonly(t *testing.T) {
	rc, _, mock, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()

	if err := rc.opts.Store.SyncRoots().UpdateDirection(ctx, "r1", model.DirDownOnly); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "只读盘目录"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if got := mock.count(model.TransferMkdir); got != 0 {
		t.Fatalf("仅下载盘不应提交建目录任务，实际 %d", got)
	}
	row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "只读盘目录")
	if row == nil || row.SyncState != model.StateLocalOnly {
		t.Fatalf("应为 local_only: %+v", row)
	}
}

// TestFailedRowRequeuedAfterParentExists failed(CLOUD_NOT_FOUND) 行在本地仍有
// 内容、云端仍缺失时重排为 pending_upload（父目录由上传侧兜底建立）。
func TestFailedRowRequeuedAfterParentExists(t *testing.T) {
	rc, _, mock, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	writeLocal(t, dir, "经典阅读/双城记.txt", "content", mtime)

	// 预置"上一轮因父目录缺失而失败"的状态行。
	row := &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "经典阅读/双城记.txt", IsDir: false,
		SyncState:     model.StateFailed,
		TransferState: model.SubIdle,
		ErrorCode:     string(model.CodeCloudNotFound),
		ErrorDetail:   "父目录不存在",
		MtimeLocal:    mtime,
		UpdatedAt:     mtime,
	}
	if err := rc.opts.Store.SyncStates().Upsert(ctx, row); err != nil {
		t.Fatal(err)
	}

	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}

	got, err := rc.opts.Store.SyncStates().Get(ctx, "r1", "经典阅读/双城记.txt")
	if err != nil || got == nil {
		t.Fatalf("状态行丢失: %v", err)
	}
	if got.SyncState != model.StatePendingUpload {
		t.Fatalf("failed(CLOUD_NOT_FOUND) 应重排为 pending_upload，实际 %s", got.SyncState)
	}
	if got.ErrorCode != "" {
		t.Fatalf("重排后应清空陈旧错误码，实际 %q", got.ErrorCode)
	}
	if mock.count(model.TransferUpload) != 1 {
		t.Fatalf("应重新提交 1 个上传任务，实际 %d（%v）",
			mock.count(model.TransferUpload), dumpKinds(mock))
	}
}

// TestPermDeniedRowNotRequeued PERM_DENIED 是云端永久拒绝，不得重排。
func TestPermDeniedRowNotRequeued(t *testing.T) {
	rc, _, mock, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	writeLocal(t, dir, "小王子.txt", "content", mtime)
	if err := rc.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "小王子.txt",
		SyncState:     model.StateFailed,
		TransferState: model.SubIdle,
		ErrorCode:     string(model.CodePermDenied),
		ErrorDetail:   "版权限制",
		MtimeLocal:    mtime, UpdatedAt: mtime,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if n := mock.count(model.TransferUpload); n != 0 {
		t.Fatalf("PERM_DENIED 不得重排，实际提交 %d 个上传任务", n)
	}
	got, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "小王子.txt")
	if got == nil || got.SyncState != model.StateFailed ||
		got.ErrorCode != string(model.CodePermDenied) {
		t.Fatalf("应保持 failed/PERM_DENIED: %+v", got)
	}
}

// dumpKinds 打印提交顺序（失败信息用）。
func dumpKinds(m *mockTransfers) []string {
	out := make([]string, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, string(t.Kind)+":"+t.DstPath)
	}
	return out
}
