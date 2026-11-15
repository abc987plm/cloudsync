//go:build windows

package sync

// stable_windows.go：④ 写入完成判定的 Windows 探测实现（SDD §4.2.4）。
//
// 三个平台原语：
//   - probeAttributes：CreateFile(FILE_READ_ATTRIBUTES) + GetFileInformationByHandle
//     —— O(1) 不读内容，且 FILE_READ_ATTRIBUTES 不受对方共享模式限制，
//     独占句柄（FILE_SHARE_NONE）也能取到 size/mtime；
//   - probeShareOpen：CreateFile(GENERIC_READ, 全共享) —— 检测"是否有别的进程
//     持有写句柄"（条件 B）；ERROR_SHARING_VIOLATION 即冲突；
//   - copyOnUpload：共享冲突时的拷贝阶梯（SDD §4.2.4 的 copy_on_upload），
//     四级降序：全共享 → 读写共享 → 读共享 → 备份特权（覆盖 SQLite .db 这类
//     "允许读共享"持有者与 Outlook .pst 这类完全独占持有者）。

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// defaultProber 是 Windows 平台的默认探测器。
type defaultProber struct{}

// Sample 实现 Prober。
func (defaultProber) Sample(absPath string) SampleResult {
	res := SampleResult{Exists: false, Size: -1, Mtime: -1}
	size, mtime, err := probeAttributes(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return res
		}
		// 其他属性读取失败（权限等）：按存在但不可判稳处理。
		res.Exists = true
		res.SharingViolation = false
		res.Openable = false
		return res
	}
	res.Exists = true
	res.Size = size
	res.Mtime = mtime
	res.Openable, res.SharingViolation = probeShareOpen(absPath)
	return res
}

// probeAttributes 读取文件属性（FILE_READ_ATTRIBUTES，绕过共享限制）。
func probeAttributes(absPath string) (int64, int64, error) {
	p, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return -1, -1, err
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return -1, -1, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var bi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &bi); err != nil {
		return -1, -1, err
	}
	size := int64(uint64(bi.FileSizeHigh)<<32 | uint64(bi.FileSizeLow))
	mtime := int64(uint64(bi.LastWriteTime.HighDateTime)<<32|uint64(bi.LastWriteTime.LowDateTime)-116444736000000000) / 10000
	return size, mtime, nil
}

// probeShareOpen 条件 B：尝试以全共享方式打开。
//
// 返回 (openable, sharingViolation)。注意共享判定的双向性：
// 我们请求 GENERIC_READ 且声明 R|W|D 共享——对方持有写访问或未共享读时即冲突。
func probeShareOpen(absPath string) (bool, bool) {
	p, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return false, false
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err == nil {
		_ = windows.CloseHandle(h)
		return true, false
	}
	if isErrnoSharingViolation(err) {
		return false, true
	}
	// 其他错误（权限不足等）：不算共享冲突，按可开处理（条件 B 放行）。
	return true, false
}

// isErrnoSharingViolation 判断底层错误是否 ERROR_SHARING_VIOLATION(32)。
func isErrnoSharingViolation(err error) bool {
	var e windows.Errno
	for err != nil {
		if en, ok := err.(windows.Errno); ok {
			e = en
			break
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return e == windows.ERROR_SHARING_VIOLATION
}

// copyOnUpload 共享冲突时的拷贝阶梯（验收⑤）。
//
// 依次尝试：全共享读 → 读写共享 → 读共享 → 备份特权读。
// 成功返回临时文件路径（调用方上传后负责删除）；全部失败返回最后一个错误。
// 各级尝试都有超时语义（CreateFile 立即返回，不阻塞），满足"不卡死"。
func copyOnUpload(absPath string) (string, error) {
	dir := filepath.Dir(absPath)
	tmp, err := os.CreateTemp(dir, ".cs_upload_*.tmp")
	if err != nil {
		return "", fmt.Errorf("sync: 创建上传临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	src := absPath
	var lastErr error
	for _, mode := range []struct {
		name string
		open func(string) (*os.File, error)
	}{
		{"full_share", openFullShare},
		{"rw_share", openWithShare(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)},
		{"r_share", openWithShare(windows.FILE_SHARE_READ)},
		{"backup", openBackup},
	} {
		f, openErr := mode.open(src)
		if openErr != nil {
			lastErr = openErr
			continue
		}
		if _, copyErr := io.Copy(tmp, f); copyErr != nil {
			_ = f.Close()
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", fmt.Errorf("sync: copy_on_upload 拷贝失败 (%s): %w", mode.name, copyErr)
		}
		_ = f.Close()
		if closeErr := tmp.Close(); closeErr != nil {
			_ = os.Remove(tmpName)
			return "", fmt.Errorf("sync: copy_on_upload 临时文件关闭失败: %w", closeErr)
		}
		return tmpName, nil
	}
	_ = tmp.Close()
	_ = os.Remove(tmpName)
	return "", fmt.Errorf("sync: copy_on_upload 全部尝试失败: %w", lastErr)
}

// openWithShare 以指定共享模式读打开。
func openWithShare(share uint32) func(string) (*os.File, error) {
	return func(absPath string) (*os.File, error) {
		p, err := windows.UTF16PtrFromString(absPath)
		if err != nil {
			return nil, err
		}
		h, err := windows.CreateFile(p, windows.GENERIC_READ, share,
			nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(h), absPath), nil
	}
}

// openFullShare 全共享（R|W|D）读打开。
func openFullShare(absPath string) (*os.File, error) {
	return openWithShare(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE |
		windows.FILE_SHARE_DELETE)(absPath)
}

// openBackup 备份特权读打开（覆盖 FILE_SHARE_NONE 独占持有者）。
//
// 需要 SE_BACKUP_PRIVILEGE（管理员组默认持有但处于禁用态，这里显式启用）。
// 非提权进程会得到 ERROR_PRIVILEGE_NOT_HELD——属预期失败，进入下一级或报错。
func openBackup(absPath string) (*os.File, error) {
	if err := enableBackupPrivilege(); err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), absPath), nil
}

// enableBackupPrivilege 启用当前进程的 SE_BACKUP_PRIVILEGE（幂等）。
func enableBackupPrivilege() error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer func() { _ = tok.Close() }()
	var tp windows.Tokenprivileges
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr("SeBackupPrivilege"),
		&tp.Privileges[0].Luid); err != nil {
		return err
	}
	tp.PrivilegeCount = 1
	tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	return windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil)
}
