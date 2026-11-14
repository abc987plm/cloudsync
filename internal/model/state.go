// Package model 是领域模型层：全项目唯一的数据结构与枚举定义。
//
// 分层铁律（SDD §2）：model 不依赖任何内部包，只依赖标准库。
// 所有上层（store / driver / transport / sync / api）都可以依赖 model，
// 反之绝不允许——否则架构会腐化成环。
package model

// SyncState 是条目级的 11 态同步状态（SRS §7.1 / SDD §9.1）。
type SyncState string

// 11 态枚举。字符串值必须与 openapi.yaml 的 SyncStateEnum 逐字一致。
const (
	// StateCloudOnly 仅云端存在（本地无内容，可能有占位符）。
	StateCloudOnly SyncState = "cloud_only"
	// StatePendingDownload 待下载（已决定要回源，等传输槽位）。
	StatePendingDownload SyncState = "pending_download"
	// StateDownloading 正在下载。
	StateDownloading SyncState = "downloading"
	// StateSynced 双端一致。
	StateSynced SyncState = "synced"
	// StateLocalOnly 仅本地存在（尚未上传）。
	StateLocalOnly SyncState = "local_only"
	// StatePendingUpload 待上传。
	StatePendingUpload SyncState = "pending_upload"
	// StateUploading 正在上传。
	StateUploading SyncState = "uploading"
	// StateConflict 冲突待处理。
	StateConflict SyncState = "conflict"
	// StateFailed 失败（重试耗尽或不可重试）。
	StateFailed SyncState = "failed"
	// StateIgnored 已忽略（被排除规则命中或用户忽略）。
	StateIgnored SyncState = "ignored"
	// StatePendingDelete 待删除（等待删除策略裁决或用户确认）。
	StatePendingDelete SyncState = "pending_delete"
)

// StateUnset 是"尚未进入状态机"的初始值（对账前）。
//
// 它不属于 11 态，仅用于表示"条目刚被创建、状态还没算过"，
// 因此不出现在 AllStates() 与任何 API 枚举里。
const StateUnset SyncState = ""

// allStates 是 11 态的唯一全量列表（顺序 = 呈现优先级顺序的反序，便于阅读）。
var allStates = []SyncState{
	StateCloudOnly,
	StatePendingDownload,
	StateDownloading,
	StateSynced,
	StateLocalOnly,
	StatePendingUpload,
	StateUploading,
	StateConflict,
	StateFailed,
	StateIgnored,
	StatePendingDelete,
}

// AllStates 返回 11 态的副本（调用方可安全修改返回值）。
func AllStates() []SyncState {
	out := make([]SyncState, len(allStates))
	copy(out, allStates)
	return out
}

// IsValid 判断 s 是否属于 11 态之一（StateUnset 不算）。
func (s SyncState) IsValid() bool {
	_, ok := statePriority[s]
	return ok
}

// String 返回枚举的字符串值，便于日志与测试输出。
func (s SyncState) String() string { return string(s) }

// statePriority 是呈现优先级（SRS §7.1，数值越小越优先）。
var statePriority = map[SyncState]int{
	StateFailed:          0,
	StateConflict:        1,
	StateDownloading:     2,
	StateUploading:       3,
	StatePendingDownload: 4,
	StatePendingUpload:   5,
	StatePendingDelete:   6,
	StateIgnored:         7,
	StateSynced:          8,
	StateCloudOnly:       9,
	StateLocalOnly:       10,
}

// Priority 返回呈现优先级（数值越小越优先）；未知状态返回 99。
func (s SyncState) Priority() int {
	if p, ok := statePriority[s]; ok {
		return p
	}
	return 99
}

// terminalStates 是"已收敛"的终态集合。
//
// 语义界定：终态 = 该条目当前没有进行中的传输活动，状态只可能被
// 新的外部事件（本地/云端变更、用户动作）推动。
// 因此 pending_download / pending_upload / pending_delete / downloading /
// uploading 都不是终态；conflict 虽需人工介入但已停止自动流转，算终态。
var terminalStates = map[SyncState]struct{}{
	StateSynced:    {},
	StateCloudOnly: {},
	StateLocalOnly: {},
	StateConflict:  {},
	StateFailed:    {},
	StateIgnored:   {},
}

// IsTerminal 判断状态是否为终态（无进行中活动）。
func (s SyncState) IsTerminal() bool {
	_, ok := terminalStates[s]
	return ok
}

// IsActive 判断状态是否表示"传输正在跑"（UI 需要显示进度条）。
func (s SyncState) IsActive() bool {
	return s == StateDownloading || s == StateUploading
}

