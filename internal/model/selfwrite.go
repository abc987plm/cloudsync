package model

// SelfWriteKind 是回环抑制票据的类型（ADR-02 §4.2.2）。
//
// 四类自写路径都必须打票，漏一条就是线上事故（上传风暴）：
//   - hydrate：CfExecute(TRANSFER_DATA) 回源写盘 / WinFsp Write
//   - download：同步下载从缓存复制到同步盘目标位置
//   - evict：缓存淘汰脱水（CfUpdatePlaceholder Dehydrate 的 EA/属性变更）
//   - owner：云端改名/删除的本地补偿写
type SelfWriteKind string

// 票据类型枚举（值与 self_writes.kind 列一一对应）。
const (
	SelfWriteHydrate  SelfWriteKind = "hydrate"
	SelfWriteDownload SelfWriteKind = "download"
	SelfWriteEvict    SelfWriteKind = "evict"
	SelfWriteOwner    SelfWriteKind = "owner"
)

// IsValid 判断票据类型是否合法。
func (k SelfWriteKind) IsValid() bool {
	return k == SelfWriteHydrate || k == SelfWriteDownload ||
		k == SelfWriteEvict || k == SelfWriteOwner
}

// SelfWrite 是 self_writes 表的一行（ADR-02 回环抑制票据的持久化形态）。
//
// 为什么落盘：进程在 Begin 与 Close 之间崩溃时，重启后会读到自己的半截写入
// 事件；票据只存内存的话会被当成用户修改上传半文件。落盘后重启恢复为
// "该路径待重新校验"（不再自动抑制，交由 stat 与 DB 比对）。
type SelfWrite struct {
	// ID 是票据号（进程内自增；sqlite 自增主键回填）。
	ID uint64 `json:"id"`
	// VolumeID 是卷序列号。
	VolumeID uint64 `json:"-"`
	// FRN 是目标文件/目录的 FileReferenceNumber（写前 stat 一次拿到；0 = 未知）。
	FRN uint64 `json:"-"`
	// RelPath 是相对同步盘根路径（仅用于日志与兜底匹配）。
	RelPath string `json:"relPath"`
	// Kind 是票据类型。
	Kind SelfWriteKind `json:"kind"`
	// ExpectSize 是期望大小（-1 = 不校验）。
	ExpectSize int64 `json:"-"`
	// ExpectMtime 是期望修改时间（毫秒，-1 = 不校验；判定容差 ±2000ms）。
	ExpectMtime int64 `json:"-"`
	// FloorUSN 是 Begin 时刻的卷 NextUSN（窗口下界）。
	FloorUSN int64 `json:"-"`
	// SealUSN 是 Close 时刻的卷 NextUSN（窗口上界）；0 表示尚未封票。
	SealUSN int64 `json:"-"`
	// Deadline 是作废时刻（Unix 毫秒，默认 Begin+120s）。
	Deadline int64 `json:"-"`
	// CreatedAt 是创建时刻（Unix 毫秒）。
	CreatedAt int64 `json:"-"`
}
