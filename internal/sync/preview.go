package sync

// preview.go：只读影响面预估（T-16 验收③④，SDD §12.2 #48 / §9.3）。
//
// Estimate 与 Run 共用同一套判定管线——collectCloud 的 cloudIdx 语义与
// scanCloud 严格一致；diffAndApply 以 dry 模式复用 AssembleStateInput +
// Compute + taskFor——保证"预览数目与实际误差 0"。区别只在：
//   - 不写 nodes / sync_state（collectCloud 不落库，flush 空转）；
//   - 不提交传输任务（任务数仍计入 Report.TasksSubmitted）。

import (
	"context"

	"github.com/cloudsync/drive/internal/fs/local"
	"github.com/cloudsync/drive/internal/model"
)

// Estimate 只读预估一次对账的影响面。root 可为未落库的草稿（预览新绑定，
// ID 任意——状态行按 rootID 读取，草稿必为空集），也可为已落库的同步盘
// （方向切换预览：复制 root 并覆盖 Direction 后传入）。
func (r *Reconciler) Estimate(ctx context.Context, root *model.SyncRoot) (*Report, error) {
	if root == nil {
		return nil, model.E(model.CodeParamInvalid, "estimate: root 不得为空")
	}
	rep := &Report{}
	// 排除规则（FR-38）：预估口径与实际对账严格一致（"预览=实际"前提）。
	ex := NewExcludeMatcher(root.ExcludeRules)
	cloudIdx, err := r.collectCloud(ctx, root, rep, ex)
	if err != nil {
		return nil, err
	}
	if err := r.diffAndApply(ctx, root, cloudIdx, rep, true, ex); err != nil {
		return nil, err
	}
	return rep, nil
}

// collectCloud 是 scanCloud 的纯只读版：BFS 列举云端树构建 cloudIdx，
// 不写 nodes / 目录标记。索引语义与 scanCloud 严格一致（这是"预览=实际"
// 的前提，改动任何一侧必须同步另一侧）：
//   - SkipTrash 剪枝计数进 Skipped；
//   - 排除规则命中（FR-38）同样剪枝计数进 Skipped（与 scanCloud 语义一致）；
//   - 单目录列举失败不中断整树（Errors 计数），该目录自身不进索引、
//     已列举的部分子项保留（与 scanCloud 的半页落库口径一致）；
//   - 目录条目先按列举元数据入索引，随后被 {IsDir:true, Mtime} 覆盖
//     （对应 scanCloud 里 addMarker 后的目录补全 idxPut）。
func (r *Reconciler) collectCloud(ctx context.Context, root *model.SyncRoot,
	rep *Report, ex *ExcludeMatcher) (map[string]cloudMeta, error) {

	idx := make(map[string]cloudMeta, 1024)
	type bfsItem struct {
		rel   string
		mtime int64
	}
	queue := make([]bfsItem, 0, 64)
	queue = append(queue, bfsItem{})

	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cloudRel := joinCloudPath(root.CloudRelPath, it.rel)

		listedOK := true
		page := model.Page{Limit: model.PageDefaultLimit}
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			res, lerr := r.opts.Lister.List(ctx, model.CloudPath{
				Drive: "", Account: root.AccountID, RelPath: cloudRel,
			}, page)
			if lerr != nil {
				// 单目录失败 → 计数继续（与 scanCloud 一致：不中断整树）。
				rep.Errors++
				r.opts.Logger.Warn("sync.estimate.list_failed", "dir", cloudRel, "err", lerr.Error())
				listedOK = false
				break
			}
			rep.ListRequests++
			for i := range res.Entries {
				e := &res.Entries[i]
				childRel := e.Name
				if it.rel != "" {
					childRel = it.rel + "/" + e.Name
				}
				if local.SkipTrash(childRel) {
					rep.Skipped++
					continue
				}
				if ex != nil && ex.Match(childRel) != "" {
					rep.Skipped++
					continue
				}
				idx[childRel] = cloudMeta{
					IsDir: e.IsDir, Size: e.Size, Mtime: e.Mtime, Hash: e.Hash,
				}
				if e.IsDir {
					queue = append(queue, bfsItem{rel: childRel, mtime: e.Mtime})
				}
			}
			if !res.HasMore {
				break
			}
			page.Cursor = res.NextCursor
		}

		// 列举成功才补全目录自身元数据（失败时目录不进索引，与 scanCloud
		// 的 processDir 提前 return 口径一致）。
		if it.rel != "" && listedOK {
			idx[it.rel] = cloudMeta{IsDir: true, Mtime: it.mtime}
		}
	}
	return idx, nil
}
