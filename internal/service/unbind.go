// SPDX-License-Identifier: AGPL-3.0-or-later
// unbind.go —— 解绑同步盘的本地清理（P0 十五轮，破坏性操作，安全优先）。
//
// 产品边界（用户明确）：
//   - **仅"解绑同步盘"** 触发本地清理；
//   - 网络中断 / 认证失效重认证 / 驱动临时错误 / 账号删除级联 —— 一律不清理
//     （本地文件必须保留，否则用户会丢数据）。
//
// 清理算法（只删"清单内"条目，绝不猜测性删除、绝不 rm -rf 根目录）：
//  1. 解绑前收集 sync_state 全量 relPath（含目录）与 LocalPath；
//  2. 删库（状态 → 冲突 → 根）；
//  3. 本地：
//     - 清单内文件（含稀疏/OFfline 占位）→ 直接删除；
//     - 未跟踪文件（目录里存在但不在清单）→ 移到
//     <LocalPath>\.cloudsync-trash\unbind-<ts>\（可恢复），失败保留原地 + WARN；
//     - 目录自底向上 remove（**只删空目录**，非空跳过并 WARN）；
//     - 根目录仅当已空时 remove；否则保留（KeptRoot=true）。
//     单条失败只计数不中断（解绑必须成功），失败清单进报告。
package service

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// SettingKeyUnbindPurgeLocal 是"解绑时清空本地目录"开关（默认 true）。
const SettingKeyUnbindPurgeLocal = "sync.unbind_purge_local"

// unbindTrashDir 是未跟踪文件的回收目录名（位于同步盘根下）。
const unbindTrashDir = ".cloudsync-trash"

// UnbindCleanupReport 是本地清理结果（openapi `localCleanup` 字段）。
type UnbindCleanupReport struct {
	// Deleted 是删除的受管条目数（文件 + 占位）。
	Deleted int `json:"deleted"`
	// Trashed 是移入 .cloudsync-trash 的未跟踪文件数。
	Trashed int `json:"trashed"`
	// Failed 是删除/移动失败的路径清单（被占用/权限等；已保留原地）。
	Failed []string `json:"failed"`
	// KeptRoot 表示根目录未被删除（非空或删除失败）。
	KeptRoot bool `json:"keptRoot"`
	// Skipped 表示本次未做本地清理（开关关闭 / 路径不安全）。
	Skipped bool `json:"skipped,omitempty"`
	// Reason 是 Skipped 的原因（诊断用）。
	Reason string `json:"reason,omitempty"`
}

// UnbindSyncRoot 解绑同步盘：删库 + 按开关清理本地。
//
// 副作用范围：本方法**只**被 DELETE /sync-roots/{id} 调用；store 层
// SyncRoots().Delete、账号级联删除、watcher 停止均不触发本地清理。
func (s *Service) UnbindSyncRoot(ctx context.Context, id string) (*UnbindCleanupReport, error) {
	root, err := s.opt.Store.SyncRoots().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	purge := s.unbindPurgeEnabled(ctx)

	// ---- 1. 先收集清单（删库后就拿不到了）----
	var rows []model.SyncStateRow
	cursor := ""
	for {
		page, next, lerr := s.opt.Store.SyncStates().ListPage(ctx, id, "", cursor, 1000)
		if lerr != nil {
			return nil, lerr
		}
		rows = append(rows, page...)
		if next == "" {
			break
		}
		cursor = next
	}

	// 账号信息（P0 十七轮）：快照清单要记 driveId/alias，重绑时据此判定"同源"
	// ——防"换账号重绑到同一路径"把旧账号文件灌进新账号（第 11 轮踩过的坑）。
	// 读不到只 WARN：清单仍会写（缺 driveId 时恢复端按 cloudRelPath 判定）。
	var acc *model.Account
	if s.opt.Store.Accounts() != nil {
		a, aerr := s.opt.Store.Accounts().Get(ctx, root.AccountID)
		if aerr != nil {
			slog.Default().Warn("sync.unbind.account_unavailable",
				"root", id, "account", root.AccountID, "err", aerr.Error())
		} else {
			acc = a
		}
	}

	// ---- 2. 删库（顺序不变：状态行 → 冲突 → 根行；失败即中断）----
	if _, derr := s.opt.Store.SyncStates().DeleteByRoot(ctx, id); derr != nil {
		return nil, derr
	}
	if _, derr := s.opt.Store.Conflicts().DeleteByRoot(ctx, id); derr != nil {
		return nil, derr
	}
	if derr := s.opt.Store.SyncRoots().Delete(ctx, id); derr != nil {
		return nil, derr
	}

	if !purge {
		return &UnbindCleanupReport{KeptRoot: true, Skipped: true,
			Reason: "设置 " + SettingKeyUnbindPurgeLocal + " 已关闭"}, nil
	}

	// ---- 3. 本地清理 ----
	rep := s.purgeLocalAfterUnbind(ctx, root, acc, rows)
	return &rep, nil
}

// unbindPurgeEnabled 读取清理开关（默认 true；未设置/解析失败均视为开启）。
func (s *Service) unbindPurgeEnabled(ctx context.Context) bool {
	if s.opt.Store == nil || s.opt.Store.Settings() == nil {
		return true
	}
	v, err := s.opt.Store.Settings().Get(ctx, SettingKeyUnbindPurgeLocal, "global")
	if err != nil || strings.TrimSpace(v) == "" {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(v), "false") && strings.TrimSpace(v) != "0"
}

