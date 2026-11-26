// SPDX-License-Identifier: AGPL-3.0-or-later
// trashrestore.go —— 重绑同一云盘路径时恢复解绑回收站快照（P0 十七轮）。
//
// 背景：解绑时未跟踪文件被移入 <LocalPath>\.cloudsync-trash\unbind-<ts>\
// （见 unbind.go，可恢复）。此前这些文件再也没有回来过——用户解绑重绑后
// 发现自己的文件"消失"。
//
// 安全边界（用户已裁决，硬约束）：
//   - **只在重绑"同一个云盘路径"且"同一个账号（driveId 相同）"时恢复**；
//   - 云盘路径不同 → 一个文件都不动（第 11 轮的数据污染事故：旧文件被灌进
//     新云盘，云端出现一堆用户没上传过的文件）；
//   - 清单缺失/解析失败/账号不可用 → 一律按"不同源"处理（保守优先）；
//   - 只删空目录（os.Remove 逐个），**严禁 RemoveAll**。
//
// 恢复冲突规则：
//   - 目标不存在 → 直接落地（跨卷 rename 失败退化 copy+remove）；
//   - 目标存在、同为常规文件、尺寸相同 → 认定"云端已有一份"，删快照副本；
//   - 尺寸不同 / 目标是目录 → 改名 name (restored).ext、再 name (restored 2).ext。
//
// 单文件失败只记 Failed 不中断（恢复是尽力而为，不能卡住建盘）。
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// SettingKeyRestoreTrashOnRebind 是"重绑同一云盘路径时恢复回收站快照"开关
// （默认 true）。与 SettingKeyUnbindPurgeLocal 同族：都是解绑/重绑的本地
// 文件安全开关，关闭后重绑不动回收站（快照保留在本地等人工处理）。
const SettingKeyRestoreTrashOnRebind = "sync.restore_trash_on_rebind"

// trashSnapshotManifest 是快照目录内的清单文件名（记录快照来源）。
const trashSnapshotManifest = ".cloudsync-snapshot.json"

// trashSnapshotVersion 是清单格式版本（v2：增加 accountId 账号身份）。
const trashSnapshotVersion = 2

// trashSnapshotLegacyVersion 是仍可读取的旧版本（v1：只有 driveId，无账号身份）。
const trashSnapshotLegacyVersion = 1

// RestoreReport 是重绑恢复结果（openapi `localRestore` 字段）。
type RestoreReport struct {
	// Restored 是恢复到同步盘根下的文件数。
	Restored int `json:"restored"`
	// SkippedSame 是"目标已存在且尺寸相同"而丢弃快照副本的文件数。
	SkippedSame int `json:"skippedSame"`
	// Renamed 是"目标已存在但不同"改名落地（name (restored).ext）的文件数。
	Renamed int `json:"renamed"`
	// Failed 是恢复失败的相对路径清单（已尽力，不中断）。
	Failed []string `json:"failed"`
	// Skipped 表示本次未做恢复（开关关闭/路径不安全/非同源/无快照）。
	Skipped bool `json:"skipped"`
	// Reason 是 Skipped 的原因（诊断用，见下方 reasonXxx 常量）。
	Reason string `json:"reason"`
}

// Skipped 原因（openapi localRestore.reason 的取值域）。
const (
	// reasonUnsafeLocalRoot 本地根为空/卷根：拒绝操作（复用 unbind 护栏）。
	reasonUnsafeLocalRoot = "unsafe_local_root"
	// reasonDisabled 设置项 sync.restore_trash_on_rebind 已关闭。
	reasonDisabled = "disabled"
	// reasonNoSnapshot 回收站里没有 unbind-* 快照目录。
	reasonNoSnapshot = "no_snapshot"
	// reasonManifestMissing 快照内清单缺失/不可解析（无法判定同源）。
	reasonManifestMissing = "manifest_missing"
	// reasonDifferentCloud 清单记录的云盘路径（或同一账号下的驱动目标）与本次
	// 重绑不同 → 拒绝恢复。
	reasonDifferentCloud = "different_cloud_path"
	// reasonDifferentAccount 清单记录的**账号身份**（accountId）与本次重绑的
	// 账号不同 → 拒绝恢复（P1 十七轮：driveId 只是驱动类型，天翼双账号同属
	// 189，仅比 driveId 会让 A 账号的旧文件灌进 B 账号的云端）。
	reasonDifferentAccount = "different_account"
	// reasonAccountUnavailable 账号读取失败 → 无法证明同源 → 拒绝恢复。
	reasonAccountUnavailable = "account_unavailable"
)

