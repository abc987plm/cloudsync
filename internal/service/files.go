// files.go：文件操作与传输任务的业务入口（T-09 handlers 的后端）。
//
// 两条上传路线的区别（M1）：
//   - Web 上传（/files/upload）：请求体先落到暂存盘，再入传输队列——
//     浏览器断开/超时都不影响任务，进度可在 UI 轮询；
//   - 同步盘上传（M2 起）：本地路径直接入队，无需暂存。

package service

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/cloudsync/drive/internal/model"
)

// ListFiles 列目录（驱动侧分页；M1 不做索引缓存，那是 M2 对账引擎的事）。
func (s *Service) ListFiles(ctx context.Context, path string, page model.Page) (*model.ListResult, error) {
	p, err := model.ParseCloudPath(path)
	if err != nil {
		return nil, err
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return nil, err
	}
	d, err := s.Driver(ctx, acc.ID)
	if err != nil {
		return nil, err
	}
	if !p.IsAccountRoot() && p.IsSpaceRoot() {
		// 空间根：仅当该段是能力声明的空间段（如 webdav 的"根目录"）才回落到账号根；
		// 未声明空间的驱动（mock）第一段是普通目录，直接按目录列。
		if _, isSpace := d.Capability().SpaceBySegment(p.SpaceSegment()); isSpace {
			p = model.CloudPath{Drive: p.Drive, Account: p.Account}
		}
	}
	page.NormalizeLimit()
	return d.List(ctx, p, page)
}

// StatFile 取单个条目元数据。
func (s *Service) StatFile(ctx context.Context, path string) (*model.CloudEntry, error) {
	p, err := model.ParseCloudPath(path)
	if err != nil {
		return nil, err
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return nil, err
	}
	d, err := s.Driver(ctx, acc.ID)
	if err != nil {
		return nil, err
	}
	return d.Stat(ctx, p)
}

// Mkdir 建目录。
func (s *Service) Mkdir(ctx context.Context, path string) (*model.CloudEntry, error) {
	p, err := model.ParseCloudPath(path)
	if err != nil {
		return nil, err
	}
	if p.Base() == "" {
		return nil, model.E(model.CodeParamInvalid, "目录路径缺少最后一段：%s", path)
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return nil, err
	}
	d, err := s.Driver(ctx, acc.ID)
	if err != nil {
		return nil, err
	}
	return d.Mkdir(ctx, p.Parent(), p.Base())
}

// RenameFile 重命名（驱动无 Move 时由驱动的降级链处理）。
func (s *Service) RenameFile(ctx context.Context, path, newName string) error {
	p, err := model.ParseCloudPath(path)
	if err != nil {
		return err
	}
	if err := model.ValidateCloudRelPath(newName); err != nil {
		return err
	}
	if err := validateSegmentLocal(newName); err != nil {
		return err
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return err
	}
	d, err := s.Driver(ctx, acc.ID)
	if err != nil {
		return err
	}
	dst := p.Parent().Join(newName)
	return d.Move(ctx, p, dst)
}

// validateSegmentLocal 校验单个文件名（本地可见名不得是 Windows 保留名）。
func validateSegmentLocal(name string) error {
	if err := model.ValidateLocalName(name); err != nil {
		return err
	}
	return nil
}

// DeleteFile 删除文件（默认进回收站，驱动不支持时直接删）。
func (s *Service) DeleteFile(ctx context.Context, path string) error {
	p, err := model.ParseCloudPath(path)
	if err != nil {
		return err
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return err
	}
	d, err := s.Driver(ctx, acc.ID)
	if err != nil {
		return err
	}
	return d.Delete(ctx, p, driverDeleteOptions())
}

// driverDeleteOptions 默认删除选项（优先回收站）。
func driverDeleteOptions() deleteOptions { return deleteOptions{Trash: true} }

// DownloadStream 把云端文件流式写到 w（Web UI 的"下载/另存为"走这里，不占传输队列）。
func (s *Service) DownloadStream(ctx context.Context, path string, w io.Writer) (*model.CloudEntry, error) {
	p, err := model.ParseCloudPath(path)
	if err != nil {
		return nil, err
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return nil, err
	}
	d, err := s.Driver(ctx, acc.ID)
	if err != nil {
		return nil, err
	}
	ent, err := d.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	if ent.IsDir {
		return nil, model.E(model.CodeParamCloudNotDir, "%s 是目录，不支持流式下载", path)
	}
	if err := d.Download(ctx, p, w, driverDownloadOptions(ent)); err != nil {
		return nil, err
	}
	return ent, nil
}

