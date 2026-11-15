//go:build !windows

// fileinfo_other.go：非 Windows 存根（见 volume_other.go）。
package winapi

import "fmt"

// FileHandle 是存根类型。
type FileHandle struct{}

// FileInfo 是存根类型。
type FileInfo struct {
	FRN     uint64
	IsDir   bool
	Size    int64
	MtimeMs int64
}

// OpenByFRN 存根。
func OpenByFRN(volumePath string, frn uint64) (*FileHandle, error) {
	return nil, fmt.Errorf("winapi: OpenByFRN 仅支持 Windows（USN Journal 是 NTFS 专属机制）")
}

// Close 存根。
func (f *FileHandle) Close() error { return nil }

// Info 存根。
func (f *FileHandle) Info() (FileInfo, error) {
	return FileInfo{}, fmt.Errorf("winapi: Info 仅支持 Windows")
}
