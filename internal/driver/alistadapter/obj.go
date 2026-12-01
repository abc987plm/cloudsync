// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载 alist model.Obj ⇄ model.CloudEntry 的双向转换。
//
// 身份桥接的关键决策（适配层的核心难点）：
// alist 驱动识别文件有两种形态 —— 路径型（WebDAV/本地盘）与 ID 型
// （189 系列用云盘侧的文件夹 ID）。本项目驱动的稳定身份是**路径**
// （CloudPath.RelPath），因此：
//   - List/Stat 产出 CloudEntry 时，把 alist Obj 的 GetID() 存进
//     CloudEntry.CloudID（原始身份保真）；
//   - 后续 Link/Move/Remove 等需要 Obj 时，用 entryToObj 从 CloudID 重建；
//     CloudID 为空（路径型驱动没填 ID）时回落到路径本身 ——
//     对路径型驱动这正是它的 ID（上游约定 path 型驱动 ID=路径）。
//   - 目录对象统一用 dirObj 合成：路径与 ID 都填归一化后的路径。
package alistadapter

import (
	"path"
	"time"

	"github.com/cloudsync/drive/internal/model"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	alistutils "github.com/cloudsync/drive/third_party/alist/pkg/utils"
)

// msOrZero 把可能为零值的时间转成 Unix **毫秒**；零值统一返回 0。
//
// 单位口径：model.CloudEntry 的 Mtime/CreatedAt 契约为 Unix 毫秒
// （见 model/selfwrite.go、model/syncstate.go 的字段注释），对账侧
// reconcile.mtimeEqual 直接做毫秒差值比较（容差 2000ms），因此驱动层
// 必须产出毫秒 —— 若误用秒，数值小 1000 倍，差值恒超容差，对账将永远
// 判定"已变更"并持续重复传输。
//
// 零值口径：alist 的 Obj.ModTime()/CreateTime() 可能返回 time.Time{}
// （上游驱动没下发时间）。零值直接 UnixMilli() 会得到 -6795364578871
// 这样的巨大负数，既非"未知"也过不了任何容差比较；本项目以 0 表示
// "时间未知"（见 reconcile 的 `dirMtime != 0` 守卫），故此处统一归一。
func msOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// objToEntry 把 alist 条目转成云端条目。
//
// 哈希取值优先级 md5 > sha1 > sha256：国内云盘（天翼）下发 md5，
// 海外盘多下发 sha1/sha256；对上层而言 HashAlgo 已标注算法，无歧义。
func objToEntry(o alistmodel.Obj) model.CloudEntry {
	if o == nil {
		return model.CloudEntry{}
	}
	e := model.CloudEntry{
		Name:      o.GetName(),
		IsDir:     o.IsDir(),
		Size:      o.GetSize(),
		SizeKnown: true, // alist 的 Obj 必带 Size（0 表示真实为 0）
		Mtime:     msOrZero(o.ModTime()),
		CreatedAt: msOrZero(o.CreateTime()),
		CloudID:   o.GetID(),
	}
	hi := o.GetHash()
	for _, t := range []*alistutils.HashType{alistutils.MD5, alistutils.SHA1, alistutils.SHA256} {
		if v := hi.GetHash(t); v != "" {
			e.Hash = v
			e.HashAlgo = t.Name
			break
		}
	}
	return e
}

// entryToObj 从云端条目重建 alist Obj（Link/Move/Remove 等下游调用用）。
//
// rel 是归一化后的相对路径；CloudID 保真原始身份（见文件头注释）。
func entryToObj(e model.CloudEntry, rel string) *alistmodel.Object {
	id := e.CloudID
	if id == "" {
		id = normalizeRel(rel)
	}
	return &alistmodel.Object{
		ID:       id,
		Path:     normalizeRel(rel),
		Name:     e.Name,
		Size:     e.Size,
		IsFolder: e.IsDir,
	}
}

// dirObj 合成"目录"对象供 List/Mkdir/Move 的父目录参数使用。
//
// id 是**驱动侧真实 ID**（P0 九轮根因修复）：alist 驱动分两族——路径型
// （WebDAV：ID=路径）与 ID 型（189pc：根 = DefaultRoot "-11"，子目录 =
// 云盘数字 ID）。此前 ID 直接填路径，对 ID 型驱动必然 "InternalError"。
// 调用方必须先经 Adapter.resolveObjID 把相对路径解析为 ID 再传入。
func dirObj(rel, id string) *alistmodel.Object {
	p := normalizeRel(rel)
	name := path.Base(p)
	if p == "/" {
		name = "/"
	}
	if id == "" {
		id = p // 路径型驱动的兜底（resolveObjID 已保证此处对 ID 型驱动非空）
	}
	return &alistmodel.Object{
		ID:       id,
		Path:     p,
		Name:     name,
		IsFolder: true,
	}
}

// joinRelStr 把父目录路径（归一化形态 "/" 或 "/a/b"）与子名拼成新路径。
func joinRelStr(parentRel, name string) string {
	base := denormalizeRel(normalizeRel(parentRel))
	if base == "" {
		return name
	}
	return base + "/" + name
}

// joinRel 把父目录对象与子名拼成归一化相对路径。
func joinRel(dir alistmodel.Obj, name string) string {
	base := denormalizeRel(dir.GetPath())
	if base == "" {
		return name
	}
	return base + "/" + name
}

// normalizeRel 把本项目相对路径转成 alist 侧路径形态（"" → "/"）。
func normalizeRel(rel string) string {
	if rel == "" {
		return "/"
	}
	return rel
}

// denormalizeRel 把 alist 侧路径转回本项目相对路径形态（"/" → ""）。
func denormalizeRel(p string) string {
	if p == "/" {
		return ""
	}
	return p
}
