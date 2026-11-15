// delete.go：删除传播与批量确认（T-15，SDD §9.6 / SRS FR-36）。
//
// 三层结构：
//
//  1. 纯函数面（无 IO / 无时钟）：DecideDelete（三种删除策略 × 删除来源 ×
//     回收站能力的定义矩阵）与 NeedsBatchConfirm / PlanBatch（>50 文件或
//     >1GB 必触发二次确认，SRS FR-36 验收"51 个必触发确认"）；
//  2. 消费面：ProcessLocalDeletes 消费 T-12 renamemap 的 OpDelete 稳定输出
//     （ChangeDelete），ProcessPendingDeletes 消费 T-14 对账差异面
//     （sync_state.pending_delete 行）；
//  3. 执行面：云端删除（回收站优先，driver.DeleteOptions.Trash）与本地
//     回收站移动（.cloudsync-trash/{yyyy-MM-dd}/{rel} + WriteTicket 抑制）。
//
// 确认令牌是对影响面的确定性摘要：执行时重算计划比对 token——
// 影响面变化即 SYS_CONFIRM_STALE（评审 P0-04 语义，API 层 T-16 映射 403/409）。
package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/fs/local"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// ---- 批量确认阈值（SRS FR-36：单次 > 50 个文件 或 > 1GB 必须二次确认） ----

// BatchConfirmFiles 是文件数阈值（>50 触发；51 必触发，50 不触发）。
const BatchConfirmFiles = 50

// BatchConfirmBytes 是字节数阈值（>1GB 触发）。
const BatchConfirmBytes int64 = 1 << 30

// NeedsBatchConfirm 判定一次批量删除是否必须二次确认。
func NeedsBatchConfirm(files int64, bytes int64) bool {
	return files > BatchConfirmFiles || bytes > BatchConfirmBytes
}

// DeleteSource 标识删除的发起端。
type DeleteSource string

// 删除来源枚举。
const (
	// SourceLocal 本地删除（T-12 管线的 ChangeDelete / 用户删）。
	SourceLocal DeleteSource = "local"
	// SourceCloud 云端删除（T-14 对账 / 增量发现的差异面）。
	SourceCloud DeleteSource = "cloud"
)

// CloudDeleteAction 是云端侧动作。
type CloudDeleteAction string

// 云端动作枚举。
const (
	// CloudNone 云端不动。
	CloudNone CloudDeleteAction = "none"
	// CloudTrash 云端移入回收站（驱动支持时）。
	CloudTrash CloudDeleteAction = "trash"
	// CloudPermanent 云端永久删除（镜像模式 + 驱动无回收站的显式降级）。
	CloudPermanent CloudDeleteAction = "permanent"
)

// LocalDeleteAction 是本地侧动作。
type LocalDeleteAction string

// 本地动作枚举。
const (
	// LocalNone 本地不动。
	LocalNone LocalDeleteAction = "none"
	// LocalTrash 本地移入 .cloudsync-trash（保留 30 天）。
	LocalTrash LocalDeleteAction = "trash"
	// LocalRemove 本地直接删除（镜像模式语义，SRS："镜像"）。
	LocalRemove LocalDeleteAction = "remove"
)

// DeleteDecision 是删除策略判定矩阵的一格（SDD §9.6）。
type DeleteDecision struct {
	CloudAction CloudDeleteAction
	LocalAction LocalDeleteAction
	// PostState 是动作全部成功后条目的最终状态：
	//   - synced：双端均已消失（墓碑，索引行随 nodes 级联清理）；
	//   - ignored：仅更新索引（no_delete / safe 降级"不删云端"）。
	PostState model.SyncState
	// Warn 在策略与能力组合产生破坏性降级时给出提示文案
	//（mirror + 无回收站 → 永久删，SRS 要求策略说明显式警示）。
	Warn string
}

