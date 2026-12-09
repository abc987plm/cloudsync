// engine.go：同步状态引擎（T-13，SDD §9 状态部分）。
//
// 职责边界（team-lead 派发口径）——只做四件事：
//
//		订阅 T-12 ChangeSink → 组装 StateInput → Compute（纯函数）→ 状态落库 → 触发动作
//
//	  - 状态落库走 store.SyncStateStore.UpdateState（状态面唯一入口，单写者）；
//	  - 触发动作 = pending_upload / pending_download 时向 transport.Engine 提交
//	    TransferTask（经 TransferSubmitter 接口，测试可 mock）；
//	  - 不做角标三态映射、不做对账扫描（T-14）、不做冲突副本生成（T-15）；
//	  - 幂等：条目已有活动（transfer_state ∈ {queued, running}）时不再重复提交任务。
//
// IO 边界：所有 stat / store 读取都发生在 engine（buildInput），Compute 保持纯函数。
package sync

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	stdsync "sync"
	"time"

	"github.com/cloudsync/drive/internal/fs/local"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// TransferSubmitter 是传输任务提交口（生产实现为 *transport.Engine 的 Submit）。
type TransferSubmitter interface {
	// Submit 收纳任务并负责补齐 ID/State/CreatedAt/MaxAttempt（transport 契约）。
	Submit(ctx context.Context, t *model.TransferTask) error
}

// ActiveKeySource 是提交器的可选扩展：回答"某账号哪些 FileKey 有活跃任务"
// （P0 十轮：陈旧 queued 行自愈的前置判断）。生产 *transport.Engine 实现；
// 测试 fake 不实现时按旧语义保守跳过（活动态一律视为仍在跑）。
type ActiveKeySource interface {
	ActiveFileKeys(ctx context.Context, accountID string) (map[string]bool, error)
}

// CloudMover 是云端改名的窄接口（生产注入 driver.Driver.Move 的适配层，
// 测试注入 fake）。重命名零流量的唯一通道：本地纯改名 + 云端未变 →
// 直接 Move 云端条目，不产生上传/下载任务（SRS"100 文件改名上传流量 < 2MB"）。
type CloudMover interface {
	// Move 把云端条目从 from 改名/移动到 to。
	Move(ctx context.Context, from, to model.CloudPath) error
}

// StateEngineOptions 是状态引擎的构造参数。
type StateEngineOptions struct {
	// Store 是索引库（状态落库 + 云端元数据 + 同步盘配置）。
	Store store.Store
	// Transfers 是传输任务提交口；nil 表示 dry-run（只算状态不提交任务，测试用）。
	Transfers TransferSubmitter
	// Now 可注入假时钟（Unix ms）；nil 用 time.Now。
	Now func() int64
	// InlineDownloadMaxFn 返回 L1 阈值预下载上限（字节；0 = 关闭）。
	// 由上层注入（读设置项 sync.l1.inline_download_max_mb），实时生效（P0 十三轮）。
	InlineDownloadMaxFn func() int64
	// IsPlaceholder 报告本地路径是否为"未下载的云端占位"（L1 稀疏 + OFFLINE）。
	// 占位的内容恒为 0，必须按"本地不存在"参与判定，否则会被 USN 当成本地新增
	// 上传、用空内容覆盖云端原件（第三十三轮数据丢失事故）。
	// nil → local.IsOffline（Windows 走 GetFileAttributesW，约 2µs）。
	IsPlaceholder func(absPath string) bool
	// Conflicts 是冲突服务（T-15）；nil = 不做冲突副本生成（dry-run/兼容测试）。
	// 配置后：recalc 以 conflicts 表的 open 态记录作为 ConflictOpen 输入；
	// Compute 判出 conflict 且无 open 记录时触发 Detect（副本生成/降级）。
	Conflicts *ConflictService
	// CloudMover 是云端改名口；nil = 重命名退化为「旧路径删除传播 +
	// 新路径上传」（内容重传，T-16 及更早版本的兜底行为）。
	CloudMover CloudMover
	// Logger 可注入日志；nil 用 slog.Default()。
	Logger *slog.Logger
}

