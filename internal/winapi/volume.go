// Package winapi 是 USN Journal / NTFS 元数据所需的最小 Win32 面（T-11）。
//
// 约束：
//   - 全部走 golang.org/x/sys/windows 纯 syscall，禁止 cgo（P0 约束）；
//   - 只封装本项目用到的少数调用，不做通用 win32 绑定库；
//   - Windows 专属实现在 *_windows.go（//go:build windows），
//     非 Windows 存根在 *_other.go——保证 CGO_ENABLED=0 在 Linux 下可编译（CI 不挂）。
//
// 本文件（无 build tag）放跨平台共享的常量与文档。
// FSCTL 功能码取 winioctl.h 的公开数值（CTL_CODE(FILE_DEVICE_FILE_SYSTEM=9,
// function, method, FILE_ANY_ACCESS)），x/sys v0.31 未导出这几个 USN 常量：
//
//	FSCTL_ENUM_USN_DATA      = (9<<16)|(44<<2)|METHOD_NEITHER(3) = 0x000900B3
//	FSCTL_READ_USN_JOURNAL   = (9<<16)|(46<<2)|METHOD_NEITHER(3) = 0x000900BB
//	FSCTL_CREATE_USN_JOURNAL = (9<<16)|(57<<2)|METHOD_NEITHER(3) = 0x000900E7
//	FSCTL_QUERY_USN_JOURNAL  = (9<<16)|(61<<2)|METHOD_BUFFERED(0) = 0x000900F4
//	FSCTL_DELETE_USN_JOURNAL = (9<<16)|(62<<2)|METHOD_BUFFERED(0) = 0x000900F8
package winapi

// FSCTL 功能码（winioctl.h 公开数值，x/sys 未导出）。
const (
	// FSCTL_CREATE_USN_JOURNAL 在卷上创建 USN Journal。
	FSCTL_CREATE_USN_JOURNAL = 0x000900E7
	// FSCTL_ENUM_USN_DATA 枚举卷的 MFT（全量文件清单，对账/重放用）。
	FSCTL_ENUM_USN_DATA = 0x000900B3
	// FSCTL_READ_USN_JOURNAL 按游标增量读取 USN 记录。
	FSCTL_READ_USN_JOURNAL = 0x000900BB
	// FSCTL_QUERY_USN_JOURNAL 查询 journal 元数据（ID/NextUSn/大小）。
	FSCTL_QUERY_USN_JOURNAL = 0x000900F4
	// FSCTL_DELETE_USN_JOURNAL 删除 journal（验收 ③ 人为截断用）。
	FSCTL_DELETE_USN_JOURNAL = 0x000900F8
)

// FILE_OPEN_BY_FILE_ID 是 CreateFileW 的标志：lpFileName 传 FILE_ID_DESCRIPTOR
// 结构指针而非路径（x/sys 未导出此标志）。
const FILE_OPEN_BY_FILE_ID = 0x00002000

// USN_DELETE_FLAG_DELETE 是 FSCTL_DELETE_USN_JOURNAL 的 DeleteFlags：
// 立刻删除 journal 并释放 VCN（USN_DELETE_FLAG_NOTIFY 不用）。
const USN_DELETE_FLAG_DELETE = 0x00000001

// ERROR_JOURNAL_* 直接用 x/sys/windows 的 Errno（生成自 SDK winerror.h）：
// windows.ERROR_JOURNAL_ENTRY_DELETED(1181) / ERROR_JOURNAL_NOT_ACTIVE(1179) /
// ERROR_JOURNAL_DELETE_IN_PROGRESS(1178)。
//
// 注意：SDD §4.2.6 把 ENTRY_DELETED 写成 1179，SDK 实为 1181（1179 是 NOT_ACTIVE）；
// 以 SDK 头文件为准，偏差记入交付报告。
