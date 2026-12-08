// 本文件实现上传执行（T-08 upload.go，engine.execute 的 upload 分支）。
//
// 三条路径，按能力降序：
//  1. 分片上传：SupportsMultipart 且驱动实现 PutParter → 会话 + 位图 + PutPart 循环；
//  2. 整文件上传：驱动自己按 Plan 分片（WebDAV 的 PUT 走这里）；
//  3. 两者都不可用 → DRIVER_UNSUPPORTED（终态失败，不静默降级成"假装成功"）。
//
// 断点续传不变式：每个分片完成后立刻落库（位图 + 会话 JSON），
// 进程被强杀后最多重传"正在传的那一片"。

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/fs/local"
	"github.com/cloudsync/drive/internal/model"
)

// isPlaceholder 判定本地路径是否为未下载的云端占位（注入优先，默认走平台探测）。
func (e *Engine) isPlaceholder(absPath string) bool {
	if e.opts.IsPlaceholder != nil {
		return e.opts.IsPlaceholder(absPath)
	}
	return local.IsOffline(absPath)
}

// mapLocalErr 把本地文件系统错误映射为 AppError（上传/下载共用）。
//
// 停账号/限流等云端语义不在这里——本地错误只有"能等好"与"得用户动手"两类。
func mapLocalErr(err error, what string) error {
	if err == nil {
		return nil
	}
	var perr *fs.PathError
	if errors.As(err, &perr) {
		switch {
		case errors.Is(perr.Err, syscall.ENOENT):
			return model.E(model.CodeCloudNotFound, "%s：文件不存在（%s）", what, perr.Path)
		case errors.Is(perr.Err, syscall.ENOSPC):
			return model.E(model.CodeLocalDiskFull, "%s：磁盘已满（%s）", what, perr.Path)
		case errors.Is(perr.Err, syscall.EACCES), errors.Is(perr.Err, syscall.EPERM):
			return model.E(model.CodeParamLocalNotWritable, "%s：无权限（%s）", what, perr.Path)
		case errors.Is(perr.Err, fs.ErrExist):
			return model.E(model.CodeCloudConflict, "%s：已存在同名对象（%s）", what, perr.Path)
		case isSharingViolation(perr.Err):
			return model.E(model.CodeLocalFileLocked, "%s：文件被其他程序占用（%s）", what, perr.Path)
		}
	}
	return model.Wrap(model.CodeSysInternal, err, what)
}

// isSharingViolation 判断 Windows 共享冲突（ERROR_SHARING_VIOLATION = 32）。
//
// 杀毒/索引器短暂占用源文件是最常见的"上传失败"，判 Locked 走退避而不是终态失败。
func isSharingViolation(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == 32
	}
	return false
}

