// SPDX-License-Identifier: AGPL-3.0-or-later
// mkdir.go —— 建目录任务与"上传前确保父目录"（P0 十六轮）。
//
// 背景（实测）：
//   - 本地独有目录从来不上传（对账只计数不产任务）→ 用户建的空文件夹永远不同步；
//   - 上传 D:/Docs/经典阅读/*.txt 全部 CLOUD_NOT_FOUND：云端没有 经典阅读 目录，
//     引擎直接把驱动的 NOT_FOUND 当终态失败，且 failed 行之后也不重排。
package transport

import (
	"context"
	"strings"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// runMkdir 执行建目录任务（幂等：已存在视为成功）。
func (e *Engine) runMkdir(ctx context.Context, t *model.TransferTask) error {
	dst, err := model.ParseCloudPath(t.DstPath)
	if err != nil {
		return err
	}
	drv, err := e.opts.Drivers.Driver(ctx, t.AccountID)
	if err != nil {
		return err
	}
	parent, name, ok := splitCloudParent(dst)
	if !ok {
		return nil // 账号根自身：无操作
	}
	if _, merr := drv.Mkdir(ctx, parent, name); merr != nil && !isCloudAlreadyExists(ctx, drv, dst, merr) {
		return merr
	}
	return nil
}

// ensureCloudParents 逐级确保云端父目录存在（幂等；失败只告警不中断）。
//
// 用于上传前兜底：目录任务未先执行（乱序/历史任务/外部删除）时，上传仍能成功。
func (e *Engine) ensureCloudParents(ctx context.Context, t *model.TransferTask,
	dst model.CloudPath, drv driver.Driver) {

	rel := strings.Trim(dst.RelPath, "/")
	if rel == "" {
		return
	}
	segs := strings.Split(rel, "/")
	if len(segs) <= 1 {
		return // 文件在账号根下，无需建目录
	}
	for i := 1; i < len(segs); i++ {
		dir := dst
		dir.RelPath = strings.Join(segs[:i-1], "/")
		if _, err := drv.Mkdir(ctx, dir, segs[i-1]); err != nil && !isCloudAlreadyExists(ctx, drv, mkChild(dir, segs[i-1]), err) {
			e.opts.Logger.Warn("transport.ensure_parent_failed",
				"task", t.ID, "dir", segs[i-1], "err", err.Error())
		}
	}
}

// mkChild 返回 dir/name 的完整云端路径（用于 Stat 探活）。
func mkChild(dir model.CloudPath, name string) model.CloudPath {
	out := dir
	if out.RelPath == "" {
		out.RelPath = name
	} else {
		out.RelPath = out.RelPath + "/" + name
	}
	return out
}

// splitCloudParent 拆分"父目录 + 末段名"（RelPath 已规范化，'/' 分隔）。
func splitCloudParent(p model.CloudPath) (model.CloudPath, string, bool) {
	rel := strings.Trim(p.RelPath, "/")
	if rel == "" {
		return p, "", false
	}
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		parent := p
		parent.RelPath = rel[:i]
		return parent, rel[i+1:], true
	}
	parent := p
	parent.RelPath = ""
	return parent, rel, true
}

// isCloudAlreadyExists 判断"目录已存在"（幂等成功口径）。
//
// 两条判据：
//  1. 错误码本身就是 CONFLICT/保留名（mock、WebDAV 的实现）；
//  2. 错误文本含"已存在/冲突/exist"（天翼等云端各报各的，码表未必覆盖）。
//
// 两者都不成立时，再用 Stat 探活兜底：目录确实在云端且是目录 → 视为成功。
// 缺了这一步，重复建目录会被当成任务失败（重试 5 次后落 failed），
// 用户看到"本地新建的文件夹同步失败"——比不同步更糟。
func isCloudAlreadyExists(ctx context.Context, drv driver.Driver, p model.CloudPath, err error) bool {
	switch model.CodeOf(err) {
	case model.CodeCloudConflict, model.CodeParamNameReserved:
		return true
	}
	if msg := strings.ToLower(err.Error()); strings.Contains(msg, "exist") ||
		strings.Contains(err.Error(), "已存在") || strings.Contains(err.Error(), "冲突") {
		return true
	}
	e, serr := drv.Stat(ctx, p)
	return serr == nil && e != nil && e.IsDir
}