// DecideDelete 是删除策略定义矩阵的纯函数实现（SDD §9.6，验收④的判定面）。
//
//	策略       | 本地删                                    | 云端删
//	mirror     | 云端 Delete(trash)；无回收站 → 永久删+警示 | 本地直接删（"镜像"）
//	safe       | 云端移入回收站；不支持 → 仅本地标 ignored  | 本地移入回收站（30 天）
//	no_delete  | 只改索引 ignored，云端保留                 | 只改索引，本地保留
func DecideDelete(dp model.DeletePolicy, source DeleteSource, cloudTrash bool) DeleteDecision {
	switch dp {
	case model.DeleteMirror:
		if source == SourceLocal {
			if cloudTrash {
				return DeleteDecision{CloudAction: CloudTrash, LocalAction: LocalNone,
					PostState: model.StateSynced}
			}
			return DeleteDecision{CloudAction: CloudPermanent, LocalAction: LocalNone,
				PostState: model.StateSynced,
				Warn:      "驱动不支持回收站：镜像策略下云端版本将被永久删除"}
		}
		// 云端删 → 本地直接删（SRS："镜像"，不进回收站）。
		return DeleteDecision{CloudAction: CloudNone, LocalAction: LocalRemove,
			PostState: model.StateSynced}

	case model.DeleteSafe:
		if source == SourceLocal {
			if cloudTrash {
				return DeleteDecision{CloudAction: CloudTrash, LocalAction: LocalNone,
					PostState: model.StateSynced}
			}
			// 驱动无回收站 → 仅本地标 ignored，不删云端（SDD §9.6 原文）。
			return DeleteDecision{CloudAction: CloudNone, LocalAction: LocalNone,
				PostState: model.StateIgnored,
				Warn:      "驱动不支持回收站：安全模式下云端版本保留，条目标记已忽略"}
		}
		// 云端删 → 本地移入 .cloudsync-trash，保留 30 天。
		return DeleteDecision{CloudAction: CloudNone, LocalAction: LocalTrash,
			PostState: model.StateSynced}

	case model.DeleteNever:
		// 任一端删除只改索引，另一端保留。
		return DeleteDecision{CloudAction: CloudNone, LocalAction: LocalNone,
			PostState: model.StateIgnored}

	default:
		// 未知策略按最保守的 no_delete 处理（无静默删除）。
		return DeleteDecision{CloudAction: CloudNone, LocalAction: LocalNone,
			PostState: model.StateIgnored}
	}
}

// ---- 计划与确认 ----

// DeleteItem 是一条待传播的删除。
type DeleteItem struct {
	RelPath string
	Size    int64
	IsDir   bool
	Source  DeleteSource
}

// BatchImpact 是删除影响面（openapi ConfirmChallenge.impact 的数据面）。
type BatchImpact struct {
	Files  int64    `json:"files"`
	Bytes  int64    `json:"bytes"`
	Sample []string `json:"sample,omitempty"`
}

// impactSampleSize 是 ConfirmChallenge.impact.sample 的条数上限。
const impactSampleSize = 5

// BatchPlan 是一次批量删除的计划（判定接口，T-16 据此生成 ConfirmChallenge）。
type BatchPlan struct {
	RootID       string
	Items        []DeleteItem
	Impact       BatchImpact
	NeedsConfirm bool
	// ConfirmToken 是影响面的确定性摘要（sha256）：
	// 执行时重算比对——影响面已变化 → SYS_CONFIRM_STALE。
	ConfirmToken string
}

// PlanBatch 汇总删除项生成计划（纯函数；items 按 rel_path 排序保证 token 稳定）。
func PlanBatch(rootID string, items []DeleteItem) *BatchPlan {
	sorted := make([]DeleteItem, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RelPath < sorted[j].RelPath })

	p := &BatchPlan{RootID: rootID, Items: sorted}
	for _, it := range sorted {
		if !it.IsDir {
			p.Impact.Files++
			p.Impact.Bytes += it.Size
		}
	}
	for i := 0; i < len(sorted) && len(p.Impact.Sample) < impactSampleSize; i++ {
		if !sorted[i].IsDir {
			p.Impact.Sample = append(p.Impact.Sample, sorted[i].RelPath)
		}
	}
	p.NeedsConfirm = NeedsBatchConfirm(p.Impact.Files, p.Impact.Bytes)
	p.ConfirmToken = confirmTokenOf(p.RootID, p.Impact)
	return p
}