// trashSnapshotManifestData 是 .cloudsync-snapshot.json 的结构。
//
// 字段是"快照来源指纹"：恢复时逐项比对，任何一项不符都不恢复。
//
// 版本演进：
//   - v1：只有 cloudRelPath/driveId/alias/localPath。driveId 是**驱动类型**
//     （189/aliyun/mock），无法区分同驱动的不同账号 → 恢复时只能退回比
//     driveId，并打 WARN sync.restore.legacy_manifest。
//   - v2（P1 十七轮）：增加 accountId（账号身份，同源判定主键）。
type trashSnapshotManifestData struct {
	// Version 是清单格式版本（当前写 v2；读取兼容 v1）。
	Version int `json:"version"`
	// At 是快照创建时刻（RFC3339）。
	At string `json:"at"`
	// AccountID 是解绑时账号的 **ID**（v2 起；同源判定主键）。
	AccountID string `json:"accountId"`
	// CloudRelPath 是解绑时该同步盘的云端相对路径（同源判定主键）。
	CloudRelPath string `json:"cloudRelPath"`
	// DriveID 是解绑时账号的驱动 ID（驱动类型，189/aliyun/mock；v1 时代被
	// 误当作账号身份，v2 起降级为"同一账号下的驱动目标"校验）。
	DriveID string `json:"driveId"`
	// Alias 是解绑时账号别名（仅诊断/日志用）。
	Alias string `json:"alias"`
	// LocalPath 是解绑时的本地根（仅诊断用，不参与判定——重绑可换盘符）。
	LocalPath string `json:"localPath"`
}

