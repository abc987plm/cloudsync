// statecalc.go：11 态状态计算（T-13，FR-71 / SDD §9.1）。
//
// Compute 是**纯函数**：入参全值类型、不做任何 IO / 时钟 / 随机访问，
// 相同输入必得相同输出（NFR-52 / T-13 验收②）。判定顺序严格按
// SRS §7.1 的状态优先级链（多态共存取最高）：
//
//	failed > conflict > downloading > uploading > pending_download >
//	pending_upload > pending_delete > ignored > synced > cloud_only > local_only
//
// 状态语义全部复用 T-02 的 model/state.go（11 态枚举、转换表、优先级），
// 本文件禁止重定义任何状态常量。
//
// 方向与删除策略的语义来自 SDD §9.2 决策矩阵：
//   - down_only 本地删除/新增 → 不传播，条目标 local_only；
//   - up_only 云端删除 → 本地保留，条目标 local_only；
//   - up_only 云端修改 → 仅更新索引，条目标 cloud_only；
//   - no_delete → 删除不传播，被删侧保留原状（本地删除→cloud_only；云端删除→local_only）；
//   - 首同步双端非空且指纹不同 → 冲突判定（SDD §18-Q11，不静默覆盖）。
package sync

import (
	"github.com/cloudsync/drive/internal/model"
)

// 理由码（StateResult.Reason）：人类可读、可断言、可进审计日志。
// 命名约定 <判定段>_<条件>。
const (
	reasonFailedSubState       = "failed_task_sub_state"
	reasonFailedLastError      = "failed_last_error"
	reasonConflictOpen         = "conflict_open"
	reasonRunningDownload      = "running_download"
	reasonRunningUpload        = "running_upload"
	reasonQueuedDownload       = "queued_download"
	reasonQueuedUpload         = "queued_upload"
	reasonExcluded             = "excluded"
	reasonExcludedQueuedCancel = "excluded_task_cancelled"   // FR-71：排除 + 待任务 → 忽略并取消任务
	reasonDeleteLocalGone      = "delete_local_gone"         // 本地已删 → 待传播删除
	reasonDeleteCloudGone      = "delete_cloud_gone"         // 云端已删 → 待删除本地
	reasonKeepLocal            = "keep_local"                // 删除不传播 / 方向禁止 → 保留本地
	reasonCloudOnlyUpOnly      = "cloud_only_up_only"        // up_only：云端变更仅更新索引
	reasonEvictedPlaceholder   = "evicted_placeholder"       // 已同步占位（缓存释放后）
	reasonFingerprintEqual     = "fingerprints_equal"        // 双端指纹一致 → synced
	reasonLocalChanged         = "local_changed"             // 仅本地变 → 待上传
	reasonCloudChanged         = "cloud_changed"             // 仅云端变 → 待下载
	reasonBothChangedConflict  = "both_changed_conflict"     // 双端均变且指纹不同 → 冲突
	reasonNoBaseConflict       = "no_base_conflict"          // 首同步双端非空且不同 → 冲突（Q11）
	reasonFirstSyncUpload      = "first_sync_upload"         // 首同步仅本地 → 待上传
	reasonFirstSyncDownload    = "first_sync_download"       // 首同步仅云端 → 待下载
	reasonPlaceholderFirstSync = "placeholder_first_sync"    // 占位引擎启用：首同步仅云端 → 建占位（T-19）
	reasonBothGone             = "both_gone_tombstone"       // 双端均已删除（墓碑）
	reasonDeleteVsModify       = "delete_vs_modify_conflict" // 一端删一端改 → 冲突（SDD §9.5，绝不静默覆盖）
)

