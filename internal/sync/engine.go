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
	"path/filepath"
	stdsync "sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// TransferSubmitter 是传输任务提交口（生产实现为 *transport.Engine 的 Submit）。
type TransferSubmitter interface {
	// Submit 收纳任务并负责补齐 ID/State/CreatedAt/MaxAttempt（transport 契约）。
	Submit(ctx context.Context, t *model.TransferTask) error
}

// StateEngineOptions 是状态引擎的构造参数。
type StateEngineOptions struct {
	// Store 是索引库（状态落库 + 云端元数据 + 同步盘配置）。
	Store store.Store
	// Transfers 是传输任务提交口；nil 表示 dry-run（只算状态不提交任务，测试用）。
	Transfers TransferSubmitter
	// Now 可注入假时钟（Unix ms）；nil 用 time.Now。
	Now func() int64
	// Conflicts 是冲突服务（T-15）；nil = 不做冲突副本生成（dry-run/兼容测试）。
	// 配置后：recalc 以 conflicts 表的 open 态记录作为 ConflictOpen 输入；
	// Compute 判出 conflict 且无 open 记录时触发 Detect（副本生成/降级）。
	Conflicts *ConflictService
	// Logger 可注入日志；nil 用 slog.Default()。
	Logger *slog.Logger
}

// StateEngine 是 T-12 ChangeSet 的消费者（实现 ChangeSink）。
type StateEngine struct {
	opts StateEngineOptions
	mu   stdsync.Mutex

	// 统计计数（观测/测试断言用）。
	processed       int64 // 成功处理的变更数
	stateUpserts    int64 // 状态落库次数
	tasksSubmitted  int64 // 实际提交的传输任务数
	taskSkipped     int64 // 因已有活动而跳过的提交数
	computeFailures int64 // 组装输入/落库失败次数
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
		// 旧路径：文件已不在 → LocalExists=false。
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
func (e *StateEngine) recalc(ctx context.Context, root *model.SyncRoot, relPath string,
	localExists bool, size, mtime int64, hashLocal string) error {

	if relPath == "" {
		return nil // 根目录自身不进状态机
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
	// ConflictOpen 输入：conflicts 表里该路径是否有 open 记录（T-15）。
	// 有 open 记录时 Compute 短路到 conflict——防止冲突期间的后续事件
	//（如 keep_both 副本改名引发的原始路径删除事件）触发删除传播。
	conflictOpen := false
	if e.opts.Conflicts != nil {
		conflictOpen = e.opts.Conflicts.IsOpen(ctx, root.ID, relPath)
	}
	in.ConflictOpen = conflictOpen
	cloudRel := joinCloudPath(root.CloudRelPath, relPath)

	// ---- Compute（纯函数）----
	res := Compute(in)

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
		e.taskSkipped++
		return nil
	}

	var task *model.TransferTask
	switch res.State {
	case model.StatePendingUpload:
		if !root.Direction.AllowsUpload() {
			return nil
		}
		task = NewSyncTask(model.TransferUpload, root, relPath, cloudRel, node,
			localAbs(root.LocalPath, relPath), cloudRel, in.SizeLocal)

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
	return e.opts.Store.SyncStates().UpdateState(ctx, root.ID, relPath,
		res.State, model.SubQueued, "", "", e.opts.Now())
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

// joinCloudPath 把同步盘前缀与相对路径拼成云端路径（斜杠归一，根前缀为空时直接用 relPath）。
func joinCloudPath(prefix, relPath string) string {
	if prefix == "" || prefix == "/" {
		return relPath
	}
	if relPath == "" {
		// 根目录自身：不得产生尾部斜杠（"docs/" 会让 List 的前缀匹配
		// 变成 "docs//"，整树列空——T-16 预览/对账实测踩坑）。
		return prefix
	}
	return prefix + "/" + relPath
}

// localAbs 把相对路径转成本地绝对路径（Windows 下使用原生分隔符）。
func localAbs(rootLocal, relPath string) string {
	return filepath.Join(rootLocal, filepath.FromSlash(relPath))
}
