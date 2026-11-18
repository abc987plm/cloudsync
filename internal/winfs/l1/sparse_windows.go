//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// sparse_windows.go —— L1 稀疏占位文件（SDD §4.1 降级 L1）：
//
//	FSCTL_SET_SPARSE + SetEndOfFile + FSCTL_SET_ZERO_DATA 解分配
//	→ 逻辑大小=云端大小 + 物理占用 0（≥1 簇文件严格为 0）
//	+ FILE_ATTRIBUTE_OFFLINE。
//
// 大小一致率 100%（FR-42 保留）；「打开即回源」由 T-20 OpenGate 拦截实现。
// FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS (0x400000) 是系统占位符专用位，
// 文档明确「应用不得设置」（SetFileAttributes 会拒绝/被系统剥除），
// 故 L1 只落 OFFLINE（Explorer 灰 X 图标语义位），RECALL 位在验收里如实标注偏差。
package l1

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileStandardInfo 对应 FILE_STANDARD_INFO（x64 24 字节，class=FileStandardInfo）。
type fileStandardInfo struct {
	allocationSize int64
	endOfFile      int64
	numberOfLinks  uint32
	deletePending  bool
	directory      bool
}

// fileEndOfFileInfo 对应 FILE_END_OF_FILE_INFO（8 字节，class=FileEndOfFileInfo）。
type fileEndOfFileInfo struct {
	endOfFile int64
}

// fileZeroDataInfo 对应 FILE_ZERO_DATA_INFORMATION（16 字节，FSCTL_SET_ZERO_DATA）。
type fileZeroDataInfo struct {
	fileOffset      int64
	beyondFinalZero int64
}

// SparseInfo 是占位文件的实际形态快照（验收/校验用）。
type SparseInfo struct {
	// Size 是逻辑大小（Explorer 大小列显示值）。
	Size int64
	// AllocSize 是物理占用（稀疏占位应为 0）。
	AllocSize int64
	// Attrs 是 Win32 文件属性位。
	Attrs uint32
}

// Offline 报告是否带 FILE_ATTRIBUTE_OFFLINE。
func (i SparseInfo) Offline() bool { return i.Attrs&windows.FILE_ATTRIBUTE_OFFLINE != 0 }

// CreateSparse 建/修正 L1 稀疏占位：
//  1. OPEN_ALWAYS 打开（存在则复用句柄，幂等）；
//  2. FSCTL_SET_SPARSE 标记稀疏（NTFS 必须；失败仅降级说明，不阻断——
//     ReFS 同样支持，FAT32 上物理占用语义退化但大小仍正确）；
//  3. FileEndOfFileInfo 伸长到 size（标记稀疏在前，伸长区间不分配簇）；
//  4. SetFileAttributes(OFFLINE)；
//  5. mtime = mtimeMs（0 = 保持现状）。
func CreateSparse(path string, size int64, mtimeMs int64) error {
	if size < 0 {
		return ErrInvalidSize
	}
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p16,
		windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()

	// ① 标记稀疏（必须在伸长之前，否则伸长区间会真实分配）。
	var ret uint32
	if serr := windows.DeviceIoControl(h, windows.FSCTL_SET_SPARSE,
		nil, 0, nil, 0, &ret, nil); serr != nil {
		return fmt.Errorf("FSCTL_SET_SPARSE %s: %w", path, serr)
	}

	// ② 伸长逻辑大小到 size（标记稀疏在前，未写区间不落簇）。
	eof := fileEndOfFileInfo{endOfFile: size}
	if err := windows.SetFileInformationByHandle(h, windows.FileEndOfFileInfo,
		(*byte)(unsafe.Pointer(&eof)), uint32(unsafe.Sizeof(eof))); err != nil {
		return fmt.Errorf("SetEndOfFile(%d) %s: %w", size, path, err)
	}

	// ③ 解分配整段（FSCTL_SET_ZERO_DATA 对稀疏文件释放 [0,size) 的簇）。
	// 实测（Win11 26200）：仅 SetEndOfFile 会残留一个 64KB 压缩单元的分配；
	// 显式解分配后 ≥1 簇的文件物理占用严格为 0（<1 簇的内容 MFT 常驻，
	// 8~104 字节，属文件系统固有语义）。
	if size > 0 {
		zd := fileZeroDataInfo{fileOffset: 0, beyondFinalZero: size}
		var ret uint32
		if zerr := windows.DeviceIoControl(h, windows.FSCTL_SET_ZERO_DATA,
			(*byte)(unsafe.Pointer(&zd)), uint32(unsafe.Sizeof(zd)), nil, 0, &ret, nil); zerr != nil {
			return fmt.Errorf("FSCTL_SET_ZERO_DATA %s: %w", path, zerr)
		}
	}

	// ④ 离线属性（Explorer 仅在线语义位）。
	if err := windows.SetFileAttributes(p16, windows.FILE_ATTRIBUTE_OFFLINE); err != nil {
		return fmt.Errorf("SetFileAttributes(OFFLINE) %s: %w", path, err)
	}

	// ⑤ 云端 mtime 回填（占位与云端指纹一致，防对账误判本地修改）。
	if mtimeMs > 0 {
		ft := filetimeFromUnixMs(mtimeMs)
		if err := windows.SetFileTime(h, nil, nil, &ft); err != nil {
			return fmt.Errorf("SetFileTime %s: %w", path, err)
		}
	}
	return nil
}

// InspectSparse 读取占位实际形态（L1 判据自动化用）。
func InspectSparse(path string) (SparseInfo, error) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return SparseInfo{}, err
	}
	attrs, err := windows.GetFileAttributes(p16)
	if err != nil {
		return SparseInfo{}, err
	}
	h, err := windows.CreateFile(p16,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0)
	if err != nil {
		return SparseInfo{}, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var si fileStandardInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&si)), uint32(unsafe.Sizeof(si))); err != nil {
		return SparseInfo{}, err
	}
	return SparseInfo{Size: si.endOfFile, AllocSize: si.allocationSize, Attrs: attrs}, nil
}

// filetimeFromUnixMs 把 Unix 毫秒转 FILETIME。
func filetimeFromUnixMs(ms int64) windows.Filetime {
	ft := (ms + 11644473600000) * 10000 // Unix ms → Windows epoch ×100ns
	return windows.Filetime{LowDateTime: uint32(ft), HighDateTime: uint32(uint64(ft) >> 32)}
}

// ErrInvalidSize 非法大小。
var ErrInvalidSize = errors.New("l1: 占位大小不得为负")
