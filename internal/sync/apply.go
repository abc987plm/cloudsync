// apply.go：对账结果的落库与动作层（T-14，SDD §9.3 阶段 3）。
//
// 职责：
//   - AssembleStateInput：StateInput 的唯一组装函数（StateEngine.recalc 与
//     Reconciler 共用，保证两条路径的状态判定口径完全一致）；
//   - NewSyncTask：传输任务的统一构造（单飞键、sync 优先级）；
//   - 批量落库：nodes 走 NodeStore.UpsertBatch、sync_state 走
//     SyncStateStore.UpsertBatch（各 500/事务，遵守 SDD 长事务禁令）。
//
// 所有写操作经 store 单写者（P0 约束 §17.2）。
package sync

import (
	"github.com/cloudsync/drive/internal/model"
)

// AssembleStateInput 组装状态计算输入。
//
// existing 可为 nil（对账首次见到该路径）；node 可为 nil（云端不存在）。
// 本地侧 (localExists/size/mtime/hashLocal) 由调用方提供——
// engine 路径来自 T-12 稳定采样，reconcile 路径来自本地遍历。
func AssembleStateInput(existing *model.SyncStateRow, direction model.Direction, policy model.DeletePolicy,
	localExists bool, size, mtime int64, hashLocal string, node *model.Node) StateInput {

	in := StateInput{
		Direction:    direction,
		DeletePolicy: policy,
		LocalExists:  localExists,
		CloudExists:  node != nil,
		MtimeLocal:   mtime,
		MtimeCloud:   cloudMtime(node),
		SizeLocal:    size,
		SizeCloud:    cloudSize(node),
		HashLocal:    hashLocal,
		HashCloud:    cloudHash(node),
		Task:         model.SubIdle,
		TaskKind:     model.TransferUpload,
		CacheState:   model.CacheUncached,
	}
	if existing != nil {
		in.Task = existing.TransferState
		in.CacheState = existing.CacheState
		in.Base = existing.Base
		in.LastError = existing.ErrorCode
	}
	if in.Task == model.SubQueued || in.Task == model.SubRunning {
		in.TaskKind = inferTaskKind(in, direction)
	}
	return in
}

// NewSyncTask 构造 sync 优先级的传输任务；ID/State/CreatedAt/MaxAttempt
// 由 transport 补齐（transport.Engine.Submit 契约）。
//
// src/dst 语义：upload = 本地绝对路径 → 云端相对路径；download = 反之。
func NewSyncTask(kind model.TransferKind, root *model.SyncRoot, relPath, cloudRel string,
	node *model.Node, src, dst string, size int64) *model.TransferTask {
	t := &model.TransferTask{
		Kind:       kind,
		Priority:   model.PrioritySync,
		AccountID:  root.AccountID,
		SyncRootID: &root.ID,
		SrcPath:    src,
		DstPath:    dst,
		FileKey:    root.ID + ":" + relPath, // 单飞键：同一文件不并发（FR-65）
		Size:       size,
	}
	if node != nil {
		t.NodeID = &node.ID
	}
	return t
}
