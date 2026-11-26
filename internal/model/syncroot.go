package model

// Direction 是同步盘的同步方向（SRS FR-32）。
type Direction string

// 同步方向枚举。
const (
	// DirBidir 双向同步。
	DirBidir Direction = "bidir"
	// DirUpOnly 仅上传。
	DirUpOnly Direction = "up_only"
	// DirDownOnly 仅下载。
	DirDownOnly Direction = "down_only"
)

// IsValid 判断方向是否合法。
func (d Direction) IsValid() bool {
	return d == DirBidir || d == DirUpOnly || d == DirDownOnly
}

// AllowsUpload 判断该方向下"本地→云端"是否允许。
func (d Direction) AllowsUpload() bool { return d == DirBidir || d == DirUpOnly }

// AllowsDownload 判断该方向下"云端→本地"是否允许。
func (d Direction) AllowsDownload() bool { return d == DirBidir || d == DirDownOnly }

// ConflictPolicy 是冲突处理策略（SRS FR-35）。
type ConflictPolicy string

// 冲突策略枚举。
const (
	// ConflictKeepBoth 保留两者（生成副本）。
	ConflictKeepBoth ConflictPolicy = "keep_both"
	// ConflictLocalWin 本地优先。
	ConflictLocalWin ConflictPolicy = "local_win"
	// ConflictCloudWin 云端优先。
	ConflictCloudWin ConflictPolicy = "cloud_win"
	// ConflictManual 人工处理（24h 内 3 次冲突后强制降级到本策略）。
	ConflictManual ConflictPolicy = "manual"
)

// IsValid 判断冲突策略是否合法。
func (p ConflictPolicy) IsValid() bool {
	return p == ConflictKeepBoth || p == ConflictLocalWin || p == ConflictCloudWin || p == ConflictManual
}

// DeletePolicy 是删除传播策略（SRS FR-33）。
type DeletePolicy string

// 删除策略枚举。
const (
	// DeleteMirror 镜像删除（一侧删则另一侧删）。
	DeleteMirror DeletePolicy = "mirror"
	// DeleteSafe 安全删除（删除前先移入回收站目录）。
	DeleteSafe DeletePolicy = "safe"
	// DeleteNever 不传播删除。
	DeleteNever DeletePolicy = "no_delete"
)

// IsValid 判断删除策略是否合法。
func (p DeletePolicy) IsValid() bool {
	return p == DeleteMirror || p == DeleteSafe || p == DeleteNever
}

// SyncRootState 是同步盘的运行状态（openapi SyncRoot.state）。
type SyncRootState string

// 同步盘状态枚举。
const (
	// SyncRootActive 运行中。
	SyncRootActive SyncRootState = "active"
	// SyncRootPaused 已暂停。
	SyncRootPausedState SyncRootState = "paused"
	// SyncRootReconciling 对账中。
	SyncRootReconciling SyncRootState = "reconciling"
	// SyncRootError 出错。
	SyncRootError SyncRootState = "error"
	// SyncRootDisabled 已停用。
	SyncRootDisabled SyncRootState = "disabled"
)

// PlaceholderEngine 是占位文件引擎（ADR-01）。
type PlaceholderEngine string

// 占位引擎枚举。
const (
	// EngineCFAPI 使用系统级云文件占位（首选）。
	EngineCFAPI PlaceholderEngine = "cfapi"
	// EngineWinFspJunction 目录联接 + WinFsp 虚拟卷（降级）。
	EngineWinFspJunction PlaceholderEngine = "winfsp_junction"
	// EngineHydrateOnOpen 打开时回源（最简单，兼容性最好）。
	EngineHydrateOnOpen PlaceholderEngine = "hydrate_on_open"
)

// PausedBy 表示暂停来源（openapi SyncRoot.pausedBy，评审 P0-03）。
type PausedBy string

// 暂停来源枚举。
const (
	// PausedByNone 未暂停。
	PausedByNone PausedBy = ""
	// PausedByUser 用户单独暂停。
	PausedByUser PausedBy = "user"
	// PausedByGlobal 被全局暂停。
	PausedByGlobal PausedBy = "global"
	// PausedByDriver 因驱动/协议问题被暂停（如 protocol_changed）。
	PausedByDriver PausedBy = "driver"
)

// SyncRoot 是 sync_roots 表的行结构 + API 视图。
type SyncRoot struct {
	ID              string            `json:"id"`
	AccountID       string            `json:"accountId"`
	CloudRelPath    string            `json:"cloudPath"`
	LocalPath       string            `json:"localPath"`
	LocalPathLower  string            `json:"-"`
	VolumeID        uint64            `json:"-"`
	RootFRN         uint64            `json:"-"`
	Direction       Direction         `json:"direction"`
	ConflictPolicy  ConflictPolicy    `json:"conflictPolicy"`
	DeletePolicy    DeletePolicy      `json:"deletePolicy"`
	ExcludeRules    string            `json:"excludeRules"`
	State           SyncRootState     `json:"state"`
	Engine          PlaceholderEngine `json:"engine"`
	PausedBy        PausedBy          `json:"pausedBy,omitempty"`
	CacheLimit      int64             `json:"cacheLimit"`
	PollInterval    int               `json:"pollInterval"`
	DebounceMs      int               `json:"debounceMs"`
	AutoStart       bool              `json:"autoStart"`
	USNJournalID    uint64            `json:"-"`
	USNCursor       int64             `json:"-"`
	USNCursorAt     int64             `json:"-"`
	LastReconcileAt int64             `json:"lastReconcileAt"`
	LastSyncAt      int64             `json:"lastSyncAt"`
	ErrorCode       string            `json:"errorCode,omitempty"`
	ErrorDetail     string            `json:"errorDetail,omitempty"`
	CreatedAt       int64             `json:"-"`
	UpdatedAt       int64             `json:"-"`
}

// 同步盘的默认参数（DDL 默认值同源，禁止各处散落字面量）。
const (
	// DefaultPollIntervalSec 是云端轮询默认周期（秒）：未设置（0/负数）时的回落值。
	DefaultPollIntervalSec = 300
	// DefaultDebounceMs 是本地变更去抖窗口（毫秒）。
	DefaultDebounceMs = 800
	// MinPollIntervalSec / MaxPollIntervalSec 是轮询周期边界。
	//
	// 下限 10 秒（P0 十七轮从 60 下调，与 API 的 MinPollIntervalSec=10 对齐）：
	// 此前 API 接受 10~59 但 NormalizeIntervals 会把它钳成 300，等于"接口接受、
	// 落库偷偷改写"（用户设 30s 得到 5min 的隐性契约违背）。
	// 语义：**低于 10（含 0/负数）= 未设置**，回落 DefaultPollIntervalSec（300）；
	// 10~59 现在是合法值，原样保留。
	MinPollIntervalSec = 10
	MaxPollIntervalSec = 3600
)

// NormalizeIntervals 把轮询周期与去抖窗口钳制到合法区间。
func (r *SyncRoot) NormalizeIntervals() {
	if r.PollInterval < MinPollIntervalSec {
		r.PollInterval = DefaultPollIntervalSec
	}
	if r.PollInterval > MaxPollIntervalSec {
		r.PollInterval = MaxPollIntervalSec
	}
	if r.DebounceMs <= 0 {
		r.DebounceMs = DefaultDebounceMs
	}
}
