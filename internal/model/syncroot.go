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

// MinDebounceMs / MaxDebounceMs 是去抖窗口的可配边界（SRS FR-33：200–5000ms）。
//
// 与 internal/sync 的 MinDebounceWindow / MaxDebounceWindow 同源同值，但**不能**
//
//	直接复用：model 是最底层包，反向依赖 sync 会形成环（sync 已 import model）。
//
// 一致性由 internal/model 的边界测试与 sync 包的常量对拍保证。
const (
	// MinDebounceMs 是去抖窗口下限（毫秒）。
	MinDebounceMs = 200
	// MaxDebounceMs 是去抖窗口上限（毫秒）。
	MaxDebounceMs = 5000
)

// SyncRootUpdate 是 PATCH /sync-roots/{id} 的请求体（openapi SyncRootUpdate）。
//
// 全部字段可选：nil 表示"本次不修改该字段"。**刻意不含** CloudRelPath /
//
//	LocalPath —— 改路径等于换绑（影响面、删除传播、占位文件全变），必须走
//
// 独立端点并复用创建期确认流，不能混进部分更新里悄悄改掉。
//
// 同样**刻意不含** state / pausedBy / errorCode / errorDetail / usn* 等运行时
//
//	状态：那些由 UpdateState / UpdateUSNCursor 负责，把配置更新与状态更新混在
//
// 一条 UPDATE 里，会让"改个排除规则"意外清掉错误信息（见 Update 的注释）。
type SyncRootUpdate struct {
	// Direction 同步方向（bidir|up_only|down_only）。
	Direction *Direction `json:"direction,omitempty"`
	// ConflictPolicy 冲突策略（keep_both|local_win|cloud_win|manual）。
	ConflictPolicy *ConflictPolicy `json:"conflictPolicy,omitempty"`
	// DeletePolicy 删除传播策略（mirror|safe|no_delete）。
	DeletePolicy *DeletePolicy `json:"deletePolicy,omitempty"`
	// ExcludeRules 排除规则原文（多行/分隔符语法由上层解析，存储层只存事实）。
	ExcludeRules *string `json:"excludeRules,omitempty"`
	// CacheLimit 缓存上限（字节；-1 表示不限）。
	CacheLimit *int64 `json:"cacheLimit,omitempty"`
	// AutoStart 是否随应用启动自动挂载。
	AutoStart *bool `json:"autoStart,omitempty"`
	// PollInterval 云端轮询周期（秒）。<=0 = 未设置（回落全局默认）。
	PollInterval *int `json:"pollInterval,omitempty"`
	// DebounceMs 本地变更去抖窗口（毫秒），必须落在 [MinDebounceMs, MaxDebounceMs]。
	DebounceMs *int `json:"debounceMs,omitempty"`
}

// IsEmpty 判断是否有任何一个字段被提供（空更新直接返回当前对象，不写库）。
func (u SyncRootUpdate) IsEmpty() bool {
	return u.Direction == nil &&
		u.ConflictPolicy == nil &&
		u.DeletePolicy == nil &&
		u.ExcludeRules == nil &&
		u.CacheLimit == nil &&
		u.AutoStart == nil &&
		u.PollInterval == nil &&
		u.DebounceMs == nil
}

// Validate 校验部分更新里的字段取值（nil 字段一律跳过）。
//
// 错误码语义：枚举非法 → CodeParamInvalid；数值越界 → CodeParamOutOfRange。
// API 层与存储层共用本方法，避免"创建拦得住、改完能绕过"（同一套规则只写一次）。
//
// 数值边界的两处**非对称**取舍（不是笔误）：
//
//   - pollInterval 允许 <=0：0/负数是"清空覆盖、回落全局默认"的既有语义
//
//     （见 SyncRoot.PollInterval 与 NormalizeIntervals）。但**区间外的正数**
//
//     （如 5、4000）一律报错而不是静默钳制——用户设 5 秒却得到 300 秒是隐性
//
//     契约违背（P0 十七轮踩过的坑），宁可 400 让用户知道边界。
//
//   - debounceMs 不接受 <=0：它没有"未设置回落"的语义出口（去抖窗口一旦为 0
//
//     就是每次都立即触发，与 200ms 下限的意图相反）。若把 0 当作"不修改"，
//
//     调用方无法表达也无法区分"我想设成 0"；若当作"回落 800"，则"传 0 变成
//
//     800"又是一次静默改写。所以这里直接报错，要求调用方用 null/省略表达
//
//     "不改"——歧义留给协议层，语义留给存储层。
func (u SyncRootUpdate) Validate() error {
	if u.Direction != nil && !u.Direction.IsValid() {
		return E(CodeParamInvalid, "非法同步方向: %s", *u.Direction)
	}
	if u.ConflictPolicy != nil && !u.ConflictPolicy.IsValid() {
		return E(CodeParamInvalid, "非法冲突策略: %s", *u.ConflictPolicy)
	}
	if u.DeletePolicy != nil && !u.DeletePolicy.IsValid() {
		return E(CodeParamInvalid, "非法删除策略: %s", *u.DeletePolicy)
	}
	if u.PollInterval != nil {
		p := *u.PollInterval
		if p > 0 && (p < MinPollIntervalSec || p > MaxPollIntervalSec) {
			return E(CodeParamOutOfRange,
				"轮询周期 %d 秒超出允许范围 %d~%d 秒（<=0 表示未设置，回落全局 %d 秒）",
				p, MinPollIntervalSec, MaxPollIntervalSec, DefaultPollIntervalSec)
		}
	}
	if u.DebounceMs != nil {
		d := *u.DebounceMs
		if d < MinDebounceMs || d > MaxDebounceMs {
			return E(CodeParamOutOfRange,
				"去抖窗口 %d 毫秒超出允许范围 %d~%d 毫秒（不修改请省略该字段）",
				d, MinDebounceMs, MaxDebounceMs)
		}
	}
	return nil
}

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
