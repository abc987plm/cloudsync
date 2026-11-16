//go:build windows

// fileinfo_windows.go：FileID → 句柄（OpenFileById）与句柄元数据（T-11）。
//
// 用途：路径上溯与重命名配对需要「FRN → 属性」的反查能力。
// 走 kernel32 的 OpenFileById（hVolumeHint = 卷句柄），比 CreateFile 的
// FILE_OPEN_BY_FILE_ID 隐式用法更明确（后者要求 lpFileName 传结构指针，
// 在部分 Windows 版本上报 ERROR_INVALID_NAME，实测不通用）。
package winapi

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileIDType 枚举（FILE_ID_TYPE）：0 = 8 字节 FileID（NTFS FRN）。
const fileIDTypeFileID = 0

// fileReadAttributes 是 FILE_READ_ATTRIBUTES（0x80）：只读元数据的最小权限访问。
//
// 根因记录（2026-11-16 排查，TestOpenByFRNRoundtrip 确定性失败）：
// 本机系统对「按 ID 打开 + 数据读」的组合返回 ERROR_INVALID_NAME(123)——
// C: 与 D: 两个卷行为完全一致，且 FILE_READ_ATTRIBUTES 打开同一 FRN 成功拿到句柄，
// 代码自 T-11 后零改动。结论：系统级（安全组件/系统更新）收紧了 by-ID 数据读，
// 并非单卷状态或代码回归。因此本包按 FRN 打开统一用**最小权限 FILE_READ_ATTRIBUTES**：
// 项目的全部用途都是"FRN → 属性反查"（路径上溯/改名配对），从不读数据内容；
// 若未来确需读内容，必须先经 Info 拿到路径再按路径打开（by-ID 数据读不可依赖）。
const fileReadAttributes = 0x00000080

// fileIDDescriptor 对应 FILE_ID_DESCRIPTOR（C sizeof = 24：DWORD + FILE_ID_TYPE
// + 16 字节 FILE_ID_128 联合；dwSize 必须填 24，填 16 会报 INVALID_PARAMETER）。
type fileIDDescriptor struct {
	Size   uint32
	Type   int32
	FileID int64   // LARGE_INTEGER 联合成员（FileIdType 分支）
	pad    [8]byte // FILE_ID_128 的剩余 8 字节（保证 sizeof = 24）
}

// openFileByIdProc 是 kernel32!OpenFileById 的延迟绑定（x/sys 未导出）。
var openFileByIdProc = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenFileById")

// FileHandle 是按 FRN 打开的文件/目录句柄。
type FileHandle struct {
	h windows.Handle
}

// OpenByFRN 按 FileReferenceNumber 打开卷上的对象。
//
// volumePath 形如 \\.\C:（OpenVolume 同源）；FRN 是 USN 记录里的
// FileReferenceNumber。失败常见原因：FRN 已被删除/复用（ERROR_FILE_NOT_FOUND）。
func OpenByFRN(volumePath string, frn uint64) (*FileHandle, error) {
	vol, err := OpenVolume(volumePath)
	if err != nil {
		return nil, err
	}
	fh, err := vol.OpenByFRN(frn)
	_ = vol.Close() // OpenFileById 拿到独立句柄后，卷提示句柄即可释放
	if err != nil {
		return nil, err
	}
	return fh, nil
}

// OpenByFRN 是 Volume 的实例方法（复用已打开的卷句柄做 hVolumeHint）。
//
// 权限口径：FILE_READ_ATTRIBUTES（最小权限，见 const 注释的根因记录）。
// 句柄只用于 Info() 元数据读取，不支持读写数据。
func (v *Volume) OpenByFRN(frn uint64) (*FileHandle, error) {
	desc := fileIDDescriptor{
		Size:   uint32(unsafe.Sizeof(fileIDDescriptor{})),
		Type:   fileIDTypeFileID,
		FileID: int64(frn),
	}
	var h uintptr
	r1, _, e1 := openFileByIdProc.Call(
		uintptr(v.h),                   // hVolumeHint
		uintptr(unsafe.Pointer(&desc)), // lpFileId
		uintptr(fileReadAttributes),    // dwDesiredAccess（最小权限）
		uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
		0, // lpSecurityAttributes
		uintptr(windows.FILE_FLAG_BACKUP_SEMANTICS), // dwFlagsAndAttributes
	)
	if r1 == 0 || r1 == uintptr(windows.InvalidHandle) {
		if ee, ok := e1.(windows.Errno); ok && ee != 0 {
			return nil, fmt.Errorf("winapi: OpenFileById(%s, frn=%#x) 失败: %w", v.path, frn, ee)
		}
		return nil, fmt.Errorf("winapi: OpenFileById(%s, frn=%#x) 失败", v.path, frn)
	}
	h = r1
	return &FileHandle{h: windows.Handle(h)}, nil
}

// Close 关闭句柄（幂等）。
func (f *FileHandle) Close() error {
	if f.h != 0 {
		err := windows.CloseHandle(f.h)
		f.h = 0
		if err != nil {
			return fmt.Errorf("winapi: 关闭 FRN 句柄失败: %w", err)
		}
	}
	return nil
}

// FileInfo 是句柄的最小元数据面。
type FileInfo struct {
	// FRN 是 NTFS FileReferenceNumber（即 USN 记录的 FileReferenceNumber）。
	FRN uint64
	// IsDir 为 true 表示目录。
	IsDir bool
	// Size 是文件字节数（目录恒 0）。
	Size int64
	// MtimeMs 是最后写入时间（Unix 毫秒，全项目统一口径）。
	MtimeMs int64
}

// Info 读取句柄元数据（GetFileInformationByHandle）。
func (f *FileHandle) Info() (FileInfo, error) {
	var bi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(f.h, &bi); err != nil {
		return FileInfo{}, fmt.Errorf("winapi: GetFileInformationByHandle 失败: %w", err)
	}
	return FileInfo{
		FRN:     uint64(bi.FileIndexHigh)<<32 | uint64(bi.FileIndexLow),
		IsDir:   bi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		Size:    int64(bi.FileSizeHigh)<<32 | int64(bi.FileSizeLow),
		MtimeMs: bi.LastWriteTime.Nanoseconds() / 1_000_000,
	}, nil
}
