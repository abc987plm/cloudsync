//go:build windows

// volume_windows.go：USN Journal 的卷句柄与 DeviceIoControl 封装（T-11）。
//
// 设计要点：
//   - 卷打开用 \\.\C: 形态（GENERIC_READ + 读共享），USN 普通用户即可读（R6 已 Spike 验证）；
//   - READ_USN_JOURNAL 用 V1 输入结构（MinMajorVersion=2/MaxMajorVersion=3，
//     同时收 V2/V3 记录；V2 是 NTFS 现状，V3 为 16 字节 FileID 的未来形态）；
//   - 单次读取由调用方给 maxBytes（usn.Reader 默认 256KB，SDD §3.4 避免 4MB 级大分配）；
//   - 错误一律 wrap 成带上下文的 error；journal 溢出类错误保持原 Errno 可 errors.Is 判别。
package winapi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Volume 是已打开的卷句柄（并发安全：句柄可同时用于多个 DeviceIoControl）。
type Volume struct {
	path string // 规范化的 \\.\C: 形态
	h    windows.Handle
}

// JournalInfo 是 FSCTL_QUERY_USN_JOURNAL 的结果（USN_JOURNAL_DATA_V1）。
type JournalInfo struct {
	JournalID       uint64
	FirstUsn        int64
	NextUsn         int64
	LowestValidUsn  int64
	MaxUsn          int64
	MaximumSize     int64
	AllocationDelta int64
}

// RawBatch 是一次 FSCTL_READ_USN_JOURNAL 的原始输出：
// Bytes 前 8 字节之后紧跟 0..N 条 USN_RECORD（由 usn 包解码）。
type RawBatch struct {
	// NextUsn 是本批之后的游标（内核返回的第一个 int64）。
	NextUsn int64
	// Bytes 是记录区（不含前 8 字节的 NextUsn）。
	Bytes []byte
}

// usnJournalDataV1 对应 READ_USN_JOURNAL_DATA_V1（C 结构 48 字节，
// BOOLEAN 按自然对齐补到 4 字节；Go struct 显式 uint32 保证布局一致）。
type usnJournalDataV1 struct {
	StartUsn          int64
	ReasonMask        uint32
	ReturnOnlyOnClose uint32 // BOOLEAN；0 = 记录在写入时就返回（不等 close）
	Timeout           int64  // 毫秒；0 = 不等待
	BytesToWaitFor    uint64 // 0 = 缓冲里有就返回
	UsnJournalID      uint64
	MinMajorVersion   uint16
	MaxMajorVersion   uint16
}

// usnJournalDataOutV1 对应 USN_JOURNAL_DATA_V1（56 字节）。
type usnJournalDataOutV1 struct {
	UsnJournalID    uint64
	FirstUsn        int64
	NextUsn         int64
	LowestValidUsn  int64
	MaxUsn          int64
	MaximumSize     int64
	AllocationDelta int64
}

// mftEnumDataV0 对应 MFT_ENUM_DATA_V0（FSCTL_ENUM_USN_DATA 输入，24 字节）。
//
// 踩坑记录（本机 Win11 实测）：
//   - SDK 的 MFT_ENUM_DATA_V1（40 字节，Min/MaxMajorVersion 为 DWORDLONG）传 40 字节
//     输入会得到 ERROR_INVALID_PARAMETER(87)；28 字节（WORD 版本字段）虽被接受但语义未定义；
//   - HighUsn 必须填 journal 的 MaxUsn：填 0 时驱动按 "LastUsn <= 0" 过滤，
//     新建/近期变更过的文件会被静默排除（全卷枚举缺 3193 条记录）；
//   - V0 + HighUsn=MaxUsn 是 Everything 等主流工具的标准做法。
type mftEnumDataV0 struct {
	StartFileReferenceNumber uint64
	LowUSN                   uint64
	HighUSN                  uint64
}

