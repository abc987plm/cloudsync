// events.go：传输事件循环（暂存盘清理）+ 文件层用到的小工具。

package service

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// deleteOptions 是 driver.DeleteOptions 的别名（减少文件层对 driver 的直接依赖噪音）。
type deleteOptions = driver.DeleteOptions

// driverDownloadOptions 构造流式下载参数（校验大小）。
func driverDownloadOptions(ent *model.CloudEntry) driver.DownloadOptions {
	return driver.DownloadOptions{ExpectedSize: ent.Size}
}

// transferQueryOf 组装任务查询。
func transferQueryOf(accountID string, states []model.TransferState, limit int) store.TransferQuery {
	q := store.TransferQuery{AccountID: accountID, States: states, Limit: limit}
	if q.Limit <= 0 {
		q.Limit = 100
	}
	if q.Limit > 1000 {
		q.Limit = 1000
	}
	return q
}

// errWrapLocal 包装本地 IO 错误（与 transport.mapLocalErr 同语义，service 侧独立实现避免反向依赖）。
func errWrapLocal(err error, what string) error {
	if err == nil {
		return nil
	}
	var perr *fs.PathError
	if ok := asPathError(err, &perr); ok {
		switch {
		case isErrno(perr.Err, syscall.ENOENT):
			return model.E(model.CodeCloudNotFound, "%s：文件不存在（%s）", what, perr.Path)
		case isErrno(perr.Err, syscall.ENOSPC):
			return model.E(model.CodeLocalDiskFull, "%s：磁盘已满（%s）", what, perr.Path)
		case isErrno(perr.Err, syscall.EACCES), isErrno(perr.Err, syscall.EPERM):
			return model.E(model.CodeParamLocalNotWritable, "%s：无权限（%s）", what, perr.Path)
		}
	}
	return model.Wrap(model.CodeSysInternal, err, what)
}

// asPathError 拆 errors.As（保内联简洁）。
func asPathError(err error, target **fs.PathError) bool {
	if pe, ok := err.(*fs.PathError); ok {
		*target = pe
		return true
	}
	return false
}

// isErrno 比较系统错误码。
func isErrno(err error, want syscall.Errno) bool {
	return err == want || strings.Contains(err.Error(), want.Error()) && errIsExactly(err, want)
}

// errIsExactly 精确判定（避免 Error 字符串误匹配）。
func errIsExactly(err error, want syscall.Errno) bool {
	got, ok := err.(syscall.Errno)
	return ok && got == want
}

// EventLoop 消费传输事件：① 清理暂存文件；② 扇出给 SSE 订阅者（见 broadcaster.go）。
//
// 事件通道仍是单消费者的——本循环是引擎事件的唯一消费者，
// UI 的实时更新全部经由本循环的扇出，不直接碰引擎 channel。
//
// 经 guardGoroutine 启动（P1 十七轮）：这是常驻 goroutine，任何一条事件的
// 处理 panic（nil 行/驱动返回异常结构等）都不能带走整个进程。
func (s *Service) EventLoop(ctx context.Context) {
	if s.engine == nil {
		return
	}
	events := s.engine.Events()
	go guardGoroutine("event_loop", nil, func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				switch ev.Kind {
				case "done":
					s.cleanupSpool(ctx, ev.TaskID)
					s.settleSyncRow(ctx, ev.TaskID, true)
				case "failed", "canceled":
					s.cleanupSpool(ctx, ev.TaskID)
					s.settleSyncRow(ctx, ev.TaskID, false)
				}
				// 扇出给所有 SSE 订阅者（未订阅时 no-op）。
				s.PublishEvent(ev)
			}
		}
	})
}

// cleanupSpool 删除已完成上传任务的暂存源文件。
func (s *Service) cleanupSpool(ctx context.Context, taskID string) {
	t, err := s.opt.Store.Transfers().Get(ctx, taskID)
	if err != nil || t.Kind != model.TransferUpload {
		return
	}
	if s.isSpoolPath(t.SrcPath) {
		if err := os.Remove(t.SrcPath); err != nil && !os.IsNotExist(err) {
			// 清理失败不影响正确性，留待下次启动扫尾。
			_ = err
		}
	}
}

// SweepSpool 启动时清扫孤儿暂存文件（进程崩溃后没人认领的 .spool）。
func (s *Service) SweepSpool(ctx context.Context) {
	entries, err := os.ReadDir(s.opt.SpoolDir)
	if err != nil {
		return
	}
	live := map[string]bool{}
	if tasks, err := s.ListTransfers(ctx, "", nil, 1000); err == nil {
		for _, t := range tasks {
			live[t.SrcPath] = true
		}
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".spool") {
			continue
		}
		p := joinSpool(s.opt.SpoolDir, e.Name())
		if live[p] {
			continue
		}
		_ = os.Remove(p)
	}
}