// IsPending 判断状态是否表示"已排队等槽位或等裁决"。
func (s SyncState) IsPending() bool {
	return s == StatePendingDownload || s == StatePendingUpload || s == StatePendingDelete
}

// Trigger 是驱动状态迁移的事件类型（SDD §9.1 转换表的 Trigger 列）。
type Trigger string

// 状态机触发器枚举。这些值同时用于审计日志的 trigger 字段。
const (
	// TrReconciled 首次/增量对账发现条目。
	TrReconciled Trigger = "reconciled"
	// TrLocalAccess 本地读命中未缓存条目。
	TrLocalAccess Trigger = "local_access"
	// TrPrefetch 预取命中。
	TrPrefetch Trigger = "prefetch"
	// TrCloudChanged 云端变更。
	TrCloudChanged Trigger = "cloud_changed"
	// TrLocalChanged 本地变更。
	TrLocalChanged Trigger = "local_changed"
	// TrCloudRemoved 云端删除。
	TrCloudRemoved Trigger = "cloud_removed"
	// TrAnySideDeleted 任一侧删除。
	TrAnySideDeleted Trigger = "any_side_deleted"
	// TrExcludeRuleHit 命中排除规则。
	TrExcludeRuleHit Trigger = "exclude_rule_hit"
	// TrAcquiredSlot 传输引擎分配到执行槽位。
	TrAcquiredSlot Trigger = "acquired_slot"
	// TrFingerprintDiff 双端指纹不同。
	TrFingerprintDiff Trigger = "fingerprint_diff"
	// TrDownloadOK 下载完成且校验通过。
	TrDownloadOK Trigger = "download_ok"
	// TrUploadOK 上传完成且云端确认。
	TrUploadOK Trigger = "upload_ok"
	// TrRetryExhausted 重试耗尽。
	TrRetryExhausted Trigger = "retry_exhausted"
	// TrRetry 可重试错误，重新排队。
	TrRetry Trigger = "retry"
	// TrUserCancel 用户取消。
	TrUserCancel Trigger = "user_cancel"
	// TrLocalStable 本地变更已稳定。
	TrLocalStable Trigger = "local_stable"
	// TrCloudChangedDuringUpload 上传期间云端被第三方改动。
	TrCloudChangedDuringUpload Trigger = "cloud_changed_during_upload"
	// TrSourceChanged 上传中源文件被修改。
	TrSourceChanged Trigger = "source_changed"
	// TrResolved 冲突已解决。
	TrResolved Trigger = "resolved"
	// TrIgnore 用户忽略。
	TrIgnore Trigger = "ignore"
	// TrManualRetry 用户手动重试。
	TrManualRetry Trigger = "manual_retry"
	// TrUnignore 取消忽略。
	TrUnignore Trigger = "unignore"
	// TrConfirmDelete 删除策略裁决为"仅更新索引"。
	TrConfirmDelete Trigger = "confirm_delete"
	// TrCancelDelete 取消删除（保留某一侧）。
	TrCancelDelete Trigger = "cancel_delete"
	// TrEvicted 缓存内容被释放。
	TrEvicted Trigger = "evicted"
	// TrSyncRootPaused 同步盘暂停：冻结迁移但保留当前状态。
	TrSyncRootPaused Trigger = "sync_root_paused"
)

// Transition 是转换表中的一条合法边。
type Transition struct {
	// From 是源状态（StateUnset 表示"由不存在进入状态机"）。
	From SyncState
	// To 是目标状态。
	To SyncState
	// Trigger 是触发该边的事件。
	Trigger Trigger
	// Guard 是人类可读的守卫/副作用说明（决策由 sync.Compute 负责，本表只声明语义）。
	Guard string
}