// createUsnJournalData 对应 CREATE_USN_JOURNAL_DATA（16 字节）。
type createUsnJournalData struct {
	MaximumSize     uint64
	AllocationDelta uint64
}

// deleteUsnJournalData 对应 DELETE_USN_JOURNAL_DATA（16 字节，DWORD 补齐）。
type deleteUsnJournalData struct {
	UsnJournalID uint64
	DeleteFlags  uint32
}

// VolumePathFromDir 把任意本地目录映射成卷设备路径："D:\素材\tmp" → "\\.\D:"。
//
// 用 GetVolumePathNameW（挂载点/subst 都正确），失败时回退到 filepath.VolumeName。
func VolumePathFromDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("winapi: 解析目录失败: %w", err)
	}
	if _, err := os.Stat(abs); err != nil {
		return "", fmt.Errorf("winapi: 目录不存在 %s: %w", abs, err)
	}
	buf := make([]uint16, windows.MAX_PATH+1)
	p, err := windows.UTF16PtrFromString(abs)
	if err != nil {
		return "", fmt.Errorf("winapi: 路径转 UTF16 失败: %w", err)
	}
	if err := windows.GetVolumePathName(p, &buf[0], uint32(len(buf))); err == nil {
		vol := windows.UTF16ToString(buf) // 形如 "C:\"
		vol = strings.TrimRight(vol, "\\")
		if vol != "" {
			return `\\.\` + vol, nil
		}
	}
	drive := filepath.VolumeName(abs) // "C:"
	if drive == "" {
		return "", fmt.Errorf("winapi: 无法定位 %s 所在卷", abs)
	}
	return `\\.\` + drive, nil
}

// OpenVolume 打开卷设备（路径形如 \\.\C:，见 VolumePathFromDir）。
func OpenVolume(volumePath string) (*Volume, error) {
	p, err := windows.UTF16PtrFromString(volumePath)
	if err != nil {
		return nil, fmt.Errorf("winapi: 卷路径非法 %q: %w", volumePath, err)
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("winapi: 打开卷 %s 失败: %w", volumePath, err)
	}
	return &Volume{path: volumePath, h: h}, nil
}

// Path 返回卷设备路径。
func (v *Volume) Path() string { return v.path }

// Close 关闭句柄（幂等）。
func (v *Volume) Close() error {
	if v.h != 0 {
		err := windows.CloseHandle(v.h)
		v.h = 0
		if err != nil {
			return fmt.Errorf("winapi: 关闭卷句柄失败: %w", err)
		}
	}
	return nil
}

// deviceIoControl 是 windows.DeviceIoControl 的薄包装（补错误上下文）。
func (v *Volume) deviceIoControl(code uint32, in, out []byte) (uint32, error) {
	var returned uint32
	var inPtr, outPtr *byte
	if len(in) > 0 {
		inPtr = &in[0]
	}
	if len(out) > 0 {
		outPtr = &out[0]
	}
	err := windows.DeviceIoControl(v.h, code, inPtr, uint32(len(in)),
		outPtr, uint32(len(out)), &returned, nil)
	if err != nil {
		return returned, err
	}
	return returned, nil
}

// QueryJournal 查询 journal 元数据。卷未启用 journal 时返回
// windows.ERROR_JOURNAL_NOT_ACTIVE（调用方可据此先 CreateJournal）。
func (v *Volume) QueryJournal() (JournalInfo, error) {
	out := make([]byte, unsafe.Sizeof(usnJournalDataOutV1{}))
	if _, err := v.deviceIoControl(FSCTL_QUERY_USN_JOURNAL, nil, out); err != nil {
		return JournalInfo{}, fmt.Errorf("winapi: QUERY_USN_JOURNAL 失败 (%s): %w", v.path, err)
	}
	d := (*usnJournalDataOutV1)(unsafe.Pointer(&out[0]))
	return JournalInfo{
		JournalID:       d.UsnJournalID,
		FirstUsn:        d.FirstUsn,
		NextUsn:         d.NextUsn,
		LowestValidUsn:  d.LowestValidUsn,
		MaxUsn:          d.MaxUsn,
		MaximumSize:     int64(d.MaximumSize),
		AllocationDelta: int64(d.AllocationDelta),
	}, nil
}

// ReadJournal 按游标读一批 USN 记录（非阻塞：Timeout=0、BytesToWaitFor=0）。
//
// 返回的 RawBatch.Bytes 由 usn.DecodeRecords 解码（本层不懂记录格式）。
// 游标已被环形缓冲覆盖时返回 windows.ERROR_JOURNAL_ENTRY_DELETED——
// 由 usn 包转成专用错误类型上抛（SDD §4.2.6）。
func (v *Volume) ReadJournal(startUsn int64, reasonMask uint32, maxBytes int) (*RawBatch, error) {
	if maxBytes <= 8 {
		return nil, fmt.Errorf("winapi: maxBytes 必须 > 8（需容纳 NextUsn 前缀）")
	}
	in := usnJournalDataV1{
		StartUsn:          startUsn,
		ReasonMask:        reasonMask,
		ReturnOnlyOnClose: 0,
		Timeout:           0,
		BytesToWaitFor:    0,
		UsnJournalID:      0, // 0 = 由句柄所在卷解析（V1 必填卷的 journal id？见下）
		MinMajorVersion:   2,
		MaxMajorVersion:   3,
	}
	// UsnJournalID 必须显式传入：先查一次保证正确（普通用户一次 QUERY 的开销可忽略）。
	info, err := v.QueryJournal()
	if err != nil {
		return nil, err
	}
	in.UsnJournalID = info.JournalID

	out := make([]byte, maxBytes)
	returned, err := v.deviceIoControl(FSCTL_READ_USN_JOURNAL, unsafe.Slice(
		(*byte)(unsafe.Pointer(&in)), unsafe.Sizeof(in)), out)
	if err != nil {
		return nil, err
	}
	if returned < 8 {
		return nil, fmt.Errorf("winapi: READ_USN_JOURNAL 返回 %d 字节（< 8）", returned)
	}
	nextUsn := int64(*(*uint64)(unsafe.Pointer(&out[0])))
	return &RawBatch{NextUsn: nextUsn, Bytes: out[8:returned]}, nil
}

// EnumUsnData 全量枚举卷上的 MFT 记录（FSCTL_ENUM_USN_DATA）。
//
// 回调收到每一"批"的原始记录字节（0..N 条 USN_RECORD_V2/V3，由 usn 包解码）；
// 回调返回 false 提前终止。该调用遍历整个卷（百万条目级），仅限对账/重放场景。
//
// HighUSN 固定取 journal 的 MaxUsn：传 0 会导致近期有变更的文件被驱动过滤掉
// （LastUsn ∈ [LowUsn, HighUsn] 过滤语义，见 mftEnumDataV0 注释）。
func (v *Volume) EnumUsnData(cb func(startFRN uint64, records []byte) (bool, error)) error {
	// 取 MaxUsn 作 HighUSN；journal 未启用时退化为最大 int64（枚举仍走 MFT）。
	info, err := v.QueryJournal()
	if err != nil {
		if !isErrno(err, windows.ERROR_JOURNAL_NOT_ACTIVE) {
			return err
		}
		info.MaxUsn = 1<<63 - 1
	}
	in := mftEnumDataV0{LowUSN: 0, HighUSN: uint64(info.MaxUsn)}
	out := make([]byte, 256*1024)
	inBytes := unsafe.Slice((*byte)(unsafe.Pointer(&in)), unsafe.Sizeof(in))
	retry1784 := 0
	for {
		returned, err := v.deviceIoControl(FSCTL_ENUM_USN_DATA, inBytes, out)
		if err != nil {
			// ERROR_HANDLE_EOF(38) = 枚举自然结束（StartFileReferenceNumber 越过
			// 最后一条 MFT 记录），是正常终止信号而非错误。
			if isErrno(err, windows.ERROR_HANDLE_EOF) {
				return nil
			}
			// ERROR_INVALID_USER_BUFFER(1784) 在并发 FSCTL 负载下会瞬时出现，
			// 有界重试（实测 200ms 内恢复）。
			if isErrno(err, windows.ERROR_INVALID_USER_BUFFER) && retry1784 < 5 {
				retry1784++
				time.Sleep(200 * time.Millisecond)
				continue
			}
			return fmt.Errorf("winapi: ENUM_USN_DATA 失败 (%s): %w", v.path, err)
		}
		// 返回体前 8 字节是下一次的 StartFileReferenceNumber；0 = 枚举完成。
		nextStart := *(*uint64)(unsafe.Pointer(&out[0]))
		cont := true
		if returned > 8 {
			cont, err = cb(nextStart, out[8:returned])
			if err != nil {
				return err
			}
		}
		if !cont || nextStart == 0 {
			return nil
		}
		in.StartFileReferenceNumber = nextStart
	}
}

// CreateJournal 在卷上创建 USN Journal（默认 32MB / 4MB 增量，SDD §4.2.6）。
func (v *Volume) CreateJournal(maximumSize, allocationDelta uint64) error {
	if maximumSize == 0 {
		maximumSize = 32 << 20
	}
	if allocationDelta == 0 {
		allocationDelta = 4 << 20
	}
	in := createUsnJournalData{MaximumSize: maximumSize, AllocationDelta: allocationDelta}
	if _, err := v.deviceIoControl(FSCTL_CREATE_USN_JOURNAL, unsafe.Slice(
		(*byte)(unsafe.Pointer(&in)), unsafe.Sizeof(in)), nil); err != nil {
		return fmt.Errorf("winapi: CREATE_USN_JOURNAL 失败 (%s): %w", v.path, err)
	}
	return nil
}

// DeleteJournal 删除 journal（验收 ③ 人为截断；生产代码只在卸载同步盘时调用）。
func (v *Volume) DeleteJournal(journalID uint64) error {
	in := deleteUsnJournalData{UsnJournalID: journalID, DeleteFlags: USN_DELETE_FLAG_DELETE}
	if _, err := v.deviceIoControl(FSCTL_DELETE_USN_JOURNAL, unsafe.Slice(
		(*byte)(unsafe.Pointer(&in)), unsafe.Sizeof(in)), nil); err != nil {
		return fmt.Errorf("winapi: DELETE_USN_JOURNAL 失败 (%s): %w", v.path, err)
	}
	return nil
}

// EnsureJournal 打开/创建卷的 USN Journal，返回元数据。
//
// 这是 reader 的标准入口：NOT_ACTIVE 时先按 SDD 默认参数创建。
func (v *Volume) EnsureJournal() (JournalInfo, error) {
	info, err := v.QueryJournal()
	if err == nil {
		return info, nil
	}
	if !isErrno(err, windows.ERROR_JOURNAL_NOT_ACTIVE) {
		return JournalInfo{}, err
	}
	if err := v.CreateJournal(0, 0); err != nil {
		return JournalInfo{}, err
	}
	return v.QueryJournal()
}

// isErrno 判断 err 的底层 Errno（windows.Errno 直接比较）。
func isErrno(err error, want windows.Errno) bool {
	var e windows.Errno
	if ok := asErrno(err, &e); ok {
		return e == want
	}
	return false
}

// asErrno 用 errors.As 语义提取 Errno（避免循环依赖 errors 包名冲突，独立小函数）。
func asErrno(err error, out *windows.Errno) bool {
	for err != nil {
		if e, ok := err.(windows.Errno); ok {
			*out = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