// runUpload 执行一次上传尝试（不含重试循环——那是 runTask 的事）。
func (e *Engine) runUpload(ctx context.Context, t *model.TransferTask) error {
	// ---- 占位护栏（第三十三轮数据丢失事故）----
	// L1 稀疏占位（OFFLINE）的 metadata 在、内容不在：读它得 0 字节，但文件大小
	// 与云端一致，所以 size 校验拦不住。此前 USN 实时路径把它当"本地新增"提交上传，
	// 结果用 58MB 全零覆盖了云端原件（transfer_tasks 可查：14:42:19 upload done）。
	// 这里是最后一道防线：任何路径想把占位当内容上传，一律终态失败、给出明确原因。
	// 放在最前：不依赖驱动装配，也不浪费一次云端会话。
	if e.isPlaceholder(t.SrcPath) {
		return model.E(model.CodeSysInvalidState,
			"源文件是未下载的云端占位（仅云端，内容不在本地），拒绝上传空内容：%s", t.SrcPath)
	}
	dst, err := model.ParseCloudPath(t.DstPath)
	if err != nil {
		return err
	}
	drv, err := e.opts.Drivers.Driver(ctx, t.AccountID)
	if err != nil {
		return err
	}

	// ---- 源文件 ----
	f, err := os.Open(t.SrcPath)
	if err != nil {
		return mapLocalErr(err, "打开本地源文件")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return mapLocalErr(err, "读取源文件信息")
	}
	if fi.IsDir() {
		return model.E(model.CodeParamCloudNotDir, "源路径是目录，不是文件：%s", t.SrcPath)
	}
	size := fi.Size()
	if t.Size > 0 && t.Size != size {
		return model.E(model.CodeCloudConflict,
			"源文件大小已变化（任务记录 %d 字节，当前 %d 字节），为避免半文件请重新提交", t.Size, size)
	}
	t.Size = size

	// ---- 半文件防线：源变了就作废全部断点 ----
	fp, err := fileFingerprint(f, fi)
	if err != nil {
		return mapLocalErr(err, "计算源文件指纹")
	}
	if t.SrcFingerprint != "" && t.SrcFingerprint != fp {
		e.resetResume(ctx, t, "源文件指纹变化，断点作废")
	}
	t.SrcFingerprint = fp // 进程内比对用；跨进程指纹由提交方（API/sync 层）写入

	doUpload := func() error {
		caps := drv.Capability()
		plan, err := caps.PlanChunks(size)
		if err != nil {
			return err
		}
		// ---- 路径选择 ----
		pp, canMultipart := drv.(driver.PutParter)
		if plan.Mode == model.PlanMultipart && (!caps.SupportsMultipart || !canMultipart) {
			// 能力声明分片但驱动没实现 PutParter：整文件上传兜底（WebDAV 即此形态）。
			return e.putWhole(ctx, t, drv, dst, f, size, plan)
		}
		if plan.Mode == model.PlanSingleShot {
			return e.putWhole(ctx, t, drv, dst, f, size, plan)
		}
		return e.putMultipart(ctx, t, drv, pp, dst, f, size, plan)
	}

	// 父目录确保（P0 十六轮）：云端缺目录是 CLOUD_NOT_FOUND 的最常见来源，
	// 上传前逐级 Mkdir（幂等）；遇 NOT_FOUND 再兜底一次后重试，避免永久失败。
	e.ensureCloudParents(ctx, t, dst, drv)
	err = doUpload()
	if err != nil && model.CodeOf(err) == model.CodeCloudNotFound {
		e.opts.Logger.Warn("transport.upload_parent_missing_retry", "task", t.ID, "dst", t.DstPath)
		e.ensureCloudParents(ctx, t, dst, drv)
		err = doUpload()
	}
	return err
}

// putWhole 整文件上传（single_shot，或驱动无分片实现时的兜底）。
//
// 注意：兜底路径的断点语义是 resumeMode=restart（整文件重传），
// WebDAV 的 ResumeUploadSession 恒 false 正是为此——上层别显示"续传中"。
func (e *Engine) putWhole(ctx context.Context, t *model.TransferTask, drv driver.Driver,
	dst model.CloudPath, f *os.File, size int64, plan model.Plan) error {

	pt := e.progressTracker(t.ID, size)
	sess := driver.UploadSession{
		Path:     dst,
		Size:     size,
		Plan:     plan,
		Progress: pt.update,
	}
	if _, err := drv.Upload(ctx, sess, f); err != nil {
		return err
	}
	t.UploadedBytes = size
	pt.flush(size)
	return nil
}

