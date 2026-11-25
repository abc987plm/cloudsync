package model

import (
	"encoding/binary"
	"fmt"
)

// PlanMode 是分片方案的模式。
type PlanMode string

// 分片模式枚举。
const (
	// PlanSingleShot 整文件单发（不分片）。
	PlanSingleShot PlanMode = "single_shot"
	// PlanMultipart 分片上传。
	PlanMultipart PlanMode = "multipart"
)

// ChunkPlan 是一次上传的分片规划结果（SDD §4.3 决策 2）。
type ChunkPlan struct {
	// ChunkSize 是除末片外每片的字节数。
	ChunkSize int64 `json:"chunkSize"`
	// ChunkCount 是分片总数。
	ChunkCount int32 `json:"chunkCount"`
	// LastSize 是末片字节数。
	LastSize int64 `json:"lastSize"`
	// Mode 是单发还是分片。
	Mode PlanMode `json:"mode"`
}

// Plan 是 ChunkPlan 的别名，供驱动接口签名使用（SDD §5.1 的 `Plan` 参数）。
type Plan = ChunkPlan

// OffsetOf 返回第 partNo 片（0 基）在文件中的起始偏移。
func (p ChunkPlan) OffsetOf(partNo int32) int64 {
	if partNo <= 0 {
		return 0
	}
	return int64(partNo) * p.ChunkSize
}

// LengthOf 返回第 partNo 片（0 基）的字节数。
func (p ChunkPlan) LengthOf(partNo int32) int64 {
	if partNo < 0 || partNo >= p.ChunkCount {
		return 0
	}
	if partNo == p.ChunkCount-1 {
		return p.LastSize
	}
	return p.ChunkSize
}

// Covers 判断方案是否完整覆盖 size 字节。
func (p ChunkPlan) Covers(size int64) bool {
	if p.ChunkCount <= 0 {
		return size == 0
	}
	return int64(p.ChunkCount-1)*p.ChunkSize+p.LastSize >= size
}

// TransferKind 是传输任务类型（DDL transfer_tasks.kind）。
type TransferKind string

// 传输任务类型枚举。
const (
	// TransferUpload 上传。
	TransferUpload TransferKind = "upload"
	// TransferDownload 下载。
	TransferDownload TransferKind = "download"
	// TransferHydrate 按需回源（占位文件水合）。
	TransferHydrate TransferKind = "hydrate"
	// TransferPreload 预取。
	TransferPreload TransferKind = "preload"
	// TransferRelay 跨账号中转。
	TransferRelay TransferKind = "relay"
	// TransferMkdir 建云端目录（P0 十六轮：本地独有目录上传的基础能力）。
	TransferMkdir TransferKind = "mkdir"
)

// TransferState 是传输任务状态（DDL transfer_tasks.state，openapi TransferTask.state）。
type TransferState string

// 传输任务状态枚举。
const (
	// TransferQueued 排队中。
	TransferQueued TransferState = "queued"
	// TransferRunning 执行中。
	TransferRunning TransferState = "running"
	// TransferPaused 已暂停。
	TransferPaused TransferState = "paused"
	// TransferFailed 失败。
	TransferFailed TransferState = "failed"
	// TransferDone 完成。
	TransferDone TransferState = "done"
	// TransferCanceled 已取消。
	TransferCanceled TransferState = "canceled"
)

// 传输任务优先级（DDL 注释：0=user 10=sync 20=hydrate 30=preload）。
const (
	PriorityUser    = 0
	PrioritySync    = 10
	PriorityHydrate = 20
	PriorityPreload = 30
)

// Chunk 是分片明细（DDL transfer_chunks 的一行）。
type Chunk struct {
	TaskID    string `json:"taskId"`
	PartNo    int32  `json:"partNo"`
	Offset    int64  `json:"offset"`
	Length    int64  `json:"length"`
	ETag      string `json:"etag,omitempty"`
	State     string `json:"state"`
	Attempts  int    `json:"attempts"`
	UpdatedAt int64  `json:"updatedAt"`
}

// TransferTask 是 transfer_tasks 表的行结构。
type TransferTask struct {
	ID             string        `json:"id"`
	Kind           TransferKind  `json:"kind"`
	Priority       int           `json:"priority"`
	AccountID      string        `json:"-"`
	DriveID        string        `json:"-"`
	NodeID         *int64        `json:"-"`
	SyncRootID     *string       `json:"-"`
	SrcPath        string        `json:"src"`
	DstPath        string        `json:"dst"`
	FileKey        string        `json:"-"`
	Size           int64         `json:"size"`
	PlanJSON       string        `json:"-"`
	ChunkBitmap    []byte        `json:"-"`
	ChunkCount     int32         `json:"-"`
	ChunkSize      int64         `json:"-"`
	UploadedBytes  int64         `json:"uploadedBytes"`
	RemoteSession  string        `json:"-"`
	State          TransferState `json:"state"`
	Attempt        int           `json:"attempt"`
	MaxAttempt     int           `json:"maxAttempt"`
	NextRetryAt    *int64        `json:"-"`
	ErrorCode      string        `json:"errorCode,omitempty"`
	ErrorDetail    string        `json:"errorDetail,omitempty"`
	SrcFingerprint string        `json:"-"`
	BatchID        string        `json:"-"`
	CreatedAt      int64         `json:"createdAt"`
	StartedAt      int64         `json:"startedAt"`
	FinishedAt     int64         `json:"finishedAt"`
	UpdatedAt      int64         `json:"updatedAt"`
}