// RestoreTrashSnapshot 在"建盘/重绑"时恢复同一云盘路径的历史回收站快照。
//
// 调用时机：POST /sync-roots 落库成功后、首次对账与实时监听之前（同步执行），
// 这样恢复出来的文件会被随后的全量对账当作"仅本地"正常上传。
// 返回的 report 恒非 nil（handler 直接回显），error 仅用于"参数非法"这类
// 调用方错误（IO 类问题一律落进 Failed/Reason，不阻断建盘）。
func (s *Service) RestoreTrashSnapshot(ctx context.Context, root *model.SyncRoot) (*RestoreReport, error) {
	rep := &RestoreReport{Failed: []string{}}
	if root == nil {
		return rep, model.E(model.CodeParamInvalid, "service: 恢复回收站需要同步盘")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// ---- 1. 护栏：与解绑清理同一套（空/卷根一律拒绝）----
	if !localRootSafe(root.LocalPath) {
		rep.Skipped = true
		rep.Reason = reasonUnsafeLocalRoot
		slog.Default().Warn("sync.restore.refused", "path", root.LocalPath, "reason", rep.Reason)
		return rep, nil
	}

	// ---- 2. 开关（默认 true；关闭后快照原地保留，等人工处理）----
	if !s.restoreTrashEnabled(ctx) {
		rep.Skipped = true
		rep.Reason = reasonDisabled
		return rep, nil
	}

	// ---- 3+4. 从新到旧找"最新且同源"的快照 ----
	// 只取最新一个会漏恢复：若最新快照属于另一云盘，同源的旧快照永远回不来
	// （用户体感"文件回不来"）。因此逐个探测，取第一个同源的。
	trashBase := filepath.Join(root.LocalPath, unbindTrashDir)
	dirs, ok := listTrashSnapshots(trashBase)
	if !ok {
		rep.Skipped = true
		rep.Reason = reasonNoSnapshot
		return rep, nil
	}
	snapshotDir, reason := pickSameOriginSnapshot(ctx, s, root, dirs)
	if snapshotDir == "" {
		// 都不匹配：按**最新那个**快照的原因上报（诊断上最有信息量）。
		rep.Skipped = true
		rep.Reason = reason
		slog.Default().Info("sync.restore.not_same_origin",
			"root", root.ID, "trash", trashBase, "snapshots", len(dirs),
			"reason", reason, "root_cloud", root.CloudRelPath,
			"root_account", root.AccountID)
		return rep, nil
	}

	// ---- 5. 逐文件恢复（单条失败不中断）----
	s.restoreSnapshotFiles(root, snapshotDir, rep)

	// ---- 6. 收尾：快照被完全消费 → 删清单 + 只删空目录；否则原地保留 ----
	// 保留语义：有文件没恢复成功（Failed）时清单必须留着，否则剩余文件
	// 下次就成了"manifest_missing"，永远救不回来。
	if snapshotDrained(snapshotDir) {
		_ = os.Remove(filepath.Join(snapshotDir, trashSnapshotManifest))
		pruneEmptyDirs(snapshotDir)
	} else if len(rep.Failed) > 0 {
		slog.Default().Warn("sync.restore.snapshot_kept",
			"root", root.ID, "snapshot", snapshotDir,
			"msg", "部分文件未能恢复，快照原地保留（files 仍可手工取回）")
	}
	slog.Default().Info("sync.restore.done",
		"root", root.ID, "snapshot", snapshotDir,
		"restored", rep.Restored, "skipped_same", rep.SkippedSame,
		"renamed", rep.Renamed, "failed", len(rep.Failed))
	return rep, nil
}

// restoreTrashEnabled 读取恢复开关（默认 true；未设置/解析失败均视为开启）。
func (s *Service) restoreTrashEnabled(ctx context.Context) bool {
	if s.opt.Store == nil || s.opt.Store.Settings() == nil {
		return true
	}
	v, err := s.opt.Store.Settings().Get(ctx, SettingKeyRestoreTrashOnRebind, "global")
	if err != nil || strings.TrimSpace(v) == "" {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(v), "false") && strings.TrimSpace(v) != "0"
}

// listTrashSnapshots 返回回收站下所有 unbind-* 快照目录，**从新到旧**排序
// （unbind-<ts> 名字字典序即时间序，倒序即最新在前）。
func listTrashSnapshots(trashBase string) ([]string, bool) {
	entries, err := os.ReadDir(trashBase)
	if err != nil {
		return nil, false
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "unbind-") {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return nil, false
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	dirs := make([]string, 0, len(names))
	for _, n := range names {
		dirs = append(dirs, filepath.Join(trashBase, n))
	}
	return dirs, true
}

// pickSameOriginSnapshot 从新到旧挑第一个"同源"快照，返回其目录。
//
// 都不匹配时返回 ("", 原因)，原因是**最新那个**快照的判定结论（诊断上最有
// 信息量：用户最近一次解绑的是谁）。清单缺失/损坏的快照跳过继续探测。
func pickSameOriginSnapshot(ctx context.Context, s *Service, root *model.SyncRoot,
	dirs []string) (string, string) {

	newestReason := ""
	for _, dir := range dirs {
		manifest, merr := readTrashSnapshotManifest(dir)
		if merr != nil {
			if newestReason == "" {
				newestReason = reasonManifestMissing
				slog.Default().Warn("sync.restore.manifest_unusable",
					"snapshot", dir, "err", merr.Error())
			}
			continue
		}
		if reason := mismatchReason(ctx, s, root, manifest); reason != "" {
			if newestReason == "" {
				newestReason = reason
			}
			continue
		}
		return dir, ""
	}
	if newestReason == "" {
		newestReason = reasonManifestMissing
	}
	return "", newestReason
}

// readTrashSnapshotManifest 读取并解析快照清单（兼容 v1/v2）。
func readTrashSnapshotManifest(snapshotDir string) (*trashSnapshotManifestData, error) {
	raw, err := os.ReadFile(filepath.Join(snapshotDir, trashSnapshotManifest))
	if err != nil {
		return nil, err
	}
	var m trashSnapshotManifestData
	if uerr := json.Unmarshal(raw, &m); uerr != nil {
		return nil, uerr
	}
	if m.Version != trashSnapshotVersion && m.Version != trashSnapshotLegacyVersion {
		return nil, fmt.Errorf("快照清单版本不支持: %d", m.Version)
	}
	if strings.TrimSpace(m.CloudRelPath) == "" && strings.TrimSpace(m.DriveID) == "" &&
		strings.TrimSpace(m.AccountID) == "" {
		return nil, errors.New("快照清单缺少来源字段")
	}
	return &m, nil
}

// mismatchReason 判定快照是否与本次重绑同源；同源返回 ""。
//
// 判定口径（保守优先：任何不确定都视为不同源）：
//  1. cloudRelPath 必须一致（规范化后逐字节比较）——防重绑到不同云目录；
//  2. 清单有 accountId（v2）时按**账号身份**判定——driveId 只是驱动类型，
//     天翼双账号同属 189，只比 driveId 会让 A 账号的旧文件灌进 B 账号；
//  3. 同一账号下 driveId 也必须一致（换了驱动目标 = 换了云端）；
//  4. v1 旧清单没有 accountId → 退回比 driveId，且必须 WARN 留痕；
//  5. 账号读取失败 → 无法证明同源 → 拒绝。
func mismatchReason(ctx context.Context, s *Service, root *model.SyncRoot,
	manifest *trashSnapshotManifestData) string {

	// ① 云盘路径。
	if normalizeSnapshotRelPath(manifest.CloudRelPath) != normalizeSnapshotRelPath(root.CloudRelPath) {
		return reasonDifferentCloud
	}
	mAcc := strings.TrimSpace(manifest.AccountID)
	legacy := mAcc == ""
	if legacy {
		// v1 清单：无法校验账号身份。
		slog.Default().Warn("sync.restore.legacy_manifest",
			"root", root.ID, "snapshot_cloud", manifest.CloudRelPath,
			"manifest_drive", manifest.DriveID,
			"msg", "v1 旧快照无法校验账号，退回仅比 driveId，存在跨账号恢复风险")
	} else if mAcc != strings.TrimSpace(root.AccountID) {
		// ② 账号身份不符：零移动（第 11 轮数据污染护栏）。
		return reasonDifferentAccount
	}

	// ③/④ driveId（当前账号的驱动类型）比对。
	if s.opt.Store == nil || s.opt.Store.Accounts() == nil {
		return reasonAccountUnavailable
	}
	acc, err := s.opt.Store.Accounts().Get(ctx, root.AccountID)
	if err != nil || acc == nil {
		return reasonAccountUnavailable
	}
	mDrive := strings.TrimSpace(manifest.DriveID)
	if mDrive == "" {
		return "" // 老清单没记 driveId：云路径 + 账号已一致，放行
	}
	if mDrive != strings.TrimSpace(acc.DriveID) {
		if legacy {
			// v1 时代 driveId 被当作身份：不符视为"换了账号/驱动"。
			return reasonDifferentAccount
		}
		// v2：账号相同但驱动目标不同（同一账号被改绑到别的后端）→ 不同云端。
		return reasonDifferentCloud
	}
	return ""
}

// normalizeSnapshotRelPath 规范化云端相对路径用于比较（去首尾斜杠、折叠重复
// 斜杠）。**不做大小写折叠**：大小写不同的路径在远端可能是不同目录，保守跳过。
func normalizeSnapshotRelPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.Trim(p, "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return p
}

// restoreSnapshotFiles 遍历快照目录把文件恢复到同步盘根下。
func (s *Service) restoreSnapshotFiles(root *model.SyncRoot, snapshotDir string,
	rep *RestoreReport) {

	manifestAbs := filepath.Join(snapshotDir, trashSnapshotManifest)
	werr := filepath.WalkDir(snapshotDir, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 权限/占用：跳过该条，继续
		}
		if d.IsDir() {
			return nil // 目录由恢复文件时按需重建；清理阶段统一回收空目录
		}
		if abs == manifestAbs {
			return nil // 清单自身不恢复
		}
		rel, rerr := filepath.Rel(snapshotDir, abs)
		if rerr != nil || rel == "." {
			return nil
		}
		src := abs
		dst := filepath.Join(root.LocalPath, rel)
		s.restoreOne(src, dst, filepath.ToSlash(rel), rep)
		return nil
	})
	if werr != nil {
		slog.Default().Warn("sync.restore.walk_failed", "root", root.ID, "err", werr.Error())
	}
}