// confirmTokenOf 计算 token = sha256(rootID|files|bytes|sample...)（hex 前 32）。
func confirmTokenOf(rootID string, im BatchImpact) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|%d|", rootID, im.Files, im.Bytes)
	for _, s := range im.Sample {
		fmt.Fprintf(h, "%s,", s)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// ---- 执行面 ----

// CloudDeleter 是删除传播所需的云端窄接口（生产注入 driver 适配层）。
type CloudDeleter interface {
	// Delete 删除云端条目；trash=true 表示优先回收站（驱动不支持时实现方
	// 自行决定——调用方用 Options.CloudTrash 提前判定能力并改道）。
	Delete(ctx context.Context, p model.CloudPath, trash bool) error
}

// DeleteExecutorOptions 是删除传播执行器的构造参数。
type DeleteExecutorOptions struct {
	// Store 是索引库。
	Store store.Store
	// Cloud 是云端删除口；nil = dry-run（只算状态不执行云端/本地动作）。
	Cloud CloudDeleter
	// CloudTrash 对应 Capability.SupportsTrash。
	CloudTrash bool
	// Suppressor 是回环抑制器（本地删除/回收移动打票；nil = 不抑制，测试面）。
	Suppressor *Suppressor
	// Now 可注入假时钟；nil 用 time.Now。
	Now func() time.Time
	// Logger 可注入日志；nil 用 slog.Default()。
	Logger *slog.Logger
}

// DeleteExecutor 实现 FR-36 删除传播。
type DeleteExecutor struct {
	opts DeleteExecutorOptions
	svc  *ConflictService // 复用 moveToTrash（回收站写路径唯一定义点）
}

// NewDeleteExecutor 构造删除传播执行器。
func NewDeleteExecutor(opts DeleteExecutorOptions) (*DeleteExecutor, error) {
	if opts.Store == nil {
		return nil, model.E(model.CodeParamInvalid, "delete: 需要 Store")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	svc, err := NewConflictService(ConflictServiceOptions{
		Store: opts.Store, Now: opts.Now, Logger: opts.Logger, Suppressor: opts.Suppressor,
	})
	if err != nil {
		return nil, err
	}
	return &DeleteExecutor{opts: opts, svc: svc}, nil
}

// PlanLocalDeletes 由 T-12 稳定删除变更生成计划（判定接口，可先给 UI 预览）。
func (e *DeleteExecutor) PlanLocalDeletes(ctx context.Context, root *model.SyncRoot,
	changes []StableChange) (*BatchPlan, error) {

	items, err := e.collectItems(ctx, root, changes, SourceLocal)
	if err != nil {
		return nil, err
	}
	return PlanBatch(root.ID, items), nil
}

// ProcessLocalDeletes 消费 T-12 renamemap 的 OpDelete 稳定输出
// （ChangeDelete 列表），按删除策略传播到云端。
//
// confirmToken 语义：计划需要确认且 token 为空 → SYS_CONFIRM_REQUIRED；
// token 与重算计划不符 → SYS_CONFIRM_STALE（影响面已变化）。
func (e *DeleteExecutor) ProcessLocalDeletes(ctx context.Context, root *model.SyncRoot,
	changes []StableChange, confirmToken string) error {

	items, err := e.collectItems(ctx, root, changes, SourceLocal)
	if err != nil {
		return err
	}
	return e.executePlan(ctx, root, PlanBatch(root.ID, items), confirmToken)
}

// ProcessPendingDeletes 消费 T-14 对账差异面：列举该同步盘全部
// pending_delete 状态行，按"哪一侧缺失"推断删除来源后执行传播。
// 由调度层（T-16/T-17 的 ticker）周期调用；单条失败不中断整批。
func (e *DeleteExecutor) ProcessPendingDeletes(ctx context.Context, root *model.SyncRoot,
	confirmToken string) error {

	rows, err := e.opts.Store.SyncStates().ListByState(ctx, root.ID, model.StatePendingDelete, 500)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	items := make([]DeleteItem, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		source := SourceCloud
		if st, serr := os.Stat(localAbs(root.LocalPath, r.RelPath)); serr != nil || st.IsDir() {
			// 本地已不在 → 本地发起的删除（等云端传播）。
			source = SourceLocal
		}
		items = append(items, DeleteItem{
			RelPath: r.RelPath, Size: r.CachedBytes, IsDir: r.IsDir, Source: source,
		})
	}
	return e.executePlan(ctx, root, PlanBatch(root.ID, items), confirmToken)
}

// collectItems 把稳定删除变更转成删除项（大小/目录标志补齐）。
func (e *DeleteExecutor) collectItems(ctx context.Context, root *model.SyncRoot,
	changes []StableChange, source DeleteSource) ([]DeleteItem, error) {

	items := make([]DeleteItem, 0, len(changes))
	for i := range changes {
		ch := changes[i]
		if ch.Kind != ChangeDelete && !(ch.Kind == ChangeRename && ch.FromRelPath != "") {
			continue
		}
		rel := ch.RelPath
		if ch.Kind == ChangeRename {
			rel = ch.FromRelPath
		}
		if rel == "" || local.SkipTrash(rel) {
			continue
		}
		size := int64(0)
		if st, serr := os.Stat(localAbs(root.LocalPath, rel)); serr == nil {
			size = st.Size()
		}
		items = append(items, DeleteItem{RelPath: rel, Size: size, IsDir: ch.IsDir, Source: source})
	}
	return items, nil
}

// executePlan 执行删除计划（确认门 → 逐条按策略执行）。
//
// 目录排序：从叶到根（rel_path 长度 DESC，SDD §9.6），部分失败保留失败
// 子项并整体上抛错误清单（错误面在返回值里聚合）。
func (e *DeleteExecutor) executePlan(ctx context.Context, root *model.SyncRoot,
	plan *BatchPlan, confirmToken string) error {

	if len(plan.Items) == 0 {
		return nil
	}
	if plan.NeedsConfirm {
		if confirmToken == "" {
			return model.E(model.CodeSysConfirmRequired,
				"批量删除 %d 个文件（%.1f MB）需要二次确认",
				plan.Impact.Files, float64(plan.Impact.Bytes)/(1<<20))
		}
		if confirmToken != plan.ConfirmToken {
			return model.E(model.CodeSysConfirmStale, "删除影响面已变化，请重新确认")
		}
	}

	// 从叶到根：短路径在前 = 叶子先删。
	items := make([]DeleteItem, len(plan.Items))
	copy(items, plan.Items)
	sort.Slice(items, func(i, j int) bool {
		return len(items[i].RelPath) > len(items[j].RelPath)
	})

	nowMs := e.opts.Now().UnixMilli()
	var failures []string
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.executeOne(ctx, root, it, nowMs); err != nil {
			failures = append(failures, it.RelPath+": "+err.Error())
			e.opts.Logger.Warn("sync.delete.item_failed", "path", it.RelPath, "err", err.Error())
		}
	}
	if len(failures) > 0 {
		// 部分失败：保留失败子项，整体报错并附清单（SDD §9.6）。
		return model.E(model.CodeSysInternal, "删除部分失败（%d/%d）：%s",
			len(failures), len(items), strings.Join(failures, "; "))
	}
	return nil
}

// executeOne 执行单条删除传播。
func (e *DeleteExecutor) executeOne(ctx context.Context, root *model.SyncRoot,
	it DeleteItem, nowMs int64) error {

	cloudRel := joinCloudPath(root.CloudRelPath, it.RelPath)
	decision := DecideDelete(root.DeletePolicy, it.Source, e.opts.CloudTrash)

	// ---- 云端动作 ----
	switch decision.CloudAction {
	case CloudTrash, CloudPermanent:
		if e.opts.Cloud != nil {
			if err := e.opts.Cloud.Delete(ctx,
				model.CloudPath{Account: root.AccountID, RelPath: cloudRel},
				decision.CloudAction == CloudTrash); err != nil &&
				model.CodeOf(err) != model.CodeCloudNotFound {
				return model.Wrap(model.CodeSysInternal, err, "云端删除失败: %s", it.RelPath)
			}
			// CodeCloudNotFound：目标已不在云端——按幂等成功继续
			//（上一轮执行过、重复消费 pending_delete 行、或用户已手动删除）。
		}
	case CloudNone:
	}

	// ---- 本地动作 ----
	switch decision.LocalAction {
	case LocalTrash:
		if err := e.svc.moveToTrash(ctx, root, it.RelPath, "policy_"+string(root.DeletePolicy)); err != nil {
			return err
		}
	case LocalRemove:
		// 镜像模式的本地直接删；打票抑制本条 USN 事件（否则会产生
		// "删除事件 → 重算 → 再传播"的回环）。
		if err := removeLocalTicketed(ctx, root, it.RelPath, e.opts.Suppressor, e.opts.Logger); err != nil {
			return err
		}
	case LocalNone:
	}

	// ---- 索引收尾 ----
	return e.finalizeEntry(ctx, root, it, decision, nowMs)
}

// finalizeEntry 删除/更新索引行：nodes 行删除会级联清 sync_state；
// 无 nodes 行（仅状态行）时直接把状态行置为终态。
func (e *DeleteExecutor) finalizeEntry(ctx context.Context, root *model.SyncRoot,
	it DeleteItem, d DeleteDecision, nowMs int64) error {

	states := e.opts.Store.SyncStates()
	if d.PostState == model.StateIgnored {
		// 只改索引：条目保留在幸存侧，状态行标 ignored。
		return states.UpdateState(ctx, root.ID, it.RelPath,
			model.StateIgnored, model.SubIdle, "", "", nowMs)
	}
	// 墓碑（双端已消失）：清 nodes 行；状态行同步收尾为 synced
	//（sync_state 按 (root, rel_path) 键、无外键级联——若只删 nodes 行，
	// 行会停留 pending_delete 被下一轮 ProcessPendingDeletes 重复消费）。
	// 行不存在时仅清状态行。
	node, err := e.opts.Store.Nodes().GetByPath(ctx, root.AccountID,
		joinCloudPath(root.CloudRelPath, it.RelPath))
	if err == nil {
		derr := e.opts.Store.Nodes().DeleteByID(ctx, node.ID)
		if uerr := states.UpdateState(ctx, root.ID, it.RelPath,
			model.StateSynced, model.SubIdle, "", "", nowMs); uerr != nil && derr == nil {
			derr = uerr
		}
		return derr
	}
	if model.CodeOf(err) != model.CodeStoreNotFound {
		return model.Wrap(model.CodeStoreIO, err, "读节点失败: %s", it.RelPath)
	}
	return states.UpdateState(ctx, root.ID, it.RelPath,
		model.StateSynced, model.SubIdle, "", "", nowMs)
}

// removeLocalTicketed 删除本地文件（打票抑制自身 USN 事件）。
func removeLocalTicketed(ctx context.Context, root *model.SyncRoot, rel string,
	sup *Suppressor, logger *slog.Logger) error {

	abs := localAbs(root.LocalPath, rel)
	if _, err := os.Stat(abs); err != nil {
		if os.IsNotExist(err) {
			return nil // 幂等
		}
		return model.Wrap(model.CodeLocalFileLocked, err, "stat 失败: %s", rel)
	}
	tk := &TicketHandle{}
	if sup != nil {
		t, terr := sup.Begin(ctx, TicketSpec{RelPath: rel, Kind: TK_Evict})
		if terr != nil {
			logger.Warn("sync.delete.ticket_failed", "path", rel, "err", terr.Error())
		} else {
			tk = t
		}
	}
	if err := os.Remove(abs); err != nil {
		tk.Close() //nolint:errcheck
		return model.Wrap(model.CodeLocalFileLocked, err, "删除本地文件失败: %s", rel)
	}
	tk.Close()
	return nil
}
