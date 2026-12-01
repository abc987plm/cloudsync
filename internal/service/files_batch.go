// files_batch.go：批量删除 / 移动 / 复制的服务层实现（M3）。
//
// 与 `files.go` 的分工（刻意不合并）：
//   - `DeleteFile` / `RenameFile` 是**单条目**操作，被 `DELETE /files`、`POST /files/rename`
//     使用，行为一个字节都不改；
//   - 本文件的 `DeleteBatch` / `MoveBatch` / `CopyBatch` 是**批量**语义：
//     逐条结果、单条失败不中断、请求级校验前置、跨账号统一拒绝。
//
// 安全默认（不要为了"好用"放宽）：
//   - `mode=trash` 而驱动不支持回收站 → **整批拒绝**（绝不静默落到永久删除）；
//   - 影响面聚合不完整时按危险处理（强制确认），且 `bytes` 回 0（未知）。
package service

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// DeleteImpact 是 delete 的影响面（openapi ConfirmImpact 的数据来源）。
type DeleteImpact struct {
	// Files 是递归展开后的条目数（目录自身 + 子树内全部非 trashed 条目）。
	Files int64
	// Bytes 是展开后所有文件的 size 之和；Incomplete=true 时不可信（回给前端 0）。
	Bytes int64
	// Sample 是展开顺序的前 5 条路径（目录自身在前），供 UI 渲染"含 xxx"。
	Sample []string
	// Incomplete 表示聚合因预算（5000 条 / 5s）或驱动错误未完成。
	// 语义是"我们无法证明它安全"，因此**强制要求确认**，且 Bytes 回 0（未知）。
	Incomplete bool
}

// 批量操作的阈值与预算（集中一处，便于 UAT 逐条断言）。
const (
	// DeleteConfirmFileThreshold 是"必须二次确认"的条目数阈值（契约 50）。
	DeleteConfirmFileThreshold = 50
	// DeleteConfirmBytesThreshold 是"必须二次确认"的字节阈值（契约 1GB）。
	DeleteConfirmBytesThreshold int64 = 1 << 30
	// batchSampleLimit 是 impact.sample 的条数（与 challengeSampleLimit 同值）。
	batchSampleLimit = 5
	// conflictRenameMaxAttempts 是 rename 策略的最大探测次数。
	conflictRenameMaxAttempts = 50
	// deleteListPageLimit 是影响面聚合时单次 List 的条数（取驱动上限，少一次往返）。
	deleteListPageLimit = model.PageMaxLimit
)

// deleteAggregateMaxEntries 是影响面聚合的条目上限（超出即 Incomplete）。
//
// 用包级变量而非 const：单测需要把预算压到 1 条来验证 Incomplete 语义
// （真造 5001 个文件才能测到分支的话，这条路径会永远没人测）。
var deleteAggregateMaxEntries int64 = 5000

// deleteAggregateTimeout 是影响面聚合的时间上限。
var deleteAggregateTimeout = 5 * time.Second

// CheckDeleteMode 校验 `mode` 是否被涉及账号的驱动支持（**必须在签发挑战之前**调用）。
//
// 为什么单独一个方法而不是塞进 DeleteBatch：危险操作的确认流是"先告知后果、
// 用户确认、再执行"，如果等执行阶段才发现驱动没有回收站，用户已经为一个做不了
// 的操作按过确认——那是最糟的交互。所以闸门前置到 handler 最开头。
//
// 返回的错误码是 `DRIVER_UNSUPPORTED`（API 层用 unsupportedTo501 重映射成 501）：
// 请求本身合法（mode=trash 是合法取值），缺的是驱动能力，400 会被前端当参数错误。
func (s *Service) CheckDeleteMode(ctx context.Context, paths []string, permanent bool) error {
	if permanent {
		return nil
	}
	kept, err := NormalizeDeletePaths(paths)
	if err != nil {
		return err
	}
	checked := make(map[string]bool, 2)
	for _, raw := range kept {
		p, perr := model.ParseCloudPath(raw)
		if perr != nil {
			return perr
		}
		acc, aerr := s.accountByPath(ctx, p)
		if aerr != nil {
			return aerr
		}
		if checked[acc.ID] {
			continue
		}
		checked[acc.ID] = true
		d, derr := s.Driver(ctx, acc.ID)
		if derr != nil {
			return derr
		}
		if !d.Capability().SupportsTrash {
			return model.ErrUnsupported.WithMsg(
				"该驱动不支持回收站，请显式选择 mode=permanent 确认永久删除（不可恢复）")
		}
	}
	return nil
}

