//go:build !windows

// volume_other.go：非 Windows 存根（保证 CI 在 Linux 语义下可编译）。
//
// USN Journal 是 NTFS 专属机制，非 Windows 一律返回明确错误；
// 与 dpapi_other.go 同一套 build-tag 存根模式。
package winapi

import "fmt"

// errNotSupported 是所有存根共用的错误。
func errNotSupported(op string) error {
	return fmt.Errorf("winapi: %s 仅支持 Windows（USN Journal 是 NTFS 专属机制）", op)
}

// VolumePathFromDir 存根。
func VolumePathFromDir(dir string) (string, error) {
	return "", errNotSupported("VolumePathFromDir")
}

// Volume 是存根类型（不可构造、不可用）。
type Volume struct{ path string }

// JournalInfo 是存根类型。
type JournalInfo struct {
	JournalID       uint64
	FirstUsn        int64
	NextUsn         int64
	LowestValidUsn  int64
	MaxUsn          int64
	MaximumSize     int64
	AllocationDelta int64
}

// RawBatch 是存根类型。
type RawBatch struct {
	NextUsn int64
	Bytes   []byte
}

// OpenVolume 存根。
func OpenVolume(volumePath string) (*Volume, error) { return nil, errNotSupported("OpenVolume") }

// Path 存根。
func (v *Volume) Path() string { return v.path }

// Close 存根。
func (v *Volume) Close() error { return nil }

// QueryJournal 存根。
func (v *Volume) QueryJournal() (JournalInfo, error) {
	return JournalInfo{}, errNotSupported("QueryJournal")
}

// ReadJournal 存根。
func (v *Volume) ReadJournal(startUsn int64, reasonMask uint32, maxBytes int) (*RawBatch, error) {
	return nil, errNotSupported("ReadJournal")
}

// EnumUsnData 存根。
func (v *Volume) EnumUsnData(cb func(startFRN uint64, records []byte) (bool, error)) error {
	return errNotSupported("EnumUsnData")
}

// CreateJournal 存根。
func (v *Volume) CreateJournal(maximumSize, allocationDelta uint64) error {
	return errNotSupported("CreateJournal")
}

// DeleteJournal 存根。
func (v *Volume) DeleteJournal(journalID uint64) error {
	return errNotSupported("DeleteJournal")
}

// EnsureJournal 存根。
func (v *Volume) EnsureJournal() (JournalInfo, error) {
	return JournalInfo{}, errNotSupported("EnsureJournal")
}