// SpoolUpload 把上传流落到暂存盘并创建传输任务，返回任务 ID。
//
// 暂存目录：SpoolDir/<uuid>.spool。任务终态后由事件循环清理（见 events.go）。
func (s *Service) SpoolUpload(ctx context.Context, dstPath string, size int64, r io.Reader) (string, error) {
	p, err := model.ParseCloudPath(dstPath)
	if err != nil {
		return "", err
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return "", err
	}
	if s.engine == nil {
		return "", model.E(model.CodeSysInternal, "传输引擎未装配")
	}
	spool := filepath.Join(s.opt.SpoolDir, uuid.NewString()+".spool")
	f, err := os.Create(spool)
	if err != nil {
		return "", errWrapLocal(err, "创建暂存文件")
	}
	written, cpErr := io.Copy(f, r)
	closeErr := f.Close()
	if cpErr != nil || closeErr != nil {
		_ = os.Remove(spool)
		if cpErr != nil {
			return "", errWrapLocal(cpErr, "写入暂存文件")
		}
		return "", errWrapLocal(closeErr, "关闭暂存文件")
	}
	if size > 0 && written != size {
		_ = os.Remove(spool)
		return "", model.E(model.CodeCloudConflict,
			"请求体长度不符：声明 %d 字节，实际 %d 字节", size, written)
	}

	task := &model.TransferTask{
		Kind: model.TransferUpload, AccountID: acc.ID, DriveID: acc.DriveID,
		Priority: model.PriorityUser, FileKey: p.CloudString(),
		SrcPath: spool, DstPath: dstPath, Size: written,
	}
	if err := s.engine.Submit(ctx, task); err != nil {
		_ = os.Remove(spool)
		return "", err
	}
	return task.ID, nil
}

// CreateDownloadTask 创建"云端 → 本地路径"的下载任务。
func (s *Service) CreateDownloadTask(ctx context.Context, srcPath, dstPath string) (string, error) {
	p, err := model.ParseCloudPath(srcPath)
	if err != nil {
		return "", err
	}
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return "", err
	}
	if s.engine == nil {
		return "", model.E(model.CodeSysInternal, "传输引擎未装配")
	}
	task := &model.TransferTask{
		Kind: model.TransferDownload, AccountID: acc.ID, DriveID: acc.DriveID,
		Priority: model.PriorityUser, FileKey: p.CloudString(),
		SrcPath: srcPath, DstPath: dstPath,
	}
	if err := s.engine.Submit(ctx, task); err != nil {
		return "", err
	}
	return task.ID, nil
}

// ListTransfers 按条件列任务。
func (s *Service) ListTransfers(ctx context.Context, accountID string, states []model.TransferState, limit int) ([]model.TransferTask, error) {
	return s.opt.Store.Transfers().List(ctx, transferQueryOf(accountID, states, limit))
}

// GetTransfer 取单个任务。
func (s *Service) GetTransfer(ctx context.Context, id string) (*model.TransferTask, error) {
	return s.opt.Store.Transfers().Get(ctx, id)
}

// CancelTransfer 取消任务。
func (s *Service) CancelTransfer(ctx context.Context, id string) error {
	if s.engine == nil {
		return model.E(model.CodeSysInternal, "传输引擎未装配")
	}
	return s.engine.Cancel(ctx, id)
}

// isSpoolPath 判断路径是否在暂存目录内（事件循环清理用）。
func (s *Service) isSpoolPath(p string) bool {
	if p == "" {
		return false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	return strings.HasPrefix(abs, s.absSpoolDir())
}

// absSpoolDir 暂存目录的绝对路径（缓存一次）。
func (s *Service) absSpoolDir() string {
	if s.spoolAbs == "" {
		abs, err := filepath.Abs(s.opt.SpoolDir)
		if err != nil {
			abs = s.opt.SpoolDir
		}
		s.spoolAbs = abs
	}
	return s.spoolAbs
}
