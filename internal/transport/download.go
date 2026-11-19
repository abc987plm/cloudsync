// 本文件实现下载执行（T-08 download.go，engine.execute 的 download 分支）。
//
// 落盘策略：永远写 `<dst>.part` 临时文件，完成后校验大小 → fsync → 原子改名。
// 直接写目标路径的后果是"下载到一半断网，留下半个损坏文件"——
// 而它看起来和正常文件一模一样，用户只有打开时才会发现。
//
// 续传策略：支持 Range 的驱动从 .part 的末尾继续（DownloadRange 循环）；
// 不支持 Range 的驱动整文件重下（.part 截断为 0）。
// 本地已下载字节数与任务记录不一致时，一律不信任断点（宁可重下）。

package transport

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// downloadStep 是 Range 循环的步长（4MB，与驱动分片下界一致）。
const downloadStep = 4 * 1024 * 1024

// partSuffix 是下载临时文件后缀。
const partSuffix = ".part"

// runDownload 执行一次下载尝试（不含重试循环——那是 runTask 的事）。
func (e *Engine) runDownload(ctx context.Context, t *model.TransferTask) (err error) {
	src, err := model.ParseCloudPath(t.SrcPath)
	if err != nil {
		return err
	}
	drv, err := e.opts.Drivers.Driver(ctx, t.AccountID)
	if err != nil {
		return err
	}

	// ---- 远端大小 ----
	size := t.Size
	if size <= 0 {
		ent, err := drv.Stat(ctx, src)
		if err != nil {
			return err
		}
		if ent.IsDir {
			return model.E(model.CodeParamCloudNotDir, "下载目标不是文件：%s", src.String())
		}
		size = ent.Size
		t.Size = size
	}

	// ---- 本地目标 ----
	if err := os.MkdirAll(filepath.Dir(t.DstPath), 0o755); err != nil {
		return mapLocalErr(err, "创建目标目录")
	}
	tmp := t.DstPath + partSuffix
	// [P0 十三轮] 失败且未写入任何字节 → 清理 .part。此前云端拒发链接（如天翼
	// 版权限制）会在用户目录留下 0 字节幽灵碎片（实测小王子.txt.part）。
	defer func() {
		if err == nil {
			return
		}
		if fi, serr := os.Stat(tmp); serr == nil && fi.Size() == 0 {
			_ = os.Remove(tmp)
		}
	}()
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return mapLocalErr(err, "创建临时下载文件")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return mapLocalErr(err, "读取临时文件信息")
	}

	caps := drv.Capability()
	// 断点可信的三个条件缺一不可：有部分数据、没到全量、与任务记录一致。
	resume := fi.Size() > 0 && fi.Size() < size && t.UploadedBytes == fi.Size() && caps.SupportsRange
	if !resume && fi.Size() > 0 {
		if err := f.Truncate(0); err != nil {
			return mapLocalErr(err, "截断临时文件")
		}
		t.UploadedBytes = 0
	}

	pt := e.progressTracker(t.ID, size)

	var xferErr error
	if resume {
		xferErr = e.downloadByRange(ctx, t, drv, src, f, size, fi.Size(), pt)
	} else {
		xferErr = e.downloadWhole(ctx, t, drv, src, f, size, pt)
	}
	if xferErr != nil {
		return xferErr
	}

	// ---- 完成校验：大小必须严格相等 ----
	fi2, err := f.Stat()
	if err != nil {
		return mapLocalErr(err, "校验下载结果")
	}
	if fi2.Size() != size {
		return model.E(model.CodeCloudConflict,
			"下载完成但大小不符：期望 %d 字节，实际 %d 字节（远端内容可能在传输中被修改）", size, fi2.Size())
	}
	if err := f.Sync(); err != nil {
		return mapLocalErr(err, "落盘校验")
	}
	if err := f.Close(); err != nil {
		return mapLocalErr(err, "关闭临时文件")
	}
	// Windows 上 Rename 到已存在目标会失败：先删旧目标（M1 无版本链）。
	if _, err := os.Stat(t.DstPath); err == nil {
		if err := os.Remove(t.DstPath); err != nil {
			return mapLocalErr(err, "替换旧文件")
		}
	}
	if err := os.Rename(tmp, t.DstPath); err != nil {
		return mapLocalErr(err, "落盘最终文件")
	}
	t.UploadedBytes = size
	pt.flush(size)
	return nil
}

// downloadWhole 整文件下载（驱动侧处理 Range 与流式，引擎只管落盘与计数）。
func (e *Engine) downloadWhole(ctx context.Context, t *model.TransferTask, drv driver.Driver,
	src model.CloudPath, f *os.File, size int64, pt *progressTracker) error {

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return mapLocalErr(err, "定位临时文件")
	}
	w := &countingWriter{
		f:   f,
		pt:  pt,
		onN: func(n int64) { t.UploadedBytes = n },
	}
	opts := driver.DownloadOptions{
		ExpectedSize: size,
		Progress:     func(done int64) { t.UploadedBytes = done; pt.update(done) },
	}
	return drv.Download(ctx, src, w, opts)
}

// downloadByRange 断点续传：从 off 起按 downloadStep 步长逐段拉取。
func (e *Engine) downloadByRange(ctx context.Context, t *model.TransferTask, drv driver.Driver,
	src model.CloudPath, f *os.File, size, off int64, pt *progressTracker) error {

	buf := make([]byte, downloadStep)
	for off < size {
		if ctx.Err() != nil {
			return ctxErr(ctx.Err())
		}
		n := size - off
		if n > downloadStep {
			n = downloadStep
		}
		got, err := drv.DownloadRange(ctx, src, off, n, buf[:n])
		if err != nil {
			e.saveDownloadProgress(ctx, t)
			return err
		}
		if got <= 0 {
			return model.E(model.CodeNetReset, "远端在 %d 偏移返回 0 字节（连接异常中断）", off)
		}
		if _, err := f.WriteAt(buf[:got], off); err != nil {
			return mapLocalErr(err, "写入临时文件")
		}
		off += int64(got)
		t.UploadedBytes = off
		pt.update(off)
		e.saveDownloadProgress(ctx, t)
	}
	return nil
}

// saveDownloadProgress 持久化下载断点（无位图，只有已传字节数）。
func (e *Engine) saveDownloadProgress(ctx context.Context, t *model.TransferTask) {
	sctx := context.WithoutCancel(ctx)
	if err := e.opts.Store.Transfers().SaveProgress(sctx, t.ID, t.UploadedBytes, nil,
		"", t.Attempt, nil); err != nil {
		e.opts.Logger.Warn("transport.progress_persist_failed", "id", t.ID, "err", err.Error())
	}
}

// countingWriter 包装文件写入，把字节数同步给引擎（驱动不走 Progress 回调时兜底）。
type countingWriter struct {
	f   *os.File
	pt  *progressTracker
	n   int64
	onN func(int64)
}

// Write 实现 io.Writer。
func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	w.n += int64(n)
	if w.onN != nil {
		w.onN(w.n)
	}
	if w.pt != nil {
		w.pt.update(w.n)
	}
	return n, err
}

// ensure io.Writer 接口满足（编译期断言）。
var _ io.Writer = (*countingWriter)(nil)
