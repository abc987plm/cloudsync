//go:build windows

// volume_windows_test.go：winapi 卷面真机测试（卷打开/journal 元数据/OpenByFRN）。
package winapi

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestVolumePathFromDir(t *testing.T) {
	dir := t.TempDir()
	vp, err := VolumePathFromDir(dir)
	if err != nil {
		t.Fatalf("VolumePathFromDir 失败: %v", err)
	}
	want := `\\.\` + filepath.VolumeName(dir)
	if vp != want {
		t.Fatalf("卷路径 = %q, 期望 %q", vp, want)
	}
}

func TestOpenVolumeAndQueryJournal(t *testing.T) {
	dir := t.TempDir()
	vp, err := VolumePathFromDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	v, err := OpenVolume(vp)
	if err != nil {
		t.Fatalf("OpenVolume 失败: %v", err)
	}
	defer func() { _ = v.Close() }()

	info, err := v.EnsureJournal()
	if err != nil {
		t.Fatalf("EnsureJournal 失败: %v", err)
	}
	if info.JournalID == 0 {
		t.Fatalf("JournalID = 0: %+v", info)
	}
	if info.MaximumSize == 0 {
		t.Fatal("MaximumSize = 0")
	}
}

func TestOpenByFRNRoundtrip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "目标 文件.txt")
	if err := os.WriteFile(p, []byte("hello frn"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 直接句柄拿 FRN。
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	var bi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &bi); err != nil {
		t.Fatalf("GetFileInformationByHandle 失败: %v", err)
	}
	_ = f.Close()
	frn := uint64(bi.FileIndexHigh)<<32 | uint64(bi.FileIndexLow)
	if frn == 0 {
		t.Fatal("FRN = 0")
	}

	// FRN → 句柄 → 元数据必须与直接句柄一致。
	vp, err := VolumePathFromDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fh, err := OpenByFRN(vp, frn)
	if err != nil {
		t.Fatalf("OpenByFRN 失败: %v", err)
	}
	defer func() { _ = fh.Close() }()
	info, err := fh.Info()
	if err != nil {
		t.Fatalf("Info 失败: %v", err)
	}
	if info.FRN != frn {
		t.Fatalf("FRN 不一致: %#x vs %#x", info.FRN, frn)
	}
	if info.IsDir {
		t.Fatal("文件被识别成目录")
	}
	if info.Size != 9 {
		t.Fatalf("Size = %d, 期望 9", info.Size)
	}

	// 不存在的 FRN 必须明确失败（不能静默返回别的对象）。
	if _, err := OpenByFRN(vp, 0); err == nil {
		t.Fatal("FRN=0 应报错")
	}
}
