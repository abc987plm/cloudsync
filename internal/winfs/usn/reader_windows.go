//go:build windows

// reader_windows.go：按游标增量读取与重放循环（T-11 验收 ①②③）。
package usn

import (
	"context"
	"errors"
	"fmt"

	"github.com/cloudsync/drive/internal/winapi"
	"golang.org/x/sys/windows"
)

// ReadBatchSize 是单次 READ_USN_JOURNAL 的缓冲上限（SDD §3.4：256KB，
// 避免 4MB 级大分配；单批记录数 ≈ 2000+，足够）。
const ReadBatchSize = 256 * 1024

// Reader 是一个卷的 USN Journal 读取器。
type Reader struct {
	vol *winapi.Volume
}

// NewReader 打开卷并确保 journal 存在（NOT_ACTIVE 时按 SDD 默认 32MB 创建）。
func NewReader(volumePath string) (*Reader, error) {
	vol, err := winapi.OpenVolume(volumePath)
	if err != nil {
		return nil, err
	}
	if _, err := vol.EnsureJournal(); err != nil {
		_ = vol.Close()
		return nil, err
	}
	return &Reader{vol: vol}, nil
}

// NewReaderForDir 从任意本地目录定位所在卷并构造 reader。
func NewReaderForDir(dir string) (*Reader, error) {
	vp, err := winapi.VolumePathFromDir(dir)
	if err != nil {
		return nil, err
	}
	return NewReader(vp)
}

// Close 释放卷句柄。
func (r *Reader) Close() error { return r.vol.Close() }

// VolumePath 返回卷路径。
func (r *Reader) VolumePath() string { return r.vol.Path() }

// Query 查询 journal 元数据（journal id / NextUsn / 大小）。
func (r *Reader) Query() (winapi.JournalInfo, error) { return r.vol.QueryJournal() }

// Ensure 确保 journal 存在（NOT_ACTIVE 时按 SDD 默认参数创建），返回元数据。
// journal 溢出自愈（watcher 恢复阶段）的标准入口。
func (r *Reader) Ensure() (winapi.JournalInfo, error) { return r.vol.EnsureJournal() }

// DeleteJournal 删除卷的 USN Journal（验收 ③ 人为截断；生产只在卸载时调用）。
func (r *Reader) DeleteJournal() error {
	info, err := r.vol.QueryJournal()
	if err != nil {
		return err
	}
	return r.vol.DeleteJournal(info.JournalID)
}

// ReadBatch 从 startUsn 读一批记录（非阻塞）。返回记录与本批之后的游标。
//
// 游标已被覆盖/journal 重建 → 返回 *JournalEntryDeletedError（errors.Is 可判别）。
func (r *Reader) ReadBatch(startUsn int64) (Batch, error) {
	raw, err := r.vol.ReadJournal(startUsn, SubscriptionMask, ReadBatchSize)
	if err != nil {
		return Batch{}, AsJournalDeleted(err, r.vol.Path(), 0, startUsn)
	}
	recs, derr := DecodeRecords(raw.Bytes)
	if derr != nil {
		return Batch{}, derr
	}
	return Batch{Records: recs, NextUsn: raw.NextUsn}, nil
}

// Batch 是一次读取的结果。
type Batch struct {
	Records []Record
	// NextUsn 是读取后的游标（下一条记录的序号；启动恢复的持久化值）。
	NextUsn int64
}

// Replay 从 from 游标重放到 to 游标（含）为止的全部记录，逐条回调。
//
// 这是验收 ①「任意游标重放」与启动补偿 recover 的核心路径：
// 循环 ReadBatch 直到 NextUsn > to 或 ctx 取消；回调返回 error 立即终止。
// 期间遇到 journal 溢出 → 原样上抛（调用方决定全量对账）。
func (r *Reader) Replay(ctx context.Context, from, to int64, fn func(Record) error) error {
	if to > 0 && from > to {
		return fmt.Errorf("usn: 重放区间非法 from=%d > to=%d", from, to)
	}
	cursor := from
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := r.ReadBatch(cursor)
		if err != nil {
			return err
		}
		for _, rec := range b.Records {
			if to > 0 && rec.Usn > to {
				return nil
			}
			if err := fn(rec); err != nil {
				return err
			}
		}
		if b.NextUsn <= cursor {
			// 没有新记录（NextUsn 原地不动）＝已追平。
			return nil
		}
		cursor = b.NextUsn
		if to > 0 && cursor > to {
			return nil
		}
	}
}

// EnumAll 全量枚举卷上 MFT 记录（验收 ④；FSCTL_ENUM_USN_DATA 透传）。
func (r *Reader) EnumAll(fn func(Record) error) error {
	return r.vol.EnumUsnData(func(_ uint64, raw []byte) (bool, error) {
		recs, err := DecodeRecords(raw)
		if err != nil {
			return false, err
		}
		for _, rec := range recs {
			if err := fn(rec); err != nil {
				return false, err
			}
		}
		return true, nil
	})
}

// AsJournalDeleted 把底层 Errno 翻译成 JournalEntryDeletedError。
//
// ENTRY_DELETED(1181)：记录被环形缓冲覆盖；NOT_ACTIVE(1179)：journal 被删且未重建。
// 两者对调用方语义相同——丢了的范围不可知，需全量对账。
func AsJournalDeleted(err error, volumePath string, journalID uint64, cursor int64) error {
	if err == nil {
		return nil
	}
	if isJournalErrno(err) {
		return &JournalEntryDeletedError{
			VolumePath: volumePath, JournalID: journalID, SavedCursorUSN: cursor,
		}
	}
	return err
}

// Is 的 Windows 版：锚点匹配 + windows.Errno 匹配（wrap 链里 Errno 仍在）。
func (e *JournalEntryDeletedError) Is(target error) bool {
	return target == error(ErrJournalEntryDeleted) || errors.Is(target, windows.ERROR_JOURNAL_ENTRY_DELETED)
}

// isJournalErrno 判断错误链里是否为 journal 不可用类 Errno：
// ENTRY_DELETED(1181) 记录被覆盖；NOT_ACTIVE(1179) journal 被删；
// DELETE_IN_PROGRESS(1178) 删除进行中（对调用方语义相同：旧游标全部不可信）。
func isJournalErrno(err error) bool {
	return errors.Is(err, windows.ERROR_JOURNAL_ENTRY_DELETED) ||
		errors.Is(err, windows.ERROR_JOURNAL_NOT_ACTIVE) ||
		errors.Is(err, windows.ERROR_JOURNAL_DELETE_IN_PROGRESS)
}