// StateEngine 是 T-12 ChangeSet 的消费者（实现 ChangeSink）。
type StateEngine struct {
	opts StateEngineOptions
	mu   stdsync.Mutex

	// 排除规则匹配器的按 root 缓存（FR-38；rules 文本变更自动失效）。
	exMu    stdsync.Mutex
	exCache map[string]exCacheEntry

	// 活动任务 FileKey 缓存（P0 十轮：陈旧 queued 行自愈需要判断任务是否真在跑）。
	activeMu   stdsync.Mutex
	activeKeys map[string]activeKeysEntry

	// 统计计数（观测/测试断言用）。
	processed       int64 // 成功处理的变更数
	stateUpserts    int64 // 状态落库次数
	tasksSubmitted  int64 // 实际提交的传输任务数
	taskSkipped     int64 // 因已有活动而跳过的提交数
	computeFailures int64 // 组装输入/落库失败次数
}

// activeKeysEntry 是单账号"活动任务 FileKey 集合"的短 TTL 缓存项。
type activeKeysEntry struct {
	keys map[string]bool
	atMs int64
}

// exCacheEntry 是单 root 的排除匹配器缓存项。
type exCacheEntry struct {
	rules string
	m     *ExcludeMatcher
}

// NewStateEngine 构造状态引擎；Store 必填。
func NewStateEngine(opts StateEngineOptions) (*StateEngine, error) {
	if opts.Store == nil {
		return nil, errors.New("sync: StateEngine 需要 Store")
	}
	if opts.Now == nil {
		opts.Now = func() int64 { return time.Now().UnixMilli() }
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &StateEngine{opts: opts}, nil
}

// Stats 返回计数快照。
func (e *StateEngine) Stats() map[string]int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return map[string]int64{
		"processed":        e.processed,
		"state_upserts":    e.stateUpserts,
		"tasks_submitted":  e.tasksSubmitted,
		"tasks_skipped":    e.taskSkipped,
		"compute_failures": e.computeFailures,
	}
}