// StateInput 是 Compute 的全部输入（SDD §9.1 签名 + TaskKind 偏差字段）。
//
// 偏差说明：SDD 原签名只有 Task（TransferSubState），但 queued/running
// 无法凭 shape 区分上传与下载（LocalExists 对占位/排队场景是模糊的），
// 因此补 TaskKind 由 engine 在提交/观测任务时填入。
// 所有字段均为值类型，保证 Compute 可做快照比较。
type StateInput struct {
	Direction    model.Direction    // 同步盘方向
	DeletePolicy model.DeletePolicy // 删除传播策略

	LocalExists bool // 本地存在真实内容（占位文件 = false）
	CloudExists bool // 云端索引存在该条目

	MtimeLocal int64  // 本地修改时间（Unix ms；不存在为 0）
	MtimeCloud int64  // 云端修改时间（Unix ms）
	SizeLocal  int64  // 本地大小（字节）
	SizeCloud  int64  // 云端大小（字节）
	HashLocal  string // 本地内容指纹（可为空：未哈希时走 mtime 兜底）
	HashCloud  string // 云端内容指纹

	Base model.BaseVersion // 同步基线（最后一次双端一致）

	Task     model.TransferSubState // 条目挂着的传输子状态（idle=无活动）
	TaskKind model.TransferKind     // 偏差字段：该传输活动的类型（见上）

	CacheState model.CacheState // 缓存状态（uncached = 占位）

	ExcludedBy   string // 命中的排除规则名（空 = 未命中）
	ConflictOpen bool   // 是否有未解决的冲突记录
	LastError    string // 最近一次失败的错误码（空 = 无）

	// PlaceholderFirstSync 是 T-19 占位引擎偏差字段：占位引擎（L1 稀疏 / 原生
	// CfAPI）启用时，首同步"仅云端"文件不排队下载（省流量），落 cloud_only
	// 交对账钩子建本地占位；关闭时保持 M2 语义（pending_download）。
	PlaceholderFirstSync bool
}

// StateResult 是 Compute 的输出：状态 + 理由码。
type StateResult struct {
	State  model.SyncState
	Reason string
}

// Compute 是状态计算的唯一入口（FR-71「确定性函数」，禁止客户端自行拼状态）。
//
// 判定顺序 = SRS §7.1 优先级链，逐段短路；每段对应链上的一档。
// 约束：不读时钟、不做 IO、不用随机——全部信息来自入参。
func Compute(in StateInput) StateResult {
	// ---- 1. failed（链首）----
	// 任务重试耗尽（SubFailed）或显式携带错误 → failed。
	if in.Task == model.SubFailed {
		return StateResult{model.StateFailed, reasonFailedSubState}
	}
	if in.LastError != "" {
		return StateResult{model.StateFailed, reasonFailedLastError}
	}

	// ---- 2. conflict ----
	if in.ConflictOpen {
		return StateResult{model.StateConflict, reasonConflictOpen}
	}

	// ---- 3/4. downloading / uploading（传输执行中）----
	if in.Task == model.SubRunning {
		if in.TaskKind == model.TransferDownload {
			return StateResult{model.StateDownloading, reasonRunningDownload}
		}
		return StateResult{model.StateUploading, reasonRunningUpload}
	}

	// ---- 5/6. pending_download / pending_upload（排队）----
	// FR-71 例外：文件既被排除又有待上传/下载任务 → 以「已忽略」为准并取消任务。
	// 任务取消由 engine 落实；此处对"排除 + 排队"直接落到 ignored 段
	// （running 仍按链优先展示，因为取消是异步动作，执行中先如实呈现）。
	excluded := in.ExcludedBy != ""
	if in.Task == model.SubQueued && !excluded {
		if in.TaskKind == model.TransferDownload {
			return StateResult{model.StatePendingDownload, reasonQueuedDownload}
		}
		return StateResult{model.StatePendingUpload, reasonQueuedUpload}
	}

	// ---- 7. pending_delete ----
	// 删除场景（一侧已消失、另一侧仍在且有基线）需要先于 ignored 判定：
	// 排除规则命中一个"待删除"条目时，链上 pending_delete > ignored。
	if res, hit := computeDeleteScenario(in); hit {
		return res
	}

	// ---- 8. ignored ----
	if excluded {
		return StateResult{model.StateIgnored, reasonExcluded}
	}
	// FR-71 例外落点：排除 + 排队任务 → ignored（任务将被取消）。
	if in.Task == model.SubQueued {
		return StateResult{model.StateIgnored, reasonExcludedQueuedCancel}
	}

	// ---- 9~11. 指纹比较（synced / cloud_only / local_only / 待传输 / 冲突）----
	return computeFingerprint(in)
}

