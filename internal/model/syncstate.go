package model

// syncstate.go：条目级同步状态的支撑类型（T-13，SDD §9.1）。
//
// SyncState 枚举与转换表在 state.go（T-02 已落地，本文件不重复定义）；
// 这里补齐 StateInput 需要的三个模型：传输子状态、同步基线、sync_state 行。

// TransferSubState 是条目的传输子状态（sync_state.transfer_state 列）。
//
// 它与 transfer_tasks.state（任务级）是两个维度：条目级只关心
// "这个文件当前有没有挂着的传输活动"，用于 Compute 的优先级判定。
type TransferSubState string

// 传输子状态枚举（值与 sync_state.transfer_state 列的默认值/写入值一致）。
const (
	// SubIdle 无传输活动（默认）。
	SubIdle TransferSubState = "idle"
	// SubQueued 已入队等槽位。
	SubQueued TransferSubState = "queued"
	// SubRunning 执行中。
	SubRunning TransferSubState = "running"
	// SubDone 最近一次传输成功完成。
	SubDone TransferSubState = "done"
	// SubFailed 最近一次传输失败（重试耗尽）。
	SubFailed TransferSubState = "failed"
	// SubCanceled 最近一次传输被取消。
	SubCanceled TransferSubState = "canceled"
)

// IsValid 判断子状态是否合法。
func (t TransferSubState) IsValid() bool {
	switch t {
	case SubIdle, SubQueued, SubRunning, SubDone, SubFailed, SubCanceled:
		return true
	}
	return false
}

// IsActivity 判断该子状态是否表示有传输活动（排队/执行）。
func (t TransferSubState) IsActivity() bool {
	return t == SubQueued || t == SubRunning
}

// BaseVersion 是"最后一次双端一致"的基线快照（sync_state.base_* 四列）。
//
// Compute 用它判定"哪一侧变了"：本地指纹等于基线 → 云端变了；反之亦然；
// 双端都不等于基线 → 双端修改（冲突判定，SDD §9.1 的 TR_FingerprintDiff）。
type BaseVersion struct {
	// MtimeLocal 是上次一致时本地的修改时间（Unix ms）。
	MtimeLocal int64 `json:"mtimeLocal"`
	// MtimeCloud 是上次一致时云端的修改时间（Unix ms）。
	MtimeCloud int64 `json:"mtimeCloud"`
	// Hash 是上次一致时的内容指纹（算法由 nodes.hash_algo 记录；空 = 未跟踪）。
	Hash string `json:"hash,omitempty"`
	// CloudVersion 是云端的版本标识（etag/version；空 = 未跟踪）。
	CloudVersion string `json:"cloudVersion,omitempty"`
}

// IsZero 判断基线是否为空（从未同步过）。
func (b BaseVersion) IsZero() bool {
	return b.MtimeLocal == 0 && b.MtimeCloud == 0 && b.Hash == "" && b.CloudVersion == ""
}

// SyncStateRow 是 sync_state 表的行结构（SRS §7.2 全字段的持久化形态）。
type SyncStateRow struct {
	ID         int64  `json:"-"`
	SyncRootID string `json:"-"`
	NodeID     int64  `json:"-"`
	RelPath    string `json:"relPath"`
	IsDir      bool   `json:"isDir"`

	SyncState SyncState `json:"syncState"`
	// TransferState 是传输子状态（见 TransferSubState）。
	TransferState TransferSubState `json:"transferState"`
	// Progress 是当前传输进度（0-10000，万分比）。
	Progress    int64      `json:"progress"`
	CacheState  CacheState `json:"cacheState"`
	CachedBytes int64      `json:"cachedBytes"`

	// MtimeLocal/HashLocal 是本地侧最近一次采样的修改时间与指纹。
	MtimeLocal int64  `json:"mtimeLocal"`
	HashLocal  string `json:"hashLocal,omitempty"`

	// Base 是同步基线（base_mtime_local/base_mtime_cloud/base_hash/base_cloud_version）。
	Base BaseVersion `json:"-"`

	// VersionSeq 是本地版本序号（每次上传成功 +1）。
	VersionSeq int64 `json:"versionSeq,omitempty"`

	// ConflictGroup/ConflictCount24h 是冲突分组与 24h 冲突计数（SRS §7.1 补充规则）。
	ConflictGroup    string `json:"conflictGroup,omitempty"`
	ConflictCount24h int64  `json:"conflictCount24h,omitempty"`

	// ErrorCode/ErrorDetail 是最近一次失败的错误（failed 态的展示依据）。
	ErrorCode   string `json:"errorCode,omitempty"`
	ErrorDetail string `json:"errorDetail,omitempty"`

	// RetryCount 是当前重试计数。
	RetryCount int `json:"retryCount,omitempty"`
	// NextRetryAt 是下一次可重试时刻（Unix ms；0 = 无排期）。
	//
	// 只读字段：本行结构承载它供 `GET /sync-entries` 回显，写入由状态机
	// （next_retry_at 列）负责，Upsert/UpdateState 不覆盖它。
	NextRetryAt int64 `json:"nextRetryAt,omitempty"`
	// PinExpireAt 是缓存钉住到期时刻（0 = 未钉住，-1 = 永久钉住）。
	// 只读，来源是 `cache_entries.pin_expire_at` 的同名列（本表冗余列）。
	PinExpireAt int64 `json:"pinExpireAt,omitempty"`
	// ExcludedBy 是排除原因（被 exclude 规则/用户忽略命中时的标签）。
	ExcludedBy string `json:"-"`
	UpdatedAt  int64  `json:"-"`
}
