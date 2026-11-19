// events.go：传输事件循环（暂存盘清理）+ 文件层用到的小工具。

package service

import (
	"context"
	"io/fs"
	"os"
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
func (s *Service) EventLoop(ctx context.Context) {
	if s.engine == nil {
		return
	}
	events := s.engine.Events()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				switch ev.Kind {
				case "done", "failed", "canceled":
					s.cleanupSpool(ctx, ev.TaskID)
					s.settleSyncRow(ctx, ev.TaskID)
				}
				// 扇出给所有 SSE 订阅者（未订阅时 no-op）。
				s.PublishEvent(ev)
			}
		}
	}()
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

// settleSyncRow 把同步盘任务对应的 sync_state 行从活动态复位为 idle
// （P0 十轮：此前任务终态不回写同步行，一次失败会让该文件永远卡在
// queued/running、再也不会重试；下一次对账凭 idle 重新评估并重提交）。
func (s *Service) settleSyncRow(ctx context.Context, taskID string) {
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
	if !row.TransferState.IsActivity() {
		return
	}
	_ = s.opt.Store.SyncStates().UpdateState(ctx, rootID, rel,
		row.SyncState, model.SubIdle, "", "", time.Now().UnixMilli())
}