// computeDeleteScenario 判定"删除传播"场景（SDD §9.2 删除三行 + FR-33 策略）。
//
// 前提：Base 非空（曾同步过）且恰好一侧存在。占位文件（CacheUncached）
// 视为"本地内容已释放"而非删除 → 不进删除场景（回 TR_Evicted 语义）。
// 返回 (结果, 是否命中)。
func computeDeleteScenario(in StateInput) (StateResult, bool) {
	if in.Base.IsZero() || in.CacheState == model.CacheUncached {
		return StateResult{}, false
	}

	localGone := !in.LocalExists && in.CloudExists
	cloudGone := in.LocalExists && !in.CloudExists
	if !localGone && !cloudGone {
		// 双侧都在或双侧都无：双侧无 = 墓碑（一致地没了）；双侧在有基线走指纹比较。
		if !in.LocalExists && !in.CloudExists {
			return StateResult{model.StateSynced, reasonBothGone}, true
		}
		return StateResult{}, false
	}

	// 一端删除 + 一端修改 → 冲突（SDD §9.5 判定表最后一行：策略 keep_both
	// 时保留两者，绝不删任何一方——把幸存侧的修改静默删掉就是数据丢失，
	// 验收①的"无静默覆盖"红线）。幸存侧是否被改过以基线为参照。
	if localGone && cloudChangedSinceBase(in) {
		return StateResult{model.StateConflict, reasonDeleteVsModify}, true
	}
	if cloudGone && localChangedSinceBase(in) {
		return StateResult{model.StateConflict, reasonDeleteVsModify}, true
	}

	switch {
	case localGone:
		// 本地已删：down_only 不传播（§9.2）；no_delete 不传播 → 云端保留 → cloud_only；
		// 其余（mirror/safe + 方向允许上传）→ 待删除（等策略裁决后传播到云端）。
		if !in.Direction.AllowsUpload() {
			return StateResult{model.StateLocalOnly, reasonKeepLocal}, true
		}
		if in.DeletePolicy == model.DeleteNever {
			return StateResult{model.StateCloudOnly, reasonKeepLocal}, true
		}
		return StateResult{model.StatePendingDelete, reasonDeleteLocalGone}, true

	default: // cloudGone
		// 云端已删：up_only 本地保留（§9.2）；no_delete 同样保留 → local_only；
		// 其余（mirror/safe + 方向允许下载传播本地删除）→ 待删除。
		// bidir/down_only 且允许传播：删除方向是"本地删除"，down_only 会不会矛盾？
		// 不矛盾——云端删除的传播动作在本地（删本地文件），与上传方向无关；
		// 但 up_only 的矩阵明确写"本地保留"，因此 up_only 单独短路。
		if in.Direction == model.DirUpOnly {
			return StateResult{model.StateLocalOnly, reasonKeepLocal}, true
		}
		if in.DeletePolicy == model.DeleteNever {
			return StateResult{model.StateLocalOnly, reasonKeepLocal}, true
		}
		return StateResult{model.StatePendingDelete, reasonDeleteCloudGone}, true
	}
}

