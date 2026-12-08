// placeholder_guard_test.go —— 第三十三轮数据丢失事故的回归锁点。
//
// 事故链（线上实测，transfer_tasks 可查）：
//  1. 云端 test3 出现 58MB 文件 → 对账判 cloud_only → L1 稀疏占位（OFFLINE）
//  2. 占位创建触发 USN upsert → 引擎按 localExists=true 进 Compute
//  3. 判成「本地新增」→ 提交上传任务（14:42:19 done）
//  4. 上传读占位得 58MB 全零 → 覆盖云端原件（数据丢失）
//
// 修复：USN 路径与对账同口径，OFFLINE 占位按「本地不存在」处理并置
// PlaceholderFirstSync，落 cloud_only、不提交上传。
package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestPlaceholderUpsertNotUploaded 断言占位文件的 USN 事件不会演变成上传。
func TestPlaceholderUpsertNotUploaded(t *testing.T) {
	const rel = "投标书.docx"
	const size = 60891123

	e, db, mock, dir, clock := newEngineFixture(t, func(o *StateEngineOptions) {
		o.IsPlaceholder = func(string) bool { return true }
	})
	ctx := context.Background()
	seedCloudNode(t, db, rel, size, 1796712159000)

	// 本地占位文件（内容无关紧要；注入的 IsPlaceholder 恒 true 模拟 OFFLINE 稀疏）
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, make([]byte, 4096), 0o644); err != nil {
		t.Fatalf("创建占位文件失败: %v", err)
	}

	if err := e.Submit(ctx, ChangeSet{SyncRootID: "r1", Changes: []StableChange{{
		SyncRootID: "r1",
		Kind:       ChangeUpsert,
		RelPath:    rel,
		Size:       size,
		Mtime:      clock.Now().UnixMilli(),
	}}}); err != nil {
		t.Fatalf("提交变更失败: %v", err)
	}

	if n := mock.count(model.TransferUpload); n != 0 {
		t.Fatalf("占位文件被当成本地内容提交上传 %d 次（期望 0）——"+
			"这正是第三十三轮用全零覆盖云端原件的那条路径", n)
	}
	row, err := db.SyncStates().Get(ctx, "r1", rel)
	if err != nil {
		t.Fatalf("读取状态行失败: %v", err)
	}
	if row.SyncState != model.StateCloudOnly {
		t.Fatalf("状态 = %s，期望 cloud_only（占位应保持仅云端，不得转 pending_upload）", row.SyncState)
	}
}

// TestNonPlaceholderLocalFileStillUploads 是对照组：修复不能把正常首同步上传也拦死。
func TestNonPlaceholderLocalFileStillUploads(t *testing.T) {
	const rel = "新文档.docx"

	e, _, mock, dir, clock := newEngineFixture(t, func(o *StateEngineOptions) {
		o.IsPlaceholder = func(string) bool { return false }
	})
	ctx := context.Background()

	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, []byte("real content"), 0o644); err != nil {
		t.Fatalf("创建本地文件失败: %v", err)
	}

	// 云端无该条目 → 仅本地 → 应正常排队上传
	if err := e.Submit(ctx, ChangeSet{SyncRootID: "r1", Changes: []StableChange{{
		SyncRootID: "r1",
		Kind:       ChangeUpsert,
		RelPath:    rel,
		Size:       int64(len("real content")),
		Mtime:      clock.Now().UnixMilli(),
	}}}); err != nil {
		t.Fatalf("提交变更失败: %v", err)
	}

	if n := mock.count(model.TransferUpload); n != 1 {
		t.Fatalf("真实本地文件提交上传 %d 次，期望 1（占位护栏不得误伤正常首同步）", n)
	}
}

// TestPlaceholderGoneOnCloudNotUploaded 断言云端已删除时占位也不会被上传。
func TestPlaceholderGoneOnCloudNotUploaded(t *testing.T) {
	const rel = "已删云端.docx"

	e, _, mock, dir, clock := newEngineFixture(t, func(o *StateEngineOptions) {
		o.IsPlaceholder = func(string) bool { return true }
	})
	ctx := context.Background()

	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, make([]byte, 4096), 0o644); err != nil {
		t.Fatalf("创建占位文件失败: %v", err)
	}

	if err := e.Submit(ctx, ChangeSet{SyncRootID: "r1", Changes: []StableChange{{
		SyncRootID: "r1",
		Kind:       ChangeUpsert,
		RelPath:    rel,
		Size:       60891123,
		Mtime:      clock.Now().UnixMilli(),
	}}}); err != nil {
		t.Fatalf("提交变更失败: %v", err)
	}

	if n := mock.count(model.TransferUpload); n != 0 {
		t.Fatalf("云端已无该条目的占位仍被提交上传 %d 次，期望 0", n)
	}
}