// EstimateDelete 递归聚合删除影响面（openapi ConfirmImpact）。
//
// 数据源是**驱动**而不是索引：索引可能压根没有这个目录（未对账），
// 此时 `SUM(size)=0` → 5GB 的删除不触发确认，那是安全漏洞而不是性能问题。
//
// 预算（5000 条 / 5s）任一超限即 Incomplete：我们无法证明它安全，按危险处理。
func (s *Service) EstimateDelete(ctx context.Context, paths []string, permanent bool) (*DeleteImpact, error) {
	kept, err := NormalizeDeletePaths(paths)
	if err != nil {
		return nil, err
	}
	_ = permanent // 影响面与回收站/永久无关；参数保留是为了签名稳定（调用方语义清晰）
	imp := &DeleteImpact{Sample: []string{}}
	aggCtx, cancel := context.WithTimeout(ctx, deleteAggregateTimeout)
	defer cancel()

	for _, raw := range kept {
		if imp.Incomplete {
			break
		}
		p, perr := model.ParseCloudPath(raw)
		if perr != nil {
			return nil, perr
		}
		d, _, derr := s.driverForCloudPath(aggCtx, p)
		if derr != nil {
			return nil, derr
		}
		ent, serr := d.Stat(aggCtx, p)
		if serr != nil {
			if model.CodeOf(serr) == model.CodeCloudNotFound {
				// 不存在的路径**也计 1 条**：影响面要回答的是"用户一次提交了多少
				// 个目标"，与它们是否还存在无关。若不计，"51 个已删文件"这种请求
				// 会静默跳过确认（契约 T03 验收①明确"不存在也算"）。
				// 字节数无从聚合，不累加（宁少报字节，不少报条目）。
				imp.Files++
				imp.noteSample(raw)
				continue
			}
			// 驱动错误：无法证明安全 → Incomplete（强制确认），不整批失败。
			// 不在这里回传具体错误：影响面的契约形状只有 files/bytes/sample/
			// incomplete 四项，多一个错误字段会改契约；原因由 API 层按
			// Incomplete 记 files.delete.aggregate_incomplete 警告。
			imp.Incomplete = true
			break
		}
		imp.Files++
		imp.noteSample(raw)
		if ent.IsDir {
			if werr := s.aggregateDir(aggCtx, d, p, imp); werr != nil {
				// aggregateDir 内部已把 Incomplete 置位（超预算/超时/驱动错误），
				// 这里只需停止遍历——继续聚合只会拿到更多不可信数字。
				break
			}
			continue
		}
		imp.addFile(ent)
	}
	if aggCtx.Err() != nil {
		// 超时或调用方取消：预算内没算完，同样按"不可证明安全"处理。
		imp.Incomplete = true
	}
	if imp.Incomplete {
		// 契约里 bytes=0 的语义是"未知/未聚合"。不完整的聚合数字比 0 更危险：
		// 用户会看着一个偏小的字节数点确认。
		imp.Bytes = 0
	}
	return imp, nil
}

// addFile 累计文件字节数；size 未知的条目按 0 计并要求确认。
func (imp *DeleteImpact) addFile(ent *model.CloudEntry) {
	if !ent.SizeKnown || ent.Size < 0 {
		imp.Incomplete = true
		return
	}
	imp.Bytes += ent.Size
}

// noteSample 记录样本路径（最多 batchSampleLimit 条）。
func (imp *DeleteImpact) noteSample(path string) {
	if len(imp.Sample) >= batchSampleLimit {
		return
	}
	imp.Sample = append(imp.Sample, path)
}

// NeedsConfirm 判断该影响面是否必须二次确认。
//
// 触发条件是契约的**超集**：契约只写了"paths 数量 > 50 或合计字节 > 1GB"，
// 但"提交 1 个含 10000 个 1KB 文件的目录"在契约口径下不触发确认（paths=1、
// bytes<1GB），用户却会一次性丢 10000 个文件——这与 FR-24 的意图直接冲突。
// 因此追加"展开条目数 > 50"与"Incomplete 视同超限"两条，只多确认、不少确认。
func (imp *DeleteImpact) NeedsConfirm(submitted int) bool {
	return submitted > DeleteConfirmFileThreshold ||
		imp.Files > DeleteConfirmFileThreshold ||
		imp.Bytes > DeleteConfirmBytesThreshold ||
		imp.Incomplete
}