// computeFingerprint 是无传输活动、无删除场景时的主判定：
// 双端指纹比较（SRS FR-71「本地变更 + 云端变更 + 基线」推导）。
func computeFingerprint(in StateInput) StateResult {
	hasBase := !in.Base.IsZero()

	switch {
	case !in.LocalExists && !in.CloudExists:
		// 双端都无且无基线：条目已被清干净 → 视为一致墓碑（engine 负责删行）。
		return StateResult{model.StateSynced, reasonBothGone}

	case in.LocalExists && !in.CloudExists:
		// 仅本地：首同步 / 云端从未见过。
		if in.Direction.AllowsUpload() {
			return StateResult{model.StatePendingUpload, reasonFirstSyncUpload}
		}
		// down_only：本地新增不上传，保持 local_only + UI 标注（§9.2）。
		return StateResult{model.StateLocalOnly, reasonKeepLocal}

	case !in.LocalExists && in.CloudExists:
		// 仅云端：首同步建占位下载 / up_only 仅更新索引 / 已同步但内容被淘汰。
		if hasBase && cacheUncached(in.CacheState) {
			// 有基线 + 占位：内容只是被淘汰，云端指纹仍等于基线 → cloud_only（FR-44）。
			return StateResult{model.StateCloudOnly, reasonEvictedPlaceholder}
		}
		if in.PlaceholderFirstSync && in.Direction.AllowsDownload() {
			// 占位引擎启用：首同步云端文件落占位（L1 稀疏 / 原生 CfAPI），
			// 不排队整文件下载（T-19 切换点表）。
			return StateResult{model.StateCloudOnly, reasonPlaceholderFirstSync}
		}
		if in.Direction.AllowsDownload() {
			return StateResult{model.StatePendingDownload, reasonFirstSyncDownload}
		}
		// up_only：云端新增仅更新索引，不下载（§9.2）。
		return StateResult{model.StateCloudOnly, reasonCloudOnlyUpOnly}
	}

	// 双端都有：
	if !hasBase {
		// 首同步双端非空（Q11）：指纹相同 → 一致；不同 → 冲突判定，不静默覆盖。
		if fingerprintsEqual(in) {
			return StateResult{model.StateSynced, reasonFingerprintEqual}
		}
		return StateResult{model.StateConflict, reasonNoBaseConflict}
	}

	localSameBase := matchesBase(in.HashLocal, in.MtimeLocal, in.Base.MtimeLocal, in.Base.Hash)
	cloudSameBase := matchesBase(in.HashCloud, in.MtimeCloud, in.Base.MtimeCloud, in.Base.Hash)

	switch {
	case localSameBase && cloudSameBase:
		// 双端都等于基线（或 mtime 偏离但内容一致）：内容一致即 synced，
		// 基线在下一次成功传输后刷新。
		return StateResult{model.StateSynced, reasonFingerprintEqual}

	case localSameBase && !cloudSameBase:
		// 仅云端变：允许下载 → 待下载；up_only → 仅更新索引 cloud_only（§9.2）。
		if in.Direction.AllowsDownload() {
			return StateResult{model.StatePendingDownload, reasonCloudChanged}
		}
		return StateResult{model.StateCloudOnly, reasonCloudOnlyUpOnly}

	case !localSameBase && cloudSameBase:
		// 仅本地变：允许上传 → 待上传；down_only → 保持 local_only（§9.2）。
		if in.Direction.AllowsUpload() {
			return StateResult{model.StatePendingUpload, reasonLocalChanged}
		}
		return StateResult{model.StateLocalOnly, reasonKeepLocal}

	default:
		// 双端都变了：指纹相同 → 内容一致 synced；不同 → 冲突（FR-35）。
		if fingerprintsEqual(in) {
			return StateResult{model.StateSynced, reasonFingerprintEqual}
		}
		return StateResult{model.StateConflict, reasonBothChangedConflict}
	}
}

// fingerprintsEqual 判断双端内容指纹是否一致。
//
// 规则：哈希双方都非空时以哈希为准（最强证据）；
// 否则退化为 size+mtime（相等即视为一致，容忍哈希缺失的场景）。
func fingerprintsEqual(in StateInput) bool {
	if in.HashLocal != "" && in.HashCloud != "" {
		return in.HashLocal == in.HashCloud
	}
	return in.SizeLocal == in.SizeCloud && in.MtimeLocal == in.MtimeCloud
}

// matchesBase 判断一侧当前指纹是否仍等于基线。
//
// 规则：哈希优先（当前哈希与基线哈希都非空时哈希判定）；
// 否则退化为 mtime 相等（SDD §9.1：本地未变 = mtime 等于 base）。
func matchesBase(hash string, mtime, baseMtime int64, baseHash string) bool {
	if hash != "" && baseHash != "" {
		return hash == baseHash
	}
	return mtime == baseMtime
}

// cacheUncached 判断缓存状态是否表示占位（无本地内容）。
func cacheUncached(cs model.CacheState) bool {
	return cs == model.CacheUncached
}

// cloudChangedSinceBase 判断云端当前内容是否已偏离基线（删除传播的冲突判定用）。
func cloudChangedSinceBase(in StateInput) bool {
	return !matchesBase(in.HashCloud, in.MtimeCloud, in.Base.MtimeCloud, in.Base.Hash)
}

// localChangedSinceBase 判断本地当前内容是否已偏离基线（删除传播的冲突判定用）。
func localChangedSinceBase(in StateInput) bool {
	return !matchesBase(in.HashLocal, in.MtimeLocal, in.Base.MtimeLocal, in.Base.Hash)
}