// restoreOne 恢复单个文件（按冲突规则决定落地方式），失败只记 Failed。
func (s *Service) restoreOne(src, dst, rel string, rep *RestoreReport) {
	srcInfo, serr := os.Stat(src)
	if serr != nil || srcInfo.IsDir() {
		rep.Failed = append(rep.Failed, rel)
		return
	}
	// 目标不存在（或路径中断）→ 直接落地。
	if _, derr := os.Stat(dst); derr != nil {
		if !os.IsNotExist(derr) {
			// 父路径被文件占用等异常：保守计入失败，不动任何东西。
			rep.Failed = append(rep.Failed, rel)
			slog.Default().Warn("sync.restore.stat_failed", "path", rel, "err", derr.Error())
			return
		}
		if merr := os.MkdirAll(filepath.Dir(dst), 0o755); merr != nil {
			rep.Failed = append(rep.Failed, rel)
			slog.Default().Warn("sync.restore.mkdir_failed", "path", rel, "err", merr.Error())
			return
		}
		if merr := moveFileIntoPlace(src, dst); merr != nil {
			rep.Failed = append(rep.Failed, rel)
			slog.Default().Warn("sync.restore.move_failed", "path", rel, "err", merr.Error())
			return
		}
		rep.Restored++
		return
	}

	// 目标已存在：尺寸相同且同为常规文件 → 认为云端已有同一份，丢弃快照副本。
	dstInfo, derr := os.Stat(dst)
	if derr == nil && !dstInfo.IsDir() && dstInfo.Mode().IsRegular() &&
		dstInfo.Size() == srcInfo.Size() {
		if rerr := os.Remove(src); rerr != nil {
			rep.Failed = append(rep.Failed, rel)
			slog.Default().Warn("sync.restore.drop_same_failed", "path", rel, "err", rerr.Error())
			return
		}
		rep.SkippedSame++
		return
	}

	// 目标存在但内容/类型不同 → 改名落地（绝不覆盖既有文件）。
	alt := uniqueRestoredName(dst)
	if merr := os.MkdirAll(filepath.Dir(alt), 0o755); merr != nil {
		rep.Failed = append(rep.Failed, rel)
		slog.Default().Warn("sync.restore.mkdir_failed", "path", rel, "err", merr.Error())
		return
	}
	if merr := moveFileIntoPlace(src, alt); merr != nil {
		rep.Failed = append(rep.Failed, rel)
		slog.Default().Warn("sync.restore.rename_failed", "path", rel, "err", merr.Error())
		return
	}
	rep.Renamed++
}

