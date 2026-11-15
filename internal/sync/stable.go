package sync

// stable.go 实现 ④ 写入完成判定（SDD §4.2.4）。
//
// 双条件，必须都满足：
//   条件 A：大小静默 —— 间隔 SampleGap（默认 500ms）两次采样 size 相同且 mtime 相同；
//   条件 B：无独占写句柄 —— 能以 GENERIC_READ + FILE_SHARE_READ|WRITE|DELETE 打开；
//          打不开且错误为 ERROR_SHARING_VIOLATION → 有人正在写（或独占持有）。
//
// 采样用属性读取（Windows：CreateFile(FILE_READ_ATTRIBUTES)+GetFileInformationByHandle，
// O(1) 不读内容；FILE_READ_ATTRIBUTES 不受共享模式限制，独占句柄也能取到 size/mtime）。
//
// 最多重试 MaxProbe 次（累计 3s）；仍不稳定 → 30s 后再试；连续 10 分钟不稳定 →
// 按当前属性产出（下游标 pending_upload）。对被 FILE_SHARE_NONE 独占打开的文件
// （SQLite .db、Outlook .pst）→ copy_on_upload：上传前先拷贝到临时文件再读。
//
// 平台分文件：probeFileAttributes / probeShareOpen / copyOnUpload 在
// stable_windows.go 与 stable_other.go。

import (
	"time"
)

// SDD §4.2.4 的默认参数。
const (
	// DefaultSampleGap 是双采样间隔（500ms）。
	DefaultSampleGap = 500 * time.Millisecond
	// DefaultMaxProbe 是最大探测次数（累计 3s）。
	DefaultMaxProbe = 6
	// UnstableRetryAfter 是探测耗尽后的重试等待（30s）。
	UnstableRetryAfter = 30 * time.Second
)

// 稳定判定失败原因（intake 据此走 copy_on_upload / 延后）。
const (
	reasonUnchanged        = "unchanged"         // size/mtime 仍在变
	reasonSharingViolation = "sharing_violation" // 独占写句柄
)

// StableOptions 是稳定判定参数（零值字段取 SDD 默认）。
type StableOptions struct {
	// SampleGap 覆盖双采样间隔（<=0 用默认 500ms）。
	SampleGap time.Duration
	// MaxProbe 覆盖最大探测次数（<=0 用默认 6）。
	MaxProbe int
	// Prober 覆盖默认平台探测实现（测试注入假探测器）。
	Prober Prober
	// Now 可注入时钟。
	Now func() time.Time
}

// SampleResult 是单次文件采样的结果。
type SampleResult struct {
	// Exists 表示文件仍存在（false → 该变更作废，等下一条事件）。
	Exists bool
	// Size/Mtime 是文件属性（存在时有效；属性探测不受共享模式限制）。
	Size  int64
	Mtime int64
	// Openable 是条件 B：能否以全共享方式打开（false 且 SharingViolation → 有人在写）。
	Openable bool
	// SharingViolation 表示共享冲突（独占句柄/正在写入）。
	SharingViolation bool
}

// Prober 是文件探测接口（平台实现；测试注入假实现避免真实 I/O）。
type Prober interface {
	// Sample 采样一次文件属性与句柄可开性。
	Sample(absPath string) SampleResult
}

// Stabilizer 是 ④ 写入完成判定器。
type Stabilizer struct {
	opts StableOptions
}

// NewStabilizer 构造判定器（含默认平台探测器）。
func NewStabilizer(opts StableOptions, now func() time.Time) *Stabilizer {
	if opts.Now == nil {
		opts.Now = now
	}
	if opts.SampleGap <= 0 {
		opts.SampleGap = DefaultSampleGap
	}
	if opts.MaxProbe <= 0 {
		opts.MaxProbe = DefaultMaxProbe
	}
	if opts.Prober == nil {
		opts.Prober = defaultProber{}
	}
	return &Stabilizer{opts: opts}
}

// Sample 采样一次（透传平台实现；稳定流程由 intake 驱动两次采样）。
func (st *Stabilizer) Sample(absPath string) SampleResult { return st.opts.Prober.Sample(absPath) }

// Stable 判定两次采样之间是否稳定（SDD §4.2.4 双条件）。
//
// 返回 (stable, reason)：reason 仅在 stable=false 时有意义
// （reasonUnchanged = 内容仍在变；reasonSharingViolation = 独占句柄）。
func (st *Stabilizer) Stable(prev, cur SampleResult) (bool, string) {
	// 条件 B：独占写句柄（优先级高于 A：即使 size 静默，也说明写入方还在持有）。
	if cur.SharingViolation {
		return false, reasonSharingViolation
	}
	// 条件 A：大小静默（size 与 mtime 均相同）。
	if prev.Size != cur.Size || prev.Mtime != cur.Mtime {
		return false, reasonUnchanged
	}
	return true, ""
}