// purgeLocalAfterUnbind 执行本地清理（清单内删除 + 未跟踪进回收站 + 空目录回收）。
//
// acc 用于写快照清单的来源指纹（driveId/alias，P0 十七轮）；可为 nil。
func (s *Service) purgeLocalAfterUnbind(ctx context.Context, root *model.SyncRoot,
	acc *model.Account, rows []model.SyncStateRow) UnbindCleanupReport {

	localRoot := root.LocalPath
	out := UnbindCleanupReport{Failed: []string{}, KeptRoot: true}
	if !localRootSafe(localRoot) {
		out.Skipped = true
		out.Reason = "本地路径为空或为卷根，拒绝清理"
		slog.Default().Warn("sync.unbind.purge_refused", "path", localRoot,
			"reason", out.Reason)
		return out
	}
	if fi, err := os.Stat(localRoot); err != nil || !fi.IsDir() {
		return out // 目录已不存在：无事可做
	}

	// 受管清单：rel → 是否目录。
	known := make(map[string]bool, len(rows))
	for i := range rows {
		rel := strings.TrimPrefix(filepath.ToSlash(rows[i].RelPath), "/")
		if rel == "" {
			continue
		}
		known[rel] = rows[i].IsDir
	}

	// ---- 3.1 清单内文件（含占位）：直接删除 ----
	for rel, isDir := range known {
		if isDir {
			continue
		}
		abs := localAbsOfRoot(localRoot, rel)
		if err := os.Remove(abs); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			out.Failed = append(out.Failed, rel)
			slog.Default().Warn("sync.unbind.purge_remove_failed", "path", rel, "err", err.Error())
			continue
		}
		out.Deleted++
	}

	// ---- 3.2 未跟踪文件：移入回收站（可恢复）----
	trashBase := filepath.Join(localRoot, unbindTrashDir,
		"unbind-"+time.Now().Format("20060102-150405"))
	// 快照清单（P0 十七轮）：必须在**移动第一个文件之前**落地，它是重绑时
	// "是否同源（同云盘路径 + 同账号）"的唯一依据。惰性创建：没有未跟踪文件
	// 时不留空回收站目录。写失败只 WARN，绝不阻断解绑。
	snapshotReady := false
	ensureSnapshot := func() error {
		if snapshotReady {
			return nil
		}
		if merr := os.MkdirAll(trashBase, 0o755); merr != nil {
			return merr
		}
		snapshotReady = true
		if werr := writeTrashSnapshotManifest(trashBase, root, acc); werr != nil {
			slog.Default().Warn("sync.unbind.snapshot_manifest_failed",
				"snapshot", trashBase, "err", werr.Error())
		}
		return nil
	}
	var untrackedDirs []string
	werr := filepath.WalkDir(localRoot, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 权限/占用：跳过该条，继续
		}
		rel, rerr := filepath.Rel(localRoot, abs)
		if rerr != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		// 回收站自身不参与（其内容即被清理对象）。
		if rel == unbindTrashDir || strings.HasPrefix(rel, unbindTrashDir+"/") {
			if d.IsDir() && rel == unbindTrashDir {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			untrackedDirs = append(untrackedDirs, rel)
			return nil
		}
		if _, managed := known[rel]; managed {
			return nil // 受管文件已在上一步处理
		}
		dst := filepath.Join(trashBase, filepath.FromSlash(rel))
		if serr := ensureSnapshot(); serr != nil {
			out.Failed = append(out.Failed, rel)
			slog.Default().Warn("sync.unbind.purge_snapshot_failed", "err", serr.Error())
			return nil
		}
		if merr := os.MkdirAll(filepath.Dir(dst), 0o755); merr != nil {
			out.Failed = append(out.Failed, rel)
			return nil
		}
		if merr := os.Rename(abs, dst); merr != nil {
			out.Failed = append(out.Failed, rel)
			slog.Default().Warn("sync.unbind.purge_move_failed", "path", rel, "err", merr.Error())
			return nil
		}
		out.Trashed++
		return nil
	})
	if werr != nil {
		slog.Default().Warn("sync.unbind.purge_walk_failed", "err", werr.Error())
	}

	// ---- 3.3 目录自底向上：只删空目录（根目录仅当已空）----
	dirs := make([]string, 0, len(known)+len(untrackedDirs))
	for rel, isDir := range known {
		if isDir {
			dirs = append(dirs, rel)
		}
	}
	dirs = append(dirs, untrackedDirs...)
	sort.Slice(dirs, func(i, j int) bool { // 深的先删
		return strings.Count(dirs[i], "/") > strings.Count(dirs[j], "/")
	})
	for _, rel := range dirs {
		abs := localAbsOfRoot(localRoot, rel)
		if err := os.Remove(abs); err != nil {
			// 非空/占用：保留并 WARN（绝不递归删除）。
			slog.Default().Warn("sync.unbind.purge_dir_kept", "path", rel, "err", err.Error())
		}
	}
	// 根目录：仅当已空才删（os.Remove 对非空目录本身就失败，天然安全）。
	if err := os.Remove(localRoot); err == nil {
		out.KeptRoot = false
	}
	_ = ctx
	return out
}

// localRootSafe 拒绝危险清理目标：空串、相对 "."、卷根（如 D:\ 或 /）。
func localRootSafe(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" || p == "." || p == string(filepath.Separator) {
		return false
	}
	clean := filepath.Clean(p)
	return clean != filepath.VolumeName(clean)+string(filepath.Separator)
}

// localAbsOfRoot 拼接同步盘根下的绝对路径。
func localAbsOfRoot(root, rel string) string {
	return filepath.Join(root, filepath.FromSlash(rel))
}