// uniqueRestoredName 生成不冲突的 "name (restored).ext" / "name (restored N).ext"。
func uniqueRestoredName(dst string) string {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	candidate := filepath.Join(dir, stem+" (restored)"+ext)
	for i := 2; ; i++ {
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
		candidate = filepath.Join(dir, stem+" (restored "+strconv.Itoa(i)+")"+ext)
	}
}

// moveFileIntoPlace 先试 rename（同卷最快），失败（跨卷/占用）退化 copy+remove。
func moveFileIntoPlace(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFileTo(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

// copyFileTo 复制文件内容与权限（跨卷退化的安全实现）。
func copyFileTo(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, serr := in.Stat()
	if serr != nil {
		return serr
	}
	out, cerr := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if cerr != nil {
		return cerr
	}
	if _, cpErr := io.Copy(out, in); cpErr != nil {
		_ = out.Close()
		_ = os.Remove(dst) // 半成品不留（同名文件下次恢复会撞车）
		return cpErr
	}
	return out.Close()
}

// snapshotDrained 判断快照里是否已没有待恢复文件（清单自身不算）。
func snapshotDrained(snapshotDir string) bool {
	manifestAbs := filepath.Join(snapshotDir, trashSnapshotManifest)
	drained := true
	_ = filepath.WalkDir(snapshotDir, func(abs string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || abs == manifestAbs {
			return nil
		}
		drained = false
		return fs.SkipAll
	})
	return drained
}

// pruneEmptyDirs 自底向上删除空目录（含 snapshotDir 本身与其父回收站目录）。
//
// **绝不递归删除**：os.Remove 对非空目录天然失败，失败即保留。
func pruneEmptyDirs(snapshotDir string) {
	var dirs []string
	_ = filepath.WalkDir(snapshotDir, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, abs)
		}
		return nil
	})
	sort.Slice(dirs, func(i, j int) bool { // 深的先删
		return strings.Count(dirs[i], string(filepath.Separator)) >
			strings.Count(dirs[j], string(filepath.Separator))
	})
	for _, d := range dirs {
		_ = os.Remove(d)
	}
	// 回收站目录本身：仅当已空才删（os.Remove 对非空目录失败，安全）。
	trashBase := filepath.Dir(snapshotDir)
	if filepath.Base(trashBase) == unbindTrashDir {
		_ = os.Remove(trashBase)
	}
}

// writeTrashSnapshotManifest 在快照目录写来源清单（解绑时调用）。
//
// 失败只返回错误由调用方 WARN——**绝不**因为写不了清单而阻断解绑
// （文件已经要被移入回收站，清单缺失只影响"能否自动恢复"）。
func writeTrashSnapshotManifest(snapshotDir string, root *model.SyncRoot, acc *model.Account) error {
	m := trashSnapshotManifestData{
		Version:      trashSnapshotVersion,
		At:           time.Now().Format(time.RFC3339),
		CloudRelPath: normalizeSnapshotRelPath(root.CloudRelPath),
		LocalPath:    root.LocalPath,
	}
	if acc != nil {
		m.AccountID = acc.ID
		m.DriveID = acc.DriveID
		m.Alias = acc.Alias
	}
	// 账号身份缺失时清单**不能**算 v2：恢复端会按 v1 语义退回只比 driveId，
	// 并告警"无法校验账号"。这里显式降级，避免写出"看起来是 v2、实则无身份"
	// 的清单。
	if m.AccountID == "" {
		m.Version = trashSnapshotLegacyVersion
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(snapshotDir, trashSnapshotManifest), raw, 0o644)
}
