// Package usn 是 NTFS USN Journal 的自研封装（T-11，SDD §3.4 / ADR-02）。
//
// 为什么自研而不用 fsnotify（SDD §3.4 决策表）：USN 记录带 FileReferenceNumber
// （重命名配对的关键）、游标单调可持久化、可从任意游标重放、溢出有明确错误码。
//
// 包结构：
//   - types.go（本文件，无 build tag）：记录结构、USN_RECORD_V2/V3 解码、
//     Reason → 事件类型映射、journal 溢出专用错误。纯逻辑，任何平台可编译可单测；
//   - reader_windows.go / reader_other.go：依赖卷句柄的读取循环（平台分文件）。
//
// 与 SDD 的偏差（已记入交付报告）：ERROR_JOURNAL_ENTRY_DELETED 的实际值是
// 1181 而非 SDD 写的 1179（SDK winerror.h，1179 = ERROR_JOURNAL_NOT_ACTIVE）。
package usn

import (
	"encoding/binary"
	"fmt"
	"unicode/utf16"
)

// USN_REASON_* 标志位（winioctl.h；SDD §3.4 订阅清单）。
const (
	ReasonDataOverwrite   uint32 = 0x00000001
	ReasonDataExtend      uint32 = 0x00000002
	ReasonDataTruncation  uint32 = 0x00000004
	ReasonFileCreate      uint32 = 0x00000100
	ReasonFileDelete      uint32 = 0x00000200
	ReasonEAChange        uint32 = 0x00040000
	ReasonHardLinkChange  uint32 = 0x00010000
	ReasonRenameOldName   uint32 = 0x00001000
	ReasonRenameNewName   uint32 = 0x00002000
	ReasonClose           uint32 = 0x80000000
	ReasonDirectoryCreate uint32 = 0x00000100 // 目录创建与文件创建共用 FILE_CREATE 位
	ReasonDirectoryDelete uint32 = 0x00000200
)

// SubscriptionMask 是 reader 默认的 Reason 订阅掩码（SDD §3.4 原文清单）。
//
// CLOSE 位保留在掩码里：ReturnOnlyOnClose=false 时记录仍实时返回，
// 记录的 Reason 里带 CLOSE 位可用来判定"该条目已落盘完毕"。
const SubscriptionMask = ReasonDataOverwrite | ReasonDataExtend | ReasonDataTruncation |
	ReasonFileCreate | ReasonFileDelete | ReasonEAChange | ReasonHardLinkChange |
	ReasonRenameOldName | ReasonRenameNewName | ReasonClose

// Record 是解码后的 USN 记录（V2/V3 统一形态）。
type Record struct {
	// FRN 是 FileReferenceNumber（V3 的 FILE_ID_128 取低 64 位，NTFS 现役仅 64 位）。
	FRN uint64
	// ParentFRN 是父目录的 FileReferenceNumber（路径上溯的钥匙）。
	ParentFRN uint64
	// Usn 是该记录的序号（journal 流内单调递增的字节偏移）。
	Usn int64
	// TimestampMs 是记录时间（Unix 毫秒）。
	TimestampMs int64
	// Reason 是 USN_REASON_* 位或。
	Reason uint32
	// FileAttributes 是 NTFS 属性（0x10 = DIRECTORY）。
	FileAttributes uint32
	// Name 是文件名（V2/V3 的 FileName 字段，UTF-16LE 已转 UTF-8）。
	Name string
}

// IsDir 判断记录是否目录。
func (r Record) IsDir() bool { return r.FileAttributes&0x10 != 0 }

// 版本常量（USN_RECORD_Vx.MajorVersion）。
const (
	usnRecordV2 = 2
	usnRecordV3 = 3
)

// DecodeRecords 解码一批原始记录字节（READ_USN_JOURNAL / ENUM_USN_DATA 的
// 记录区）。V2 按 4 字节对齐，V3 按 8 字节对齐（内核保证；解码器同样自守）。
//
// 容错策略：单条记录畸形（长度越界/版本未知）即停止解码并返回已解出的部分 +
// 错误——journal 是追加流，坏了后面也不可信（SDD §4.2.6 的兜底语义）。
func DecodeRecords(b []byte) ([]Record, error) {
	var recs []Record
	off := 0
	for off+4 <= len(b) {
		length := int(binary.LittleEndian.Uint32(b[off:]))
		if length == 0 {
			// 0 长度 = V2→V3 边界的对齐填充（内核保证 V3 起始 8 对齐，
			// V2 4 对齐；间隙只可能是 4 的倍数个 0 字节）。跳过继续。
			off += 4
			continue
		}
		if off+length > len(b) {
			return recs, fmt.Errorf("usn: 记录长度 %d 越界（偏移 %d，缓冲 %d）", length, off, len(b))
		}
		version := binary.LittleEndian.Uint16(b[off+4:])
		var rec Record
		var err error
		switch version {
		case usnRecordV2:
			rec, err = decodeV2(b[off : off+length])
		case usnRecordV3:
			rec, err = decodeV3(b[off : off+length])
		default:
			return recs, fmt.Errorf("usn: 未知记录版本 %d（偏移 %d）", version, off)
		}
		if err != nil {
			return recs, err
		}
		recs = append(recs, rec)
		off += length
		if version == usnRecordV3 {
			// V3 起记录按 8 字节对齐（V2 仍是 4；对齐针对下一条的起始偏移）。
			off = (off + 7) &^ 7
		}
	}
	return recs, nil
}

