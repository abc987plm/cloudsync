//go:build !windows

// reader_other.go：非 Windows 存根（USN Journal 是 NTFS 专属机制）。
package usn

import (
	"context"
	"fmt"

	"github.com/cloudsync/drive/internal/winapi"
)

// errNotSupported 是存根统一错误。
func errNotSupported(op string) error {
	return fmt.Errorf("usn: %s 仅支持 Windows（USN Journal 是 NTFS 专属机制）", op)
}

// Reader 是存根类型。
type Reader struct{}

// Batch 是存根类型。
type Batch struct {
	Records []Record
	NextUsn int64
}

// NewReader 存根。
func NewReader(volumePath string) (*Reader, error) { return nil, errNotSupported("NewReader") }

// NewReaderForDir 存根。
func NewReaderForDir(dir string) (*Reader, error) { return nil, errNotSupported("NewReaderForDir") }

// Close 存根。
func (r *Reader) Close() error { return nil }

// VolumePath 存根。
func (r *Reader) VolumePath() string { return "" }

// Query 查询 journal 元数据。存根（journal 是 NTFS 专属机制）。
func (r *Reader) Query() (winapi.JournalInfo, error) {
	return winapi.JournalInfo{}, errNotSupported("Query")
}

// Ensure 确保 journal 存在。存根。
func (r *Reader) Ensure() (winapi.JournalInfo, error) {
	return winapi.JournalInfo{}, errNotSupported("Ensure")
}

// ReadBatch 存根。
func (r *Reader) ReadBatch(startUsn int64) (Batch, error) {
	return Batch{}, errNotSupported("ReadBatch")
}

// Replay 存根。
func (r *Reader) Replay(ctx context.Context, from, to int64, fn func(Record) error) error {
	return errNotSupported("Replay")
}

// EnumAll 存根。
func (r *Reader) EnumAll(fn func(Record) error) error { return errNotSupported("EnumAll") }

// AsJournalDeleted 存根（非 Windows 不会产生 journal 错误，原样透传）。
func AsJournalDeleted(err error, volumePath string, journalID uint64, cursor int64) error {
	if err == nil {
		return nil
	}
	return err
}

// Is 的非 Windows 版：只匹配本类型锚点（无 Errno 可判）。
func (e *JournalEntryDeletedError) Is(target error) bool {
	return target == error(ErrJournalEntryDeleted)
}
