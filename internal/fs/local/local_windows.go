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

// IsOffline 报告路径是否带 FILE_ATTRIBUTE_OFFLINE（L1 稀疏占位/脱水文件标志）。
//
// 语义：true 表示"文件元数据在、内容不在本地"——读它只会得到 0 字节内容。
// 同步引擎与上传链路必须据此把它当"未下载"，否则会把空内容当成用户修改回传云端
// （第三十三轮数据丢失事故：58MB 占位被 USN 当本地新增上传，覆盖云端原件）。
func IsOffline(absPath string) bool { return offlineAttr(absPath) }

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
