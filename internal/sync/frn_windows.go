//go:build windows

// frn_windows.go —— 路径 → FRN（NTFS FileReferenceNumber），USN 归一化必需。
//
// USN 记录只带 FRN/父 FRN，不带路径；归一化靠"从 FRN 一路向上到同步盘根"。
// 根的 FRN 必须真实（否则链永远到不了根 → 事件全部丢弃）。绑定时未记录
// RootFRN（历史数据为 0）时由 WatchManager 启动时现算。
package sync

import (
	"golang.org/x/sys/windows"
)

// frnOfPath 返回路径的 NTFS FRN；失败返回 0。
func frnOfPath(absPath string) uint64 {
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