// transitions 是状态机的唯一真源（SDD §9.1 转换表逐行落地）。
//
// 业务代码禁止写 if/switch 判状态迁移，必须查本表。
var transitions = []Transition{
	// ---- 初始进入 ----
	{StateUnset, StateCloudOnly, TrReconciled, "首次对账发现云端条目，已创建占位符"},
	{StateUnset, StateLocalOnly, TrReconciled, "首次对账发现本地条目，方向允许上传"},

	// ---- cloud_only ----
	{StateCloudOnly, StatePendingDownload, TrLocalAccess, "缓存未命中"},
	{StateCloudOnly, StatePendingDownload, TrPrefetch, "缓存未命中"},
	{StateCloudOnly, StatePendingDownload, TrCloudChanged, "方向 ∈ {bidir, down_only}"},
	{StateCloudOnly, StatePendingDelete, TrCloudRemoved, "删除策略 ∈ {mirror, safe}；no_delete 则直接 ignored"},

	// ---- pending_download ----
	{StatePendingDownload, StateDownloading, TrAcquiredSlot, "传输引擎分配执行位"},
	{StatePendingDownload, StateConflict, TrFingerprintDiff, "双端均变且指纹不同"},

	// ---- downloading ----
	{StateDownloading, StateSynced, TrDownloadOK, "大小/哈希校验通过后写 base_*"},
	{StateDownloading, StateFailed, TrRetryExhausted, ""},
	{StateDownloading, StateCloudOnly, TrUserCancel, "清理 .part 临时文件"},
	{StateDownloading, StatePendingDownload, TrRetry, "可重试错误：retry_count++ 并设 next_retry_at"},

	// ---- synced ----
	{StateSynced, StatePendingUpload, TrLocalChanged, "非回环票据命中"},
	{StateSynced, StatePendingDownload, TrCloudChanged, "本地未变（mtime 等于 base）"},
	{StateSynced, StatePendingDelete, TrAnySideDeleted, ""},
	{StateSynced, StatePendingDelete, TrExcludeRuleHit, ""},
	{StateSynced, StateCloudOnly, TrEvicted, "仅释放本地内容（FR-44）"},

	// ---- local_only ----
	{StateLocalOnly, StatePendingUpload, TrLocalStable, "方向 ∈ {bidir, up_only}"},

	// ---- pending_upload ----
	{StatePendingUpload, StateUploading, TrAcquiredSlot, ""},

	// ---- uploading ----
	{StateUploading, StateSynced, TrUploadOK, "云端确认后写 base_*、version_seq++"},
	{StateUploading, StateConflict, TrCloudChangedDuringUpload, "提交前 If-Match 失败（云端已被第三方改）"},
	{StateUploading, StateFailed, TrRetryExhausted, ""},
	{StateUploading, StatePendingUpload, TrSourceChanged, "上传中源文件被改：中止并重传"},

	// ---- conflict ----
	{StateConflict, StateSynced, TrResolved, "冲突表状态 = resolved"},
	{StateConflict, StateIgnored, TrIgnore, ""},

	// ---- failed ----
	{StateFailed, StatePendingUpload, TrManualRetry, "retry_count 归零"},
	{StateFailed, StatePendingDownload, TrManualRetry, "retry_count 归零"},
	{StateFailed, StateIgnored, TrIgnore, ""},

	// ---- ignored ----
	{StateIgnored, StatePendingUpload, TrUnignore, "重新评估方向"},
	{StateIgnored, StatePendingDownload, TrUnignore, "重新评估方向"},

	// ---- pending_delete ----
	{StatePendingDelete, StateIgnored, TrConfirmDelete, "策略 = no_delete 或用户确认仅更新索引"},
	{StatePendingDelete, StateCloudOnly, TrCancelDelete, "策略 = 保留云端"},
	{StatePendingDelete, StateLocalOnly, TrCancelDelete, "策略 = 保留本地"},
}

// transitionIndex 是 (from,to) → 是否合法的 O(1) 索引，由 transitions 派生。
//
//nolint:gochecknoglobals // 包级只读索引，构造后不再修改
var transitionIndex = buildIndex()

// buildIndex 从 transitions 派生 (from,to) 索引，保证"表是唯一真源"。
func buildIndex() map[SyncState]map[SyncState]struct{} {
	idx := make(map[SyncState]map[SyncState]struct{}, len(allStates)+1)
	for _, tr := range transitions {
		if idx[tr.From] == nil {
			idx[tr.From] = make(map[SyncState]struct{}, 4)
		}
		idx[tr.From][tr.To] = struct{}{}
	}
	return idx
}

// CanTransition 判断 from → to 是否为合法迁移。
//
// 注意：SDD §9.1 的 "any → any (TR_SyncRootPaused)" 不是迁移，
// 而是"冻结"语义（状态保持不变），因此不出现在表里，也不影响本函数。
func CanTransition(from, to SyncState) bool {
	tos, ok := transitionIndex[from]
	if !ok {
		return false
	}
	_, ok = tos[to]
	return ok
}

// TransitionsFrom 返回从 s 出发的全部合法边（副本）。
func TransitionsFrom(s SyncState) []Transition {
	out := make([]Transition, 0, 4)
	for _, tr := range transitions {
		if tr.From == s {
			out = append(out, tr)
		}
	}
	return out
}

// AllTransitions 返回转换表全量副本（单测与文档生成使用）。
func AllTransitions() []Transition {
	out := make([]Transition, len(transitions))
	copy(out, transitions)
	return out
}

// TriggerOf 返回 from → to 的首个触发器；非法边返回空串。
func TriggerOf(from, to SyncState) Trigger {
	for _, tr := range transitions {
		if tr.From == from && tr.To == to {
			return tr.Trigger
		}
	}
	return ""
}