// decodeV2 解析 USN_RECORD_V2（最短 60 字节 + 文件名）。
func decodeV2(b []byte) (Record, error) {
	if len(b) < 60 {
		return Record{}, fmt.Errorf("usn: V2 记录过短 %d", len(b))
	}
	nameLen := int(binary.LittleEndian.Uint16(b[56:]))
	nameOff := int(binary.LittleEndian.Uint16(b[58:]))
	return Record{
		FRN:            binary.LittleEndian.Uint64(b[8:]),
		ParentFRN:      binary.LittleEndian.Uint64(b[16:]),
		Usn:            int64(binary.LittleEndian.Uint64(b[24:])),
		TimestampMs:    filetimeToUnixMs(binary.LittleEndian.Uint64(b[32:])),
		Reason:         binary.LittleEndian.Uint32(b[40:]),
		FileAttributes: binary.LittleEndian.Uint32(b[52:]),
		Name:           utf16Name(b, nameOff, nameLen),
	}, nil
}

// decodeV3 解析 USN_RECORD_V3（最短 76 字节 + 文件名，FileID 为 16 字节）。
func decodeV3(b []byte) (Record, error) {
	if len(b) < 76 {
		return Record{}, fmt.Errorf("usn: V3 记录过短 %d", len(b))
	}
	nameLen := int(binary.LittleEndian.Uint16(b[72:]))
	nameOff := int(binary.LittleEndian.Uint16(b[74:]))
	return Record{
		FRN:            binary.LittleEndian.Uint64(b[8:]),  // FILE_ID_128 低 64 位
		ParentFRN:      binary.LittleEndian.Uint64(b[24:]), // 同上
		Usn:            int64(binary.LittleEndian.Uint64(b[40:])),
		TimestampMs:    filetimeToUnixMs(binary.LittleEndian.Uint64(b[48:])),
		Reason:         binary.LittleEndian.Uint32(b[56:]),
		FileAttributes: binary.LittleEndian.Uint32(b[68:]),
		Name:           utf16Name(b, nameOff, nameLen),
	}, nil
}

// utf16Name 从记录内取 UTF-16LE 文件名并转 UTF-8。
func utf16Name(b []byte, off, ln int) string {
	if off+ln > len(b) || ln == 0 {
		return ""
	}
	u16 := make([]uint16, ln/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(b[off+i*2:])
	}
	return string(utf16.Decode(u16))
}

// filetimeToUnixMs 把 FILETIME（1601 起 100ns）转 Unix 毫秒。
func filetimeToUnixMs(t uint64) int64 {
	// 116444736000000000 = 1601→1970 的 100ns 差。
	return int64((t - 116444736000000000) / 10000)
}

// ---- 事件类型映射（SDD ADR-02 ①归一化的输入枚举） ----

// 事件类型（intake ① 归一化的输出形态；T-12 直接消费）。
const (
	EventCreate    = "create"     // FILE_CREATE
	EventDelete    = "delete"     // FILE_DELETE
	EventModify    = "modify"     // DATA_OVERWRITE / EXTEND / TRUNCATION
	EventRenameOld = "rename_old" // RENAME_OLD_NAME（配对：FRN 相同）
	EventRenameNew = "rename_new" // RENAME_NEW_NAME
	EventHardLink  = "hardlink"   // HARD_LINK_CHANGE
	EventEAChange  = "ea_change"  // EA_CHANGE
	EventClose     = "close"      // 仅 CLOSE 位（只读打开落盘，无内容变化）
	EventUnknown   = "unknown"
)

// EventKindOf 把 Reason 位映射成主事件类型。
//
// 优先级：rename > create/delete > data > hardlink > ea > close。
// 一条记录可同时带多个位（如 CLOSE|DATA_EXTEND），映射取语义最强的主类型，
// 原始 Reason 仍随 Record 完整保留给上游过滤。
func EventKindOf(reason uint32) string {
	switch {
	case reason&ReasonRenameNewName != 0:
		return EventRenameNew
	case reason&ReasonRenameOldName != 0:
		return EventRenameOld
	case reason&ReasonFileCreate != 0:
		return EventCreate
	case reason&ReasonFileDelete != 0:
		return EventDelete
	case reason&(ReasonDataOverwrite|ReasonDataExtend|ReasonDataTruncation) != 0:
		return EventModify
	case reason&ReasonHardLinkChange != 0:
		return EventHardLink
	case reason&ReasonEAChange != 0:
		return EventEAChange
	case reason&ReasonClose != 0:
		return EventClose
	default:
		return EventUnknown
	}
}

// ---- journal 溢出专用错误（验收 ③；SDD §4.2.6） ----

// ErrJournalEntryDeleted 是溢出类错误的判别锚点（errors.Is 用）。
//
// 语义：游标指向的记录已被环形缓冲覆盖或 journal 被删除重建，
// 丢失范围不可知，唯一正确兜底是全量 stat 对账（SDD §4.2.6）。
var ErrJournalEntryDeleted = &JournalEntryDeletedError{}

// JournalEntryDeletedError 是 USN Journal 溢出/重建的专用错误类型。
type JournalEntryDeletedError struct {
	// VolumePath 是发生溢出的卷。
	VolumePath string
	// JournalID 是请求时的 journal id（与当前卷的 id 不同即"重建"情形）。
	JournalID uint64
	// SavedCursorUSN 是停止时保存的游标（诊断用，0 = 未带）。
	SavedCursorUSN int64
}

// Error 实现 error。
func (e *JournalEntryDeletedError) Error() string {
	return fmt.Sprintf("usn: journal 记录已被覆盖/删除（卷 %s，journal %#x，游标 %d）——需全量对账",
		e.VolumePath, e.JournalID, e.SavedCursorUSN)
}

// Is 的实现分平台：Windows 版（reader_windows.go）额外匹配
// windows.ERROR_JOURNAL_ENTRY_DELETED Errno；非 Windows 版（reader_other.go）
// 只匹配本类型锚点。
// AsJournalDeleted（Errno → 专用错误的翻译）同样分平台实现。