// putMultipart 分片上传：会话复用/重建 + 位图跳片 + 逐片落库。
func (e *Engine) putMultipart(ctx context.Context, t *model.TransferTask, drv driver.Driver,
	pp driver.PutParter, dst model.CloudPath, f *os.File, size int64, plan model.Plan) error {

	// ---- 会话：能续则续，不能续则重建 ----
	var data model.UploadSessionData
	if t.RemoteSession != "" {
		if json.Unmarshal([]byte(t.RemoteSession), &data) == nil && data.UploadID != "" && data.Size == size {
			if ok, err := drv.ResumeUploadSession(ctx, data, dst, size); err == nil && ok {
				// 会话仍有效，继续用。
			} else {
				data = model.UploadSessionData{}
			}
		} else {
			data = model.UploadSessionData{} // JSON 损坏或大小不符：作废
		}
	}
	if data.UploadID == "" {
		d, err := drv.CreateUploadSession(ctx, dst, size, plan)
		if err != nil {
			return err
		}
		data = d
		t.RemoteSession = marshalSession(data)
		e.saveProgress(ctx, t)
	}

	// ---- 位图：片数对不上就作废（能力声明可能被探测校正过）----
	t.ChunkCount = plan.ChunkCount
	t.ChunkSize = plan.ChunkSize
	var bm model.Bitmap
	if raw := t.ChunkBitmap; len(raw) > 0 {
		if b, n, err := model.DecodeBitmap(raw); err == nil && n == plan.ChunkCount {
			bm = b
		} else {
			e.resetResume(ctx, t, "分片数与当前方案不符，断点作废")
		}
	}
	if bm == nil {
		bm = model.NewBitmap(plan.ChunkCount)
		t.UploadedBytes = 0
	}

	// ---- 逐片上传 ----
	pt := e.progressTracker(t.ID, size)
	buf := make([]byte, plan.ChunkSize)
	done := int64(0) // 已完成字节数（含断点跳过的片）
	for partNo := int32(0); partNo < plan.ChunkCount; partNo++ {
		if ctx.Err() != nil {
			return ctxErr(ctx.Err())
		}
		if bm.IsSet(partNo) {
			done += plan.LengthOf(partNo) // 断点跳片：这就是"重启后重传 ≤1 片"的来源
			continue
		}
		length := plan.LengthOf(partNo)
		offset := plan.OffsetOf(partNo)
		n, err := f.ReadAt(buf[:length], offset)
		if err != nil && (err != io.EOF || int64(n) != length) {
			return mapLocalErr(err, "读取源文件分片")
		}
		if _, err := pp.PutPart(ctx, data, partNo, offset, buf[:n]); err != nil {
			e.saveProgress(ctx, t) // 失败前把已完成片落库
			return err
		}
		bm.Set(partNo)
		done += length
		t.UploadedBytes = done
		// 关键：位图同步回内存任务对象（t.ChunkBitmap），
		// 否则同一进程内的下一次尝试读到的是旧位图，断点形同虚设。
		t.ChunkBitmap = model.EncodeBitmap(bm, plan.ChunkCount)
		e.saveProgress(ctx, t)
		pt.update(done)
	}

	// ---- 完成 ----
	if _, err := drv.CompleteUpload(ctx, data); err != nil {
		return err
	}
	t.UploadedBytes = size
	pt.flush(size)
	return nil
}

// resetResume 作废断点（位图/会话/已传字节），并在能落库时立刻落库。
func (e *Engine) resetResume(ctx context.Context, t *model.TransferTask, reason string) {
	e.opts.Logger.Warn("transport.resume_reset", "id", t.ID, "reason", reason)
	t.ChunkBitmap = nil
	t.RemoteSession = ""
	t.UploadedBytes = 0
	e.saveProgress(ctx, t)
}

// saveProgress 持久化断点（失败只记日志：进度丢失可以重传，不能阻塞任务）。
//
// 断点真源是任务对象本身（t.ChunkBitmap/t.RemoteSession/t.UploadedBytes），
// 落库只是让"进程重启后"也能续上；同进程内重试直接读任务对象。
func (e *Engine) saveProgress(ctx context.Context, t *model.TransferTask) {
	sctx := context.WithoutCancel(ctx)
	if err := e.opts.Store.Transfers().SaveProgress(sctx, t.ID, t.UploadedBytes, t.ChunkBitmap,
		t.RemoteSession, t.Attempt, nil); err != nil {
		e.opts.Logger.Warn("transport.progress_persist_failed", "id", t.ID, "err", err.Error())
	}
}

// marshalSession 序列化上传会话（失败返回空串，代价是重启后重建会话）。
func marshalSession(d model.UploadSessionData) string {
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}

// ctxErr 把 ctx 错误映射为可裁决的 AppError（NET_CANCELED / NET_TIMEOUT）。
func ctxErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return model.E(model.CodeNetTimeout, "传输超时被取消")
	}
	if errors.Is(err, context.Canceled) {
		return model.E(model.CodeNetCanceled, "传输被取消")
	}
	return model.Wrap(model.CodeSysInternal, err, fmt.Sprintf("ctx 异常：%v", err))
}