// Submit 实现 ChangeSink：逐条变更走 计算 → 落库 → 动作。
//
// 单条失败不中断整批（记 compute_failures 继续下一条），
// 因为状态计算是逐条独立的，一条坏数据不该拖垮整个批次。
func (e *StateEngine) Submit(ctx context.Context, cs ChangeSet) error {
	if len(cs.Changes) == 0 {
		return nil
	}
	root, err := e.opts.Store.SyncRoots().Get(ctx, cs.SyncRootID)
	if err != nil {
		return model.Wrap(model.CodeStoreNotFound, err, "同步盘不存在: %s", cs.SyncRootID)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	for i := range cs.Changes {
		ch := cs.Changes[i]
		if err := e.processOne(ctx, root, ch); err != nil {
			e.computeFailures++
			e.opts.Logger.Warn("sync.state_engine.process_failed",
				"root", cs.SyncRootID, "path", ch.RelPath, "kind", ch.Kind, "err", err)
		} else {
			e.processed++
		}
	}
	return nil
}

// processOne 处理单条稳定变更。
//
// rename 拆成两半：旧路径按"已消失"重算（删除传播/墓碑），新路径按 upsert 重算。
// subtree（事件风暴降级）只重算目录自身，子树明细由 T-14 对账兜底（范围说明）。
func (e *StateEngine) processOne(ctx context.Context, root *model.SyncRoot, ch StableChange) error {
	switch ch.Kind {
	case ChangeRename:
		// 纯改名 + 云端条目在 + 内容未变 → 云端 Move 零流量（SRS 改名验收）。
		// Move 不可用（无 CloudMover / 云端无旧条目 / 内容已变 / 失败）→
		// 拆分兜底：旧路径按"已消失"重算（删除传播/墓碑），新路径按 upsert 重算。
		if ch.FromRelPath != "" && e.tryCloudRename(ctx, root, ch) {
			return nil
		}
		if ch.FromRelPath != "" {
			if err := e.recalc(ctx, root, ch.FromRelPath, false, 0, 0, ""); err != nil {
				return err
			}
		}
		return e.recalc(ctx, root, ch.RelPath, true, ch.Size, ch.Mtime, "")

	case ChangeDelete:
		return e.recalc(ctx, root, ch.RelPath, false, 0, 0, "")

	case ChangeUpsert:
		return e.recalc(ctx, root, ch.RelPath, true, ch.Size, ch.Mtime, "")

	case ChangeSubtree, ChangeRecheck:
		// 目录级提示/重启复核：重算该路径本身（存在性以 stat 为准）。
		abs := filepath.Join(root.LocalPath, filepath.FromSlash(ch.RelPath))
		st, err := os.Stat(abs)
		if err != nil {
			return e.recalc(ctx, root, ch.RelPath, false, 0, 0, "")
		}
		mtime := st.ModTime().UnixMilli()
		size := int64(0)
		if !st.IsDir() {
			size = st.Size()
		}
		return e.recalc(ctx, root, ch.RelPath, true, size, mtime, "")

	default:
		return model.E(model.CodeParamInvalid, "未知的变更类型: "+string(ch.Kind))
	}
}

// recalc 是"组装输入 → Compute → 落库 → 动作"的单路径流水线。
//
// localExists/size/mtime 来自 T-12 的稳定采样（upsert）或删除语义（delete）；
// 云端侧从 nodes 表按 (account, cloudRelPath) 读取。
// isPlaceholder 判定本地路径是否为未下载的云端占位（注入优先，默认平台探测）。
func (e *StateEngine) isPlaceholder(absPath string) bool {
	if e.opts.IsPlaceholder != nil {
		return e.opts.IsPlaceholder(absPath)
	}
	return local.IsOffline(absPath)
}

func (e *StateEngine) recalc(ctx context.Context, root *model.SyncRoot, relPath string,
	localExists bool, size, mtime int64, hashLocal string) error {

	if relPath == "" {
		return nil // 根目录自身不进状态机
	}
	// 内置临时文件（*.part/*.tmp/~$*/.cloudsync-trash）：不落状态、不提交任务
	//（P0 十四轮：下载 .part 曾被 USN 引擎当普通上传，污染云端）。
	if IsBuiltinTempRel(relPath) {
		return nil
	}

	// ---- 占位识别（第三十三轮数据丢失事故）----
	// L1 稀疏占位（FILE_ATTRIBUTE_OFFLINE）的元数据在、内容不在本地：USN 只知道
	// "文件存在/被改过"，不区分占位与真实内容。若按 localExists=true 进 Compute，
	// 会被判成「本地新增/本地变更」→ 提交上传 → 用全零覆盖云端原件（实测事故：
	// 58MB 占位 14:42:17 创建、14:42:19 上传 done、云端原件被 0 覆写）。
	// 修法：按「本地不存在」处理，并置 PlaceholderFirstSync 让它落 cloud_only
	//（保持占位、不排队整文件下载），与对账路径 localExists := le != nil && !le.Offline
	// 同口径。用户真正改过的文件（Word 保存会清除 OFFLINE）不受影响，照常上传。
	placeholder := false
	if localExists {
		abs := filepath.Join(root.LocalPath, filepath.FromSlash(relPath))
		if e.isPlaceholder(abs) {
			placeholder = true
			localExists, size, mtime = false, 0, 0
		}
	}

	// ---- 组装 StateInput ----
	row, rowErr := e.opts.Store.SyncStates().Get(ctx, root.ID, relPath)
	if rowErr != nil && !errors.Is(rowErr, store.ErrNodeNotFound) {
		return model.Wrap(model.CodeStoreIO, rowErr, "读取状态行失败: %s", relPath)
	}
	var existing *model.SyncStateRow
	var errorCode, errorDetail string
	if rowErr == nil {
		existing = row
		errorCode = row.ErrorCode
		errorDetail = row.ErrorDetail
	}

	// ---- 组装 StateInput（与 reconcile 共用 apply.go 的唯一组装函数）----
	node, nodeErr := e.lookupCloudNode(ctx, root, relPath)
	if nodeErr != nil {
		return nodeErr
	}
	in := AssembleStateInput(existing, root.Direction, root.DeletePolicy,
		localExists, size, mtime, hashLocal, node)
	if placeholder {
		// 本地已存在占位（只是内容未下载）：与对账的 T-19 口径一致，落 cloud_only
		// 而不是 pending_download——避免 USN 每次重扫都重新排队整文件下载。
		// 若云端条目已消失，Compute 会走 local_only/删除分支，占位应被清掉，
		// 因此只在 cloudExists 时置位。
		in.PlaceholderFirstSync = in.CloudExists
	}
	// ConflictOpen 输入：conflicts 表里该路径是否有 open 记录（T-15）。
	// 有 open 记录时 Compute 短路到 conflict——防止冲突期间的后续事件
	//（如 keep_both 副本改名引发的原始路径删除事件）触发删除传播。
	conflictOpen := false
	if e.opts.Conflicts != nil {
		conflictOpen = e.opts.Conflicts.IsOpen(ctx, root.ID, relPath)
	}
	in.ConflictOpen = conflictOpen
	// 排除规则输入（FR-38）。
	in.ExcludedBy = e.excludedBy(root, relPath)
	cloudRel := joinCloudPath(root.CloudRelPath, relPath)

	// ---- Compute（纯函数）----
	res := Compute(in)

	// ---- L1 阈值预下载（P0 十三轮，与对账同口径）----
	// USN 实时路径同样适用：云端新文件/占位重扫时，≤ 阈值的直接排队完整下载，
	// 不做稀疏占位（双击即可打开）。永久失败（PERM_DENIED，如版权限制）不重试。
	if res.State == model.StateCloudOnly {
		permFailed := existing != nil && model.IsPermanentCloudReject(model.Code(existing.ErrorCode))
		// 云端永久拒绝（PERM_DENIED / PERM_COPYRIGHT_LIMITED 如版权限制）→ failed
		// 终态（P0 十四轮，与对账同口径；判定收在 model.IsPermanentCloudReject）。
		if permFailed {
			// 不可达说明：Compute(statecalc.go:107) 对 LastError!="" 一律判 failed，故本分支当前恒假；
			// 保留为口径防御，前置假设由 TestQA_V37_LastErrorDominatesCompute 锁定。
			res = StateResult{State: model.StateFailed}
		} else if e.opts.InlineDownloadMaxFn != nil {
			maxBytes := e.opts.InlineDownloadMaxFn()
			if maxBytes > 0 && in.SizeCloud <= maxBytes && root.Direction.AllowsDownload() {
				res = StateResult{State: model.StatePendingDownload}
				in.Task = model.SubIdle
			}
		}
	}

	// ---- 排除覆盖（FR-71）：排除条目不产生传输任务、不进冲突流程——
	// pending 与 conflict 档强制落 ignored（pending_delete 保持链上优先，
	// 删除裁决照常进行）。----
	if in.ExcludedBy != "" {
		switch res.State {
		case model.StatePendingUpload, model.StatePendingDownload, model.StateConflict:
			res = StateResult{State: model.StateIgnored, Reason: reasonExcluded}
		}
	}

	// ---- 状态落库（UpdateState 是状态面唯一入口）----
	now := e.opts.Now()
	if err := e.opts.Store.SyncStates().UpdateState(ctx, root.ID, relPath,
		res.State, in.Task, errorCode, errorDetail, now); err != nil {
		return err
	}
	e.stateUpserts++

	// ---- 冲突执行（T-15）：新检出的冲突触发副本生成/降级流程 ----
	// conflictOpen 已为真说明 Detect 跑过（幂等），不再重复执行。
	if res.State == model.StateConflict && !conflictOpen && e.opts.Conflicts != nil {
		if _, derr := e.opts.Conflicts.Detect(ctx, root, relPath, in); derr != nil {
			// Detect 失败不吞掉冲突状态：条目保持 conflict，后续事件重试。
			e.opts.Logger.Warn("sync.conflict.detect_failed", "path", relPath, "err", derr.Error())
		}
	}

	// ---- 触发动作：pending → 提交传输任务（幂等）----
	return e.maybeSubmit(ctx, root, relPath, res, existing, in, cloudRel, node)
}

// excludedBy 计算路径命中的排除规则（FR-38）。匹配器按 root 缓存，
// rules 文本变更自动失效；空规则/根路径零开销直通。
func (e *StateEngine) excludedBy(root *model.SyncRoot, rel string) string {
	if rel == "" || root.ExcludeRules == "" {
		return ""
	}
	e.exMu.Lock()
	defer e.exMu.Unlock()
	if e.exCache == nil {
		e.exCache = make(map[string]exCacheEntry, 4)
	}
	c, ok := e.exCache[root.ID]
	if !ok || c.rules != root.ExcludeRules {
		c = exCacheEntry{rules: root.ExcludeRules, m: NewExcludeMatcher(root.ExcludeRules)}
		e.exCache[root.ID] = c
	}
	return c.m.Match(rel)
}

// tryCloudRename 尝试把重命名落成云端 Move（零流量）。
//
// 前提全部满足才走本路径：配置了 CloudMover、云端索引存在旧路径条目、
// 内容未变（目录恒可；文件要求采样 size 与索引一致）。任一不满足返回
// false，调用方走"删旧 + 传新"拆分兜底。
//
// Move 成功后：nodes 行迁移到新路径，旧路径状态行落墓碑（synced），
// 新路径状态行落 synced 并携带基线（双端内容一致，无需传输）。
// 索引收尾失败只告警——云端已改名是事实，状态由下一轮对账收敛。
func (e *StateEngine) tryCloudRename(ctx context.Context, root *model.SyncRoot,
	ch StableChange) bool {

	if e.opts.CloudMover == nil {
		return false
	}
	from := joinCloudPath(root.CloudRelPath, ch.FromRelPath)
	to := joinCloudPath(root.CloudRelPath, ch.RelPath)
	node, err := e.opts.Store.Nodes().GetByPath(ctx, root.AccountID, from)
	if err != nil {
		return false // 云端无旧条目（含真故障走兜底，重算会重新暴露错误）
	}
	if !ch.IsDir && ch.Size >= 0 && node.Size != ch.Size {
		return false // 内容已变：改名+修改混合事件 → 拆分走上传
	}
	if err := e.opts.CloudMover.Move(ctx,
		model.CloudPath{Account: root.AccountID, RelPath: from},
		model.CloudPath{Account: root.AccountID, RelPath: to}); err != nil {
		e.opts.Logger.Warn("sync.engine.cloud_move_failed",
			"from", from, "to", to, "err", err.Error())
		return false
	}

	now := e.opts.Now()
	// nodes 行迁移：新路径已有残留行（CaseOnly 往返的罕见形态）先清掉。
	if stale, serr := e.opts.Store.Nodes().GetByPath(ctx, root.AccountID, to); serr == nil &&
		stale.ID != node.ID {
		_ = e.opts.Store.Nodes().DeleteByID(ctx, stale.ID)
	}
	node.RelPath = to
	node.Name = path.Base("/" + to)
	node.UpdatedAt = now
	if _, uerr := e.opts.Store.Nodes().Upsert(ctx, node); uerr != nil {
		e.opts.Logger.Warn("sync.engine.rename_node_upsert_failed", "to", to, "err", uerr.Error())
	}
	// 旧路径状态行 → 墓碑；新路径 → synced + 基线。
	if uerr := e.opts.Store.SyncStates().UpdateState(ctx, root.ID, ch.FromRelPath,
		model.StateSynced, model.SubIdle, "", "", now); uerr != nil {
		e.opts.Logger.Warn("sync.engine.rename_old_state_failed",
			"from", ch.FromRelPath, "err", uerr.Error())
	}
	cache := model.CacheUncached
	if !ch.IsDir {
		cache = model.CacheCached
	}
	row := &model.SyncStateRow{
		SyncRootID: root.ID, RelPath: ch.RelPath, IsDir: ch.IsDir,
		SyncState: model.StateSynced, TransferState: model.SubIdle,
		MtimeLocal: ch.Mtime, CacheState: cache,
		Base: model.BaseVersion{MtimeLocal: ch.Mtime, MtimeCloud: node.MtimeCloud,
			Hash: node.HashCloud},
		UpdatedAt: now,
	}
	if uerr := e.opts.Store.SyncStates().Upsert(ctx, row); uerr != nil {
		e.opts.Logger.Warn("sync.engine.rename_new_state_failed",
			"to", ch.RelPath, "err", uerr.Error())
	}
	return true
}

// lookupCloudNode 读取云端节点；不存在（含软删）返回 (nil, nil)，
// 真 IO 故障返回错误（上抛给调用方计数）。
func (e *StateEngine) lookupCloudNode(ctx context.Context, root *model.SyncRoot,
	relPath string) (*model.Node, error) {

	cloudRel := joinCloudPath(root.CloudRelPath, relPath)
	node, err := e.opts.Store.Nodes().GetByPath(ctx, root.AccountID, cloudRel)
	if err == nil {
		return node, nil
	}
	if model.CodeOf(err) == model.CodeStoreNotFound {
		// "不存在"类错误（含软删）→ 云端无此条目，不视为故障。
		return nil, nil
	}
	return nil, model.Wrap(model.CodeStoreIO, err, "读取云端节点失败: %s", cloudRel)
}

// maybeSubmit 在结果为 pending_upload / pending_download 时提交传输任务。
//
// 幂等规则：条目已有活动（queued/running）则跳过——任务由 transport 引擎
// 的完成回调推进状态，避免重复入队（FR-65 单飞语义的 engine 侧保障）。
func (e *StateEngine) maybeSubmit(ctx context.Context, root *model.SyncRoot, relPath string,
	res StateResult, existing *model.SyncStateRow, in StateInput, cloudRel string, node *model.Node) error {

	if e.opts.Transfers == nil {
		return nil // dry-run
	}
	if existing != nil && existing.TransferState.IsActivity() {
		fileKey := root.ID + ":" + relPath
		if e.hasActiveTask(ctx, root.AccountID, fileKey) {
			e.taskSkipped++
			return nil
		}
		// 陈旧活动态自愈（P0 十轮）：行标着 queued/running，但传输队列里没有
		// 对应任务（典型来源：一次 Submit/执行失败后终态未回写到同步行）。
		// 不修复的话该文件永远不再上传/下载。重置为 idle 后继续本轮提交。
		_ = e.opts.Store.SyncStates().UpdateState(ctx, root.ID, relPath,
			res.State, model.SubIdle, "", "", e.opts.Now())
	}

	var task *model.TransferTask
	localDir := false
	switch res.State {
	case model.StatePendingUpload:
		if !root.Direction.AllowsUpload() {
			return nil
		}
		src := localAbs(root.LocalPath, relPath)
		// 目录走建目录任务（P0 十六轮）：USN/复核路径此前把新建目录当文件上传，
		// 驱动只能回 PARAM_CLOUD_NOT_DIR，行落 failed——用户看到"本地新建文件夹
		// 同步失败"，实时通道比"不同步"更误导。对账侧走同口径（TransferMkdir）。
		if isLocalDir(src) {
			localDir = true
			task = NewSyncTask(model.TransferMkdir, root, relPath, cloudRel, node,
				src, cloudRel, 0)
			break
		}
		task = NewSyncTask(model.TransferUpload, root, relPath, cloudRel, node,
			src, cloudRel, in.SizeLocal)

	case model.StatePendingDownload:
		if !root.Direction.AllowsDownload() {
			return nil
		}
		task = NewSyncTask(model.TransferDownload, root, relPath, cloudRel, node,
			cloudRel, localAbs(root.LocalPath, relPath), in.SizeCloud)

	default:
		return nil
	}

	if err := e.opts.Transfers.Submit(ctx, task); err != nil {
		return model.Wrap(model.CodeSysInternal, err, "提交传输任务失败: %s", relPath)
	}
	e.tasksSubmitted++

	// 任务已入队 → 条目传输子状态推进为 queued（仍走状态面入口）。
	if err := e.opts.Store.SyncStates().UpdateState(ctx, root.ID, relPath,
		res.State, model.SubQueued, "", "", e.opts.Now()); err != nil {
		return err
	}
	if localDir && (existing == nil || !existing.IsDir) {
		// UpdateState 不写 is_dir 列：目录行需显式补标，否则 UI 把文件夹画成文件
		//（首建时行由 UpdateState 插入，is_dir 默认 false）。
		row := model.SyncStateRow{
			SyncRootID: root.ID, RelPath: relPath, IsDir: true,
			SyncState: res.State, TransferState: model.SubQueued,
			MtimeLocal: in.MtimeLocal, CacheState: model.CacheCached,
			UpdatedAt: e.opts.Now(),
		}
		if existing != nil {
			row = *existing
			row.IsDir = true
			row.TransferState = model.SubQueued
			row.SyncState = res.State
			row.UpdatedAt = e.opts.Now()
		}
		if uerr := e.opts.Store.SyncStates().Upsert(ctx, &row); uerr != nil {
			e.opts.Logger.Warn("sync.engine.dir_row_upsert_failed",
				"path", relPath, "err", uerr.Error())
		}
	}
	return nil
}

// isLocalDir 判断本地路径是否为目录（不存在/读不到 → false，按文件处理）。
func isLocalDir(abs string) bool {
	st, err := os.Stat(abs)
	return err == nil && st.IsDir()
}

// hasActiveTask 判断该 FileKey 是否有真正活跃（queued/running）的传输任务。
// 提交器未实现 ActiveKeySource（如测试 fake）→ 保守返回 true（旧语义：
// 活动态一律跳过）。生产提交器按队列实况回答，单账号结果缓存 2s。
func (e *StateEngine) hasActiveTask(ctx context.Context, accountID, fileKey string) bool {
	src, ok := e.opts.Transfers.(ActiveKeySource)
	if !ok {
		return true
	}
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	nowMs := e.opts.Now()
	if ent, hit := e.activeKeys[accountID]; hit && nowMs-ent.atMs < 2000 {
		return ent.keys[fileKey]
	}
	keys, err := src.ActiveFileKeys(ctx, accountID)
	if err != nil || keys == nil {
		return true // 查询失败按保守语义处理（宁可跳过，不可重复入队）
	}
	if e.activeKeys == nil {
		e.activeKeys = make(map[string]activeKeysEntry, 2)
	}
	e.activeKeys[accountID] = activeKeysEntry{keys: keys, atMs: nowMs}
	return keys[fileKey]
}

// inferTaskKind 在条目有排队/执行活动时推断活动类型：
// 本地存在 → 大概率在上传管线；否则在下载管线。仅用于 Compute 的
// running/queued 分档展示，真正的类型由 transport 回调在完成时校正。
func inferTaskKind(in StateInput, direction model.Direction) model.TransferKind {
	if in.LocalExists && direction.AllowsUpload() {
		return model.TransferUpload
	}
	return model.TransferDownload
}

// cloudMtime/Size/Hash 取云端侧字段；节点缺失时返回零值。
func cloudMtime(n *model.Node) int64 {
	if n == nil {
		return 0
	}
	return n.MtimeCloud
}

func cloudSize(n *model.Node) int64 {
	if n == nil {
		return 0
	}
	return n.Size
}

func cloudHash(n *model.Node) string {
	if n == nil {
		return ""
	}
	return n.HashCloud
}

// normalizeCloudPath 把云端路径归一（P1：Windows 反斜杠污染云端路径）。
//
// 为什么必须有这一处：云端路径的唯一分隔符是 model.PathSeparator（"/"），而
// 本地路径在 Windows 上由 filepath.Rel/Join 产出 "\"。两者一旦混进同一个
// 字符串，dst 就成了 "WorkFlow\Work\…/x.pdf"——Nodes().GetByPath 查不到、
// 云端也建不出这个"名字带反斜杠的目录"，于是首轮 LOST（CLOUD_NOT_FOUND）+
// 父目录重试，每轮对账重复排同一批任务（线上 58d18f0d 批 4 个任务的出处）。
//
// 调用边界：**只用于云端路径**（前缀 / 云内相对路径 / 任务的 dst）。本地路径
// 必须保留 Windows 原生分隔符（localAbs 的语义），绝不能拿本函数洗。
//
// 归一 = 反斜杠转 "/" + 折叠重复 "/"；空段与 "."/".." 仍交给
// model.ValidateCloudRelPath 拒绝，这里不做语义改写（不吞错）。
//
// **已知边界（不是无损变换）**：本函数不区分「分隔符」与「文件名的字面反斜杠」。
// 本产品的上传/建目录路径在写云端**之前**一律先归一，故不会产出名字含 `\` 的
// 条目；该形态只可能由网页端/其它客户端造出。跨平台（含 GOOS=linux 构建）同样
// 如此——原因不是平台限制（Linux 本地允许文件名含 `\`），而是归一发生的时机。
// 一旦云端已有该形态，归一后会与 "/" 版本同键，存在静默别名/互相覆盖的风险。
// 当前对账主逻辑不处理这一冲突（属设计决策，见 CONTRACT-DELTA #36 的已知边界），
// 后续应改为列举时落 conflict 或 excluded，而不是依赖本函数去猜。
func normalizeCloudPath(p string) string {
	if p == "" {
		return ""
	}
	if !strings.Contains(p, `\`) && !strings.Contains(p, "//") {
		return p
	}
	r := strings.ReplaceAll(p, `\`, model.PathSeparator)
	for strings.Contains(r, "//") {
		r = strings.ReplaceAll(r, "//", model.PathSeparator)
	}
	return r
}

// joinCloudPath 把同步盘前缀与相对路径拼成云端路径（斜杠归一，根前缀为空时直接用 relPath）。
//
// 归一放在这里而不是各调用点：本函数是「云内相对路径 → 云端路径」的唯一入口
// （reconcile/engine/conflict/delete/preview 共 20+ 处都经它），改一处即全局生效。
func joinCloudPath(prefix, relPath string) string {
	prefix = normalizeCloudPath(prefix)
	relPath = normalizeCloudPath(relPath)
	if prefix == "" || prefix == "/" {
		return relPath
	}
	if relPath == "" {
		// 根目录自身：不得产生尾部斜杠（"docs/" 会让 List 的前缀匹配
		// 变成 "docs//"，整树列空——T-16 预览/对账实测踩坑）。
		return prefix
	}
	// 前缀可能自带尾部 "/"、relPath 可能自带前导 "/"：拼完再折一次重复分隔符。
	return normalizeCloudPath(prefix + model.PathSeparator + relPath)
}

// localAbs 把相对路径转成本地绝对路径（Windows 下使用原生分隔符）。
func localAbs(rootLocal, relPath string) string {
	return filepath.Join(rootLocal, filepath.FromSlash(relPath))
}
