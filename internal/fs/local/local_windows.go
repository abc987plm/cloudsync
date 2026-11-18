//go:build windows

// local_windows.go：路径 → FRN 反查（T-14，仅重建索引场景启用 WithFRN）。
//
// 走 CreateFileW(FILE_READ_ATTRIBUTES | FILE_FLAG_BACKUP_SEMANTICS) +
// GetFileInformationByHandle：FILE_READ_ATTRIBUTES 不受对方共享模式限制，
// 独占句柄的文件也能取到 FRN（与 T-12 属性探测同一结论）。
package local

import (
	"golang.org/x/sys/windows"
)

// frnOf 返回路径的 NTFS FileReferenceNumber；失败返回 0（未知）。
// 逐条目开句柄的代价约 100µs，仅 WithFRN=true 时调用。
func frnOf(absPath string) uint64 {
	p, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return 0
	}
	h, err := windows.CreateFile(p,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0)
	if err != nil {
		return 0
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var bi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &bi); err != nil {
		return 0
	}
	return uint64(bi.FileIndexHigh)<<32 | uint64(bi.FileIndexLow)
}

// offlineAttr 探测文件是否带 FILE_ATTRIBUTE_OFFLINE（L1 稀疏占位/脱水文件标志）。
// 一次 GetFileAttributesW（约 2µs）；目标不存在/探测失败返回 false（按真实内容处理）。
func offlineAttr(absPath string) bool {
	p, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		return false
	}
	return attrs&windows.FILE_ATTRIBUTE_OFFLINE != 0
}