// aggregateDir 逐层列举目录并把条目计入影响面（BFS，受预算约束）。
func (s *Service) aggregateDir(ctx context.Context, d driver.Driver, dir model.CloudPath,
	imp *DeleteImpact) error {

	queue := []model.CloudPath{dir}
	for len(queue) > 0 {
		if imp.Incomplete {
			return nil
		}
		cur := queue[0]
		queue = queue[1:]
		cursor := ""
		for {
			if ctx.Err() != nil {
				imp.Incomplete = true
				return ctx.Err()
			}
			page := model.Page{Cursor: cursor, Limit: deleteListPageLimit}
			res, err := d.List(ctx, cur, page)
			if err != nil {
				imp.Incomplete = true
				return err
			}
			for i := range res.Entries {
				e := &res.Entries[i]
				imp.Files++
				child := cur.Join(model.EscapeSegment(e.Name))
				imp.noteSample(child.String())
				if e.IsDir {
					queue = append(queue, child)
				} else {
					imp.addFile(e)
				}
				if imp.Files > deleteAggregateMaxEntries {
					imp.Incomplete = true
					return nil
				}
			}
			if !res.HasMore || res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	}
	return nil
}

// DeleteBatch 逐条删除（去重 + 祖先覆盖后的目标集），单条失败不中断。
//
// `mode=trash` 的能力闸门在 handler 已前置（CheckDeleteMode）；这里再判一次是
// 防御性兜底：任何绕过 handler 的调用方都不该拿到"trash 被静默做成永久删除"。
func (s *Service) DeleteBatch(ctx context.Context, paths []string, permanent bool) (*model.BatchResult, error) {
	kept, err := NormalizeDeletePaths(paths)
	if err != nil {
		return nil, err
	}
	res := model.EmptyBatchResult()
	for _, raw := range kept {
		p, perr := model.ParseCloudPath(raw)
		if perr != nil {
			noteFail(res, raw, perr)
			continue
		}
		d, _, derr := s.driverForCloudPath(ctx, p)
		if derr != nil {
			noteFail(res, raw, derr)
			continue
		}
		if !permanent && !d.Capability().SupportsTrash {
			return nil, model.ErrUnsupported.WithMsg(
				"该驱动不支持回收站，请显式选择 mode=permanent 确认永久删除（不可恢复）")
		}
		if delErr := d.Delete(ctx, p, deleteOptions{Trash: !permanent}); delErr != nil {
			noteFail(res, raw, delErr)
			continue
		}
		res.Succeeded = append(res.Succeeded, raw)
	}
	return res, nil
}

// noteFail 追加一条逐条失败（code 取错误链上的 AppError 码，msg 取其脱敏文案）。
//
// 是自由函数而不是 model.BatchResult 的方法：Go 不允许给外部包的类型定义方法，
// 而 BatchResult 属于 model（契约形状），不该为了这里的便利把聚合逻辑搬进去。
func noteFail(res *model.BatchResult, raw string, err error) {
	appErr, _ := model.AsAppError(err)
	res.Failed = append(res.Failed, model.BatchItemError{
		Path: raw,
		Code: string(appErr.Code),
		Msg:  appErr.Msg,
	})
}

// MoveBatch 批量移动（请求级校验 → 逐条顺序执行，单条失败不中断）。
func (s *Service) MoveBatch(ctx context.Context, srcs []string, dst string,
	policy model.MoveConflictPolicy) (*model.MoveResult, error) {

	plan, err := s.prepareRelocate(ctx, RelocateMove, srcs, dst, policy, true)
	if err != nil {
		return nil, err
	}
	base, err := s.relocateBatch(ctx, plan)
	if err != nil {
		return nil, err
	}
	out := model.EmptyMoveResult()
	out.BatchResult = *base
	// 跨账号移动本期在 prepareRelocate 就被拒绝，这里恒为空（契约形状保留）。
	return out, nil
}

// CopyBatch 批量复制。`recursive=false` 时目录源逐条失败（不做隐式降级）。
func (s *Service) CopyBatch(ctx context.Context, srcs []string, dst string,
	policy model.MoveConflictPolicy, recursive bool) (*model.CopyResult, error) {

	plan, err := s.prepareRelocate(ctx, RelocateCopy, srcs, dst, policy, recursive)
	if err != nil {
		return nil, err
	}
	base, err := s.relocateBatch(ctx, plan)
	if err != nil {
		return nil, err
	}
	out := model.EmptyCopyResult()
	out.BatchResult = *base
	// Degraded 恒 false：本期没有"下载→上传"的字节级复制降级实现，
	// 谎报 true 会让前端以为"结果是复制出来的"。
	return out, nil
}

// relocatePlan 是 move/copy 的执行计划（请求级校验通过后的产物）。
type relocatePlan struct {
	kind      RelocateKind
	srcs      []model.CloudPath
	dst       model.CloudPath
	policy    model.MoveConflictPolicy
	recursive bool
	// srcEntries 是源条目元数据（copy 的 recursive/quota 判定与 move 的存在性判定都读它）。
	srcEntries map[string]*model.CloudEntry
}

// prepareRelocate 做 move/copy 的全部请求级校验（任何副作用之前）。
func (s *Service) prepareRelocate(ctx context.Context, kind RelocateKind, srcs []string, dst string,
	policy model.MoveConflictPolicy, recursive bool) (*relocatePlan, error) {

	if len(srcs) == 0 {
		return nil, model.E(model.CodeParamInvalid, "srcs 不得为空")
	}
	if strings.TrimSpace(dst) == "" {
		return nil, model.E(model.CodeParamInvalid, "dst 不得为空")
	}
	if !policy.IsValid() {
		return nil, model.E(model.CodeParamInvalid,
			"非法 conflictPolicy: %s（仅支持 skip/overwrite/rename/ask）", string(policy))
	}
	dstPath, err := model.ParseCloudPath(dst)
	if err != nil {
		return nil, err
	}
	parsed := make([]model.CloudPath, 0, len(srcs))
	for _, raw := range srcs {
		p, perr := model.ParseCloudPath(raw)
		if perr != nil {
			return nil, perr
		}
		parsed = append(parsed, p)
	}
	if err := model.ValidateLocalName(dstPath.Base()); dstPath.Base() != "" && err != nil {
		// 目标目录名也要能落盘（Windows 落盘冲突必须在云端就拒绝）。
		return nil, err
	}

	accountIDs, roots, err := s.relocateContext(ctx, parsed, dstPath)
	if err != nil {
		return nil, err
	}
	if cerr := ClassifyTargets(kind, parsed, dstPath, accountIDs, roots); cerr != nil {
		return nil, cerr
	}
	// 跨账号：本期请求级拒绝。relay 中转引擎（transport.Execute 的 relay 分支）
	// 尚不存在，建任务只会得到一条立刻 failed 的死任务——那是"假成功"。
	for _, p := range parsed {
		if accountIDs[p.Account] != accountIDs[dstPath.Account] {
			return nil, model.ErrUnsupported.WithMsg(
				"跨账号移动/复制需要 relay 中转引擎（transport/relay 未建），当前版本不支持")
		}
	}

	plan := &relocatePlan{
		kind: kind, srcs: parsed, dst: dstPath,
		policy: policy.Normalize(), recursive: recursive,
		srcEntries: make(map[string]*model.CloudEntry, len(parsed)),
	}
	if err := s.probeSources(ctx, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

// relocateContext 解析"别名 → 账号 ID"并载入相关账号的同步盘列表。
func (s *Service) relocateContext(ctx context.Context, srcs []model.CloudPath,
	dst model.CloudPath) (map[string]string, []model.SyncRoot, error) {

	accountIDs := make(map[string]string, len(srcs)+1)
	aliases := make([]string, 0, len(srcs)+1)
	for _, p := range srcs {
		aliases = append(aliases, p.Account)
	}
	aliases = append(aliases, dst.Account)
	for _, alias := range aliases {
		if _, ok := accountIDs[alias]; ok {
			continue
		}
		acc, err := s.opt.Store.Accounts().GetByAlias(ctx, alias)
		if err != nil {
			return nil, nil, err
		}
		accountIDs[alias] = acc.ID
	}
	var roots []model.SyncRoot
	loaded := make(map[string]bool, len(accountIDs))
	for _, id := range accountIDs {
		if loaded[id] {
			continue
		}
		loaded[id] = true
		rs, err := s.opt.Store.SyncRoots().ListByAccount(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		roots = append(roots, rs...)
	}
	return accountIDs, roots, nil
}

// probeSources 取源条目元数据，并做 copy 的两项请求级判定：
// `recursive=false` 不允许目录、以及配额粗判（宁可漏判也不误判）。
//
// 为什么在这里就 Stat 全部源：copy 的 recursive 判定需要 IsDir，配额粗判需要
// size；两项都必须在**任何写操作之前**得出结论（否则就是"复制了一半才报错"）。
func (s *Service) probeSources(ctx context.Context, plan *relocatePlan) error {
	var quotaNeed int64
	for _, src := range plan.srcs {
		d, acc, err := s.driverForCloudPath(ctx, src)
		if err != nil {
			return err
		}
		ent, serr := d.Stat(ctx, src)
		if serr != nil {
			// 源不存在属于**逐条**失败（BatchResult.failed），不是请求级错误：
			// 批量里混一个已删路径不该让整批 400。
			if model.CodeOf(serr) == model.CodeCloudNotFound {
				continue
			}
			return serr
		}
		plan.srcEntries[src.String()] = ent
		if plan.kind != RelocateCopy {
			continue
		}
		if ent.IsDir && !plan.recursive {
			continue // 逐条失败，见 relocateOne
		}
		if !ent.IsDir && ent.SizeKnown && ent.Size > 0 {
			quotaNeed += ent.Size
		}
		if acc.QuotaTotal > 0 && quotaNeed > 0 {
			if acc.QuotaUsed+quotaNeed > acc.QuotaTotal {
				return model.E(model.CodeParamQuotaExceeded,
					"云端容量不足：已用 %d 字节 + 待复制 %d 字节 > 配额 %d 字节",
					acc.QuotaUsed, quotaNeed, acc.QuotaTotal)
			}
		}
	}
	return nil
}

// relocateBatch 顺序执行搬迁，单条失败不中断整批。
//
// 为什么**不并发**：rename 策略的后缀选择依赖前一条的结果（并发会让 `a (1)`
// 撞车），驱动侧的元数据限流也吃不消。正确性优先。
func (s *Service) relocateBatch(ctx context.Context, plan *relocatePlan) (*model.BatchResult, error) {
	dstDriver, _, err := s.driverForCloudPath(ctx, plan.dst)
	if err != nil {
		return nil, err
	}
	ent, serr := dstDriver.Stat(ctx, plan.dst)
	if serr != nil {
		return nil, serr
	}
	if !ent.IsDir {
		return nil, model.E(model.CodeParamCloudNotDir,
			"目标 %s 是文件，move/copy 的 dst 必须是目录", plan.dst.String())
	}
	// 目标目录的现有条目（一次 List，批量内复用）：既做大小写碰撞判定，
	// 也避免每条都重新列举一次目录。
	caseMap, err := listNameMap(ctx, dstDriver, plan.dst)
	if err != nil {
		return nil, err
	}

	res := model.EmptyBatchResult()
	for _, src := range plan.srcs {
		raw := src.String()
		srcEnt := plan.srcEntries[raw]
		if srcEnt == nil {
			// probeSources 阶段已判定为不存在（或未取到）。
			noteFail(res, raw, model.E(model.CodeCloudNotFound, "云端对象不存在: %s", raw))
			continue
		}
		if plan.kind == RelocateCopy && srcEnt.IsDir && !plan.recursive {
			noteFail(res, raw, model.E(model.CodeParamInvalid,
				"recursive=false 不支持目录复制: %s", raw))
			continue
		}
		name := src.Base()
		if name == "" {
			noteFail(res, raw, model.E(model.CodeParamInvalid, "不能搬迁账号根: %s", raw))
			continue
		}
		// 大小写碰撞：目标目录里已有仅大小写不同的同名项 → 云端就拒绝。
		// Windows 落盘时会撞在一起，等到那时才发现就晚了（本地会丢一个文件）。
		if existing, ok := caseMap[model.LowerASCII(name)]; ok && existing != name {
			noteFail(res, raw, model.E(model.CodeParamCaseCollision,
				"目标目录已存在仅大小写不同的同名项 %q，无法%s到 Windows 可落盘的目录",
				existing, kindText(plan.kind)))
			continue
		}
		target := plan.dst.Join(model.EscapeSegment(name))
		target, overwritten, failErr := s.resolveTargetConflict(ctx, dstDriver, plan, target, caseMap)
		if failErr != nil {
			if errors.Is(failErr, errConflictSkipped) {
				res.Succeeded = append(res.Succeeded, raw)
				continue
			}
			noteFail(res, raw, failErr)
			continue
		}
		if execErr := s.executeRelocate(ctx, plan, src, target, overwritten); execErr != nil {
			noteFail(res, raw, execErr)
			continue
		}
		caseMap[model.LowerASCII(target.Base())] = target.Base()
		res.Succeeded = append(res.Succeeded, raw)
	}
	return res, nil
}

// errConflictSkipped 是 skip 策略的内部信号（不是错误，表示"已是期望状态"）。
//
// 单开 sentinel 而不用 `model.E(某个码)`：AppError 的 Is 语义是**按 Code 相等**
// 判定，用 SYS_INTERNAL 之类的通用码当哨兵会让任何同码错误都被误当成"跳过"。
var errConflictSkipped = errors.New("conflictPolicy=skip：目标已存在，跳过执行")

// resolveTargetConflict 按冲突策略决定最终目标路径。
//
// 返回 (目标路径, 是否已腾位, nil) 表示可以执行；(_, _, errConflictSkipped) 表示
// 该条计为成功但不调用驱动；(_, _, err) 表示该条失败。
// `overwritten` 表示我们已为目标腾过位（overwrite 策略），执行阶段据此处理
// "回收站仍占用文件名"的驱动。
func (s *Service) resolveTargetConflict(ctx context.Context, d driver.Driver, plan *relocatePlan,
	target model.CloudPath, caseMap map[string]string) (model.CloudPath, bool, error) {

	ent, err := d.Stat(ctx, target)
	if err != nil {
		if model.CodeOf(err) == model.CodeCloudNotFound {
			return target, false, nil // 目标不存在，直接执行
		}
		return target, false, err
	}
	switch plan.policy {
	case model.MoveConflictAsk:
		// 批量端点无法逐条交互：HTTP 一次性请求承载不了"每条都问用户"。
		// UI 拿到 failed[] 后再弹冲突框、换策略重放，是正确的两阶段。
		return target, false, model.E(model.CodeCloudConflict,
			"目标已存在；批量端点无法交互，请指定 conflictPolicy（skip/overwrite/rename）")
	case model.MoveConflictSkip:
		return target, false, errConflictSkipped
	case model.MoveConflictOverwrite:
		if ent.IsDir {
			return target, false, model.E(model.CodeParamInvalid,
				"不支持目录覆盖: %s（请先清空目标目录或改用 rename）", target.String())
		}
		// 先走回收站（可恢复）：overwrite 也要尽最大努力保住旧副本。
		if derr := d.Delete(ctx, target, deleteOptions{Trash: true}); derr != nil {
			return target, false, derr
		}
		delete(caseMap, model.LowerASCII(target.Base()))
		return target, true, nil
	case model.MoveConflictRename:
		renamed, rerr := s.renameCandidate(ctx, d, target, caseMap)
		return renamed, false, rerr
	default:
		return target, false, model.E(model.CodeParamInvalid, "非法 conflictPolicy: %s", string(plan.policy))
	}
}

// renameCandidate 探测 `name (n).ext`，最多 conflictRenameMaxAttempts 次。
func (s *Service) renameCandidate(ctx context.Context, d driver.Driver, target model.CloudPath,
	caseMap map[string]string) (model.CloudPath, error) {

	base, ext := splitNameExt(target.Base())
	for n := 1; n <= conflictRenameMaxAttempts; n++ {
		candidateName := base + " (" + strconv.Itoa(n) + ")" + ext
		if _, collided := caseMap[model.LowerASCII(candidateName)]; collided {
			continue
		}
		candidate := target.Parent().Join(model.EscapeSegment(candidateName))
		if _, err := d.Stat(ctx, candidate); err != nil {
			if model.CodeOf(err) == model.CodeCloudNotFound {
				return candidate, nil
			}
			return target, err
		}
	}
	return target, model.E(model.CodeSysInternal,
		"目标 %s 重名过多：已尝试 %d 个候选名仍冲突", target.String(), conflictRenameMaxAttempts)
}

// executeRelocate 真正调用驱动（含 move 的 Copy+Delete 降级链）。
//
// overwritten=true 表示目标刚被**回收站删除**：部分驱动（含 mock）在回收站里
// 仍占用文件名，`Move` 会得到 CLOUD_CONFLICT。此时用永久删除腾位再试一次——
// 只在这个明确的分支上做，且只对 CLOUD_CONFLICT 重试一次，绝不放宽能力闸门。
func (s *Service) executeRelocate(ctx context.Context, plan *relocatePlan, src, target model.CloudPath,
	overwritten bool) error {

	d, _, err := s.driverForCloudPath(ctx, src)
	if err != nil {
		return err
	}
	caps := d.Capability()
	if plan.kind == RelocateCopy {
		if !caps.SupportsCopy {
			// 本期不做"下载→上传"降级：那是异步编排，塞进同步 handler 会把
			// 危险操作变成不确定状态（M5 提供）。
			return model.ErrUnsupported.WithMsg(
				"该驱动无原生复制，逐字节复制（下载→上传）将于 M5 提供")
		}
		if err := d.Copy(ctx, src, target); err != nil {
			return err
		}
		return nil
	}
	moveErr := d.Move(ctx, src, target)
	if moveErr == nil {
		return nil
	}
	if overwritten && model.CodeOf(moveErr) == model.CodeCloudConflict {
		if derr := d.Delete(ctx, target, deleteOptions{Trash: false}); derr != nil {
			return derr
		}
		moveErr = d.Move(ctx, src, target)
		if moveErr == nil {
			return nil
		}
	}
	if !isUnsupported(moveErr) || caps.SupportsMove {
		return moveErr
	}
	// 驱动契约允许的降级链：Copy + Delete(trash)。仅当驱动**明确声明**不支持
	// Move 时才走，否则会把"临时失败"误当成"能力缺失"而重复搬运数据。
	if cerr := d.Copy(ctx, src, target); cerr != nil {
		return cerr
	}
	if derr := d.Delete(ctx, src, deleteOptions{Trash: true}); derr != nil {
		return derr
	}
	return nil
}

// isUnsupported 判断错误是否为"驱动不支持该操作"。
func isUnsupported(err error) bool {
	appErr, ok := model.AsAppError(err)
	return ok && appErr.Code == model.CodeDriverUnsupported
}

// listNameMap 列举目录，返回 "小写名 → 原名" 映射（大小写碰撞判定用）。
func listNameMap(ctx context.Context, d driver.Driver, dir model.CloudPath) (map[string]string, error) {
	res, err := d.List(ctx, dir, model.Page{Limit: deleteListPageLimit})
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(res.Entries))
	for _, e := range res.Entries {
		m[model.LowerASCII(e.Name)] = e.Name
	}
	return m, nil
}

// driverForCloudPath 解析路径所属的驱动实例与账号行。
func (s *Service) driverForCloudPath(ctx context.Context, p model.CloudPath) (driver.Driver, *model.Account, error) {
	acc, err := s.accountByPath(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	d, err := s.Driver(ctx, acc.ID)
	if err != nil {
		return nil, nil, err
	}
	return d, acc, nil
}

// SortedPathDigest 返回路径集合的确定性摘要串（**排序后**用 NUL 拼接）。
//
// 为什么必须排序：确认令牌（`deleteTokenOf`）要绑定"具体是哪一组路径"，
// 而 HTTP 请求体里 paths 的顺序对语义无影响。不排序的话，用户确认了
// {a,b} 再以 {b,a} 重放会被判成 STALE，确认流无谓地失效。
//
// 为什么用 NUL 分隔：路径里不可能出现 0x00（ValidateCloudRelPath 拒绝控制字符），
// 因此 ["a","b"] 与 ["a\x00b"] 不会产生同一摘要。
func SortedPathDigest(paths []string) string {
	cp := append([]string(nil), paths...)
	sort.Strings(cp)
	return strings.Join(cp, "\x00")
}
