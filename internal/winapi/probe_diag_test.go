//go:build windows

package winapi

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestProbeOpenByFRNDiag 是 OpenByFRN 的环境诊断测试（常驻，log-only 不作断言）。
//
// 背景（2026-11-16 TestOpenByFRNRoundtrip 确定性失败排查）：本机系统对
// 「按 ID 打开 + 数据读」返回 ERROR_INVALID_NAME(123)，C:/D: 两卷行为一致，
// FILE_READ_ATTRIBUTES 打开成功——结论为系统级策略收紧（安全组件/系统更新），
// 修复 = OpenByFRN 改用最小权限 FILE_READ_ATTRIBUTES（fileinfo_windows.go）。
// 本测试输出 FRN 获取与多形态打开的结果矩阵，机器再次出现 by-ID 打开异常时
// 先跑它做对照（-v 看 log）。
func TestProbeOpenByFRNDiag(t *testing.T) {
	roots := []string{os.TempDir(), `D:\script\网盘同步盘软件`}
	for _, root := range roots {
		root := filepath.Clean(root)
		if _, err := os.Stat(root); err != nil {
			t.Logf("%s: 不存在，跳过", root)
			continue
		}
		dir, err := os.MkdirTemp(root, "probe-")
		if err != nil {
			t.Logf("%s: 建临时目录失败: %v", root, err)
			continue
		}
		defer func() { _ = os.RemoveAll(dir) }()

		p := filepath.Join(dir, "probe.txt")
		if err := os.WriteFile(p, []byte("probe"), 0o644); err != nil {
			t.Logf("%s: 写文件失败: %v", root, err)
			continue
		}
		vp, err := VolumePathFromDir(dir)
		if err != nil {
			t.Logf("%s: 卷推导失败: %v", root, err)
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			t.Logf("%s: 打开失败: %v", root, err)
			continue
		}
		var bi windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &bi); err != nil {
			t.Logf("%s: GetFileInformationByHandle 失败: %v", root, err)
			_ = f.Close()
			continue
		}
		_ = f.Close()
		frn := uint64(bi.FileIndexHigh)<<32 | uint64(bi.FileIndexLow)
		t.Logf("[%s] vp=%s tmpDir=%s frn=%#x", root, vp, dir, frn)

		// FILE_ID_INFO（128 位 FileId 语义核对）。
		h, err := windows.CreateFile(windows.StringToUTF16Ptr(p), windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err == nil {
			type fileIdInfo struct {
				VolumeSerialNumber uint64
				FileId             [16]byte
			}
			var fi fileIdInfo
			e2 := windows.GetFileInformationByHandleEx(h, 18, (*byte)(unsafe.Pointer(&fi)), uint32(unsafe.Sizeof(fi)))
			if e2 == nil {
				t.Logf("[%s] FILE_ID_INFO VolumeSerial=%#x FileId128=% x", root, fi.VolumeSerialNumber, fi.FileId)
			} else {
				t.Logf("[%s] GetFileInformationByHandleEx(FileIdInfo) 失败: %v", root, e2)
			}
			_ = windows.CloseHandle(h)
		}

		// OpenFileById 形态矩阵。
		tryByID := func(label string, access uint32) {
			vol, err := OpenVolume(vp)
			if err != nil {
				t.Logf("  %s: OpenVolume 失败: %v", label, err)
				return
			}
			desc := fileIDDescriptor{Size: uint32(unsafe.Sizeof(fileIDDescriptor{})), Type: fileIDTypeFileID, FileID: int64(frn)}
			r1, _, e1 := openFileByIdProc.Call(
				uintptr(vol.h), uintptr(unsafe.Pointer(&desc)),
				uintptr(access), uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
				0, uintptr(windows.FILE_FLAG_BACKUP_SEMANTICS))
			errno, _ := e1.(windows.Errno)
			t.Logf("  %s: r1=%#x errno=%d", label, r1, uint32(errno))
			_ = vol.Close()
		}
		tryByID("OpenFileById GENERIC_READ", windows.GENERIC_READ)
		tryByID("OpenFileById FILE_READ_ATTRIBUTES", 0x80)

		// CreateFileW + FILE_OPEN_BY_FILE_ID：24 字节 descriptor 与 8 字节裸 ID 两种形态。
		vol, err := OpenVolume(vp)
		if err != nil {
			t.Logf("  CreateFile 分支: OpenVolume 失败: %v", err)
			continue
		}
		kernel32 := windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateFileW")
		desc := fileIDDescriptor{Size: 24, Type: fileIDTypeFileID, FileID: int64(frn)}
		r1, _, e1 := kernel32.Call(
			uintptr(unsafe.Pointer(&desc)), uintptr(windows.GENERIC_READ),
			uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
			0, uintptr(windows.OPEN_EXISTING),
			uintptr(windows.FILE_FLAG_BACKUP_SEMANTICS|FILE_OPEN_BY_FILE_ID), 0)
		errno, _ := e1.(windows.Errno)
		t.Logf("  CreateFile FILE_OPEN_BY_FILE_ID(24B desc): r1=%#x errno=%d", r1, uint32(errno))
		if r1 != 0 && r1 != uintptr(windows.InvalidHandle) {
			_ = windows.CloseHandle(windows.Handle(r1))
		}
		rawID := int64(frn)
		r1b, _, e1b := kernel32.Call(
			uintptr(unsafe.Pointer(&rawID)), uintptr(windows.GENERIC_READ),
			uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
			0, uintptr(windows.OPEN_EXISTING),
			uintptr(windows.FILE_FLAG_BACKUP_SEMANTICS|FILE_OPEN_BY_FILE_ID), 0)
		errnoB, _ := e1b.(windows.Errno)
		t.Logf("  CreateFile FILE_OPEN_BY_FILE_ID(8B raw): r1=%#x errno=%d", r1b, uint32(errnoB))
		if r1b != 0 && r1b != uintptr(windows.InvalidHandle) {
			_ = windows.CloseHandle(windows.Handle(r1b))
		}
		_ = vol.Close()
	}
}