// UploadSessionData 是分片上传会话的持久化形态（断点续传用，DDL remote_session 列）。
type UploadSessionData struct {
	AccountID  string            `json:"accountId"`
	CloudPath  string            `json:"cloudPath"`
	Size       int64             `json:"size"`
	ChunkSize  int64             `json:"chunkSize"`
	ChunkCount int32             `json:"chunkCount"`
	UploadID   string            `json:"uploadId"`
	Parts      map[int32]string  `json:"parts,omitempty"`
	CreatedAt  int64             `json:"createdAt"`
	ExpiresAt  int64             `json:"expiresAt"`
	Extra      map[string]string `json:"extra,omitempty"`
}

// HashSet 是驱动可能用到的多算法哈希集合（秒传校验）。
type HashSet struct {
	SHA1      string `json:"sha1,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	MD5       string `json:"md5,omitempty"`
	SliceMD5  string `json:"sliceMd5,omitempty"`
	SliceSize int64  `json:"sliceSize,omitempty"`
}

// Bitmap 是分片完成位图（DDL chunk_bitmap）。
//
// 为什么用 []byte 而不是 map：transfer_tasks 每完成一个分片只更新位图，
// 一个 4096 片的文件只要 512 字节；按块落库时 SQLite 只需重写 1–2 个页（NFR-1B ≤200 IOPS）。
type Bitmap []byte

// NewBitmap 创建可容纳 n 个分片的位图。
func NewBitmap(n int32) Bitmap {
	if n <= 0 {
		return Bitmap{}
	}
	return make(Bitmap, (n+7)/8)
}

// Set 置位第 i 位；越界时静默忽略（调用方保证 i < ChunkCount）。
func (b Bitmap) Set(i int32) {
	if i < 0 {
		return
	}
	idx := i / 8
	if int(idx) >= len(b) {
		return
	}
	b[idx] |= 1 << uint(i%8)
}

// Clear 清位第 i 位。
func (b Bitmap) Clear(i int32) {
	if i < 0 {
		return
	}
	idx := i / 8
	if int(idx) >= len(b) {
		return
	}
	b[idx] &^= 1 << uint(i%8)
}

// IsSet 判断第 i 位是否置位。
func (b Bitmap) IsSet(i int32) bool {
	if i < 0 {
		return false
	}
	idx := i / 8
	if int(idx) >= len(b) {
		return false
	}
	return b[idx]&(1<<uint(i%8)) != 0
}

// Count 返回已置位数量。
func (b Bitmap) Count() int {
	n := 0
	for _, v := range b {
		for v != 0 {
			n += int(v & 1)
			v >>= 1
		}
	}
	return n
}

// AllSet 判断前 total 位是否全部置位。
func (b Bitmap) AllSet(total int32) bool {
	for i := int32(0); i < total; i++ {
		if !b.IsSet(i) {
			return false
		}
	}
	return true
}

// FirstClear 返回第一个未置位的分片号；全部完成时返回 -1。
func (b Bitmap) FirstClear(total int32) int32 {
	for i := int32(0); i < total; i++ {
		if !b.IsSet(i) {
			return i
		}
	}
	return -1
}

// EncodeBitmap 把位图序列化为带长度前缀的字节串（便于落 BLOB 后校验一致性）。
func EncodeBitmap(b Bitmap, chunks int32) []byte {
	out := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(out[:4], uint32(chunks))
	copy(out[4:], b)
	return out
}

// DecodeBitmap 反序列化位图；长度不足时返回错误（说明 BLOB 损坏）。
func DecodeBitmap(raw []byte) (Bitmap, int32, error) {
	if len(raw) < 4 {
		return nil, 0, fmt.Errorf("位图数据过短（%d 字节）", len(raw))
	}
	chunks := int32(binary.BigEndian.Uint32(raw[:4]))
	want := (chunks + 7) / 8
	body := raw[4:]
	if int(want) > len(body) {
		return nil, 0, fmt.Errorf("位图数据长度不足：需要 %d 字节，实际 %d", want, len(body))
	}
	return Bitmap(body[:want]), chunks, nil
}

// Fingerprint 生成续传校验指纹："size:head64k:tail64k:inode:mtime"（DDL src_fingerprint 列）。
//
// 用途：重启后判断"源文件是否还是同一个文件"，避免把 A 文件的后半段接在 B 文件上。
func Fingerprint(size int64, headHash, tailHash string, inode uint64, mtime int64) string {
	return fmt.Sprintf("%d:%s:%s:%d:%d", size, headHash, tailHash, inode, mtime)
}