// joinSpool 拼路径（filepath 包装）。
func joinSpool(dir, name string) string { return dir + string(os.PathSeparator) + name }

// settleSyncRow 把同步盘任务对应的 sync_state 行按终态回写（P0 十轮）：
//   - done：写"已同步 + 基线"（此前不回写，上传成功后下一轮对账因无基线
//     把同一文件误判 conflict）；
//   - failed/canceled：活动态复位 idle（否则该文件永远卡 queued、不再重试）。
//
// 基线写入失败（如云端 Stat 暂不可达）时退化为仅复位 idle，下一轮对账收敛。
func (s *Service) settleSyncRow(ctx context.Context, taskID string, done bool) {
	t, err := s.opt.Store.Transfers().Get(ctx, taskID)
	if err != nil || t == nil || t.SyncRootID == nil {
		return
	}
	rootID, rel, ok := strings.Cut(t.FileKey, ":")
	if !ok || rel == "" {
		return
	}
	row, gerr := s.opt.Store.SyncStates().Get(ctx, rootID, rel)
	if gerr != nil || row == nil {
		return
	}
	// 建目录任务（P0 十六轮）：目录没有"内容基线"，不走 Stat 取 mtime/hash，
	// 成功即 synced、失败复位 idle 让下一轮对账重新生成任务。
	if t.Kind == model.TransferMkdir {
		st := model.StatePendingUpload
		code, detail := "", ""
		if done {
			st = model.StateSynced
		} else {
			code, detail = t.ErrorCode, t.ErrorDetail
		}
		_ = s.opt.Store.SyncStates().UpdateState(ctx, rootID, rel,
			st, model.SubIdle, code, detail, time.Now().UnixMilli())
		return
	}
	if done {
		if merr := s.markSyncedWithBase(ctx, t, row, rel); merr == nil {
			return
		}
	}
	if !row.TransferState.IsActivity() {
		return
	}
	// 失败时把错误码写回行（P0 十三轮：PERM_DENIED 永久失败据此不再自动重试，
	// 避免每轮对账重复撞版权限制等硬墙）。
	_ = s.opt.Store.SyncStates().UpdateState(ctx, rootID, rel,
		row.SyncState, model.SubIdle, t.ErrorCode, t.ErrorDetail, time.Now().UnixMilli())
}

// markSyncedWithBase 任务成功后写基线：云端 Stat 拿真实 mtime/hash，与本地
// mtime 一起落 Base（base 单位毫秒；CloudEntry.Mtime 同为 Unix 毫秒）。
func (s *Service) markSyncedWithBase(ctx context.Context, t *model.TransferTask,
	row *model.SyncStateRow, rel string) error {

	cloudPath := t.DstPath
	if t.Kind == model.TransferDownload {
		cloudPath = t.SrcPath
	}
	p, perr := model.ParseCloudPath(cloudPath)
	if perr != nil {
		return perr
	}
	d, derr := s.Driver(ctx, t.AccountID)
	if derr != nil {
		return derr
	}
	e, serr := d.Stat(ctx, p)
	if serr != nil || e == nil {
		if serr == nil {
			serr = model.E(model.CodeCloudNotFound, "Stat 未返回条目")
		}
		return serr
	}
	var localMtimeMs int64
	if root, rerr := s.opt.Store.SyncRoots().Get(ctx, *t.SyncRootID); rerr == nil {
		abs := filepath.Join(root.LocalPath, filepath.FromSlash(rel))
		if fi, ferr := os.Stat(abs); ferr == nil {
			localMtimeMs = fi.ModTime().UnixMilli()
		}
	}
	if localMtimeMs == 0 {
		localMtimeMs = row.MtimeLocal
	}
	row.SyncState = model.StateSynced
	row.TransferState = model.SubIdle
	row.Progress = 0
	row.UpdatedAt = time.Now().UnixMilli()
	row.Base = model.BaseVersion{
		MtimeLocal: localMtimeMs,
		// CloudEntry.Mtime 已是 Unix 毫秒（契约见 model/node.go），此处**不得**
		// 再乘 1000。此前这里写 `e.Mtime * 1000`，源于"驱动返回秒"的错误假设，
		// 会让 Base.MtimeCloud 比 base 基准大 1000 倍，而 statecalc.matchesBase
		// 做的是精确相等比较 → cloudChangedSinceBase 恒真 → 每次都判"云端已变更"。
		MtimeCloud: e.Mtime,
		Hash:       e.Hash,
	}
	return s.opt.Store.SyncStates().Upsert(ctx, row)
}
