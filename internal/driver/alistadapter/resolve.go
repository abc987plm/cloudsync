// SPDX-License-Identifier: AGPL-3.0-or-later
// resolve.go —— 相对路径 → 驱动侧真实 ID 的解析（P0 九轮根因修复）。
//
// 背景：alist 驱动分两族——
//   - 路径型（WebDAV/本地）：Obj.ID 就是路径，DefaultRoot 为空；
//   - ID 型（189pc/阿里/百度…）：根目录 ID = Config().DefaultRoot（189pc 为
//     "-11"），子目录 ID = 云盘侧的数字/字符串 ID，**与路径无关**。
//
// 本项目驱动的稳定身份是路径（CloudPath.RelPath），因此适配层必须维护
// 「路径 → 驱动 ID」映射：否则把 "/" 当 folderId 传给 189pc 会得到
// "InternalError 系统错误"（P0 九轮实证）。
//
// 缓存策略：
//   - 根：Init 时写入 idByPath["/"] = rootID；
//   - 子项：每次 List 成功后把 (childRel → o.GetID()) 全量写回（主要来源，
//     浏览/对账本来就会列目录，缓存零额外成本）；
//   - 未命中：从根逐级 List 解析并顺带填充整条路径的缓存（深度上限
//     maxResolveDepth，防御环形/异常深的路径）；
//   - 失效：账号重新 Init（驱动实例重建）时整体清空——alist 驱动的 ID 在
//     会话重建后不保证稳定，宁可从根重解析，绝不复用旧 ID。
package alistadapter

import (
	"context"
	"strings"

	"github.com/cloudsync/drive/internal/model"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
)

// maxResolveDepth 是逐级解析的深度上限（同步盘路径深度极端上限，防环）。
const maxResolveDepth = 64

// resolveObjID 把归一化相对路径解析为驱动侧 ID。
//
// 路径型驱动（rootID 为空）直接返回路径本身（旧行为，WebDAV 不受影响）；
// ID 型驱动：根返回 DefaultRoot，子路径先查缓存，未命中逐级 List 解析。
func (a *Adapter) resolveObjID(ctx context.Context, rel string) (string, error) {
	p := normalizeRel(rel)
	a.mu.RLock()
	id, hit := a.idByPath[p]
	drv := a.drv
	rootID := a.rootID
	a.mu.RUnlock()
	if hit {
		return id, nil
	}
	if drv == nil || rootID == "" {
		return p, nil // 路径型驱动：ID=路径（保持旧语义）
	}
	if p == "/" {
		return rootID, nil // 理论上已在缓存，双保险
	}

	// 从根逐级解析：List(祖先) → 按名匹配 → 下钻。
	cur := "/"
	segs := splitRelSegments(p)
	for i, seg := range segs {
		if i >= maxResolveDepth {
			return "", model.E(model.CodeSysInternal,
				"路径解析超过深度上限 %d: %q", maxResolveDepth, p)
		}
		curID, ok := a.cachedID(cur)
		if !ok {
			return "", model.E(model.CodeSysInternal, "路径解析内部错误：祖先 %q 无 ID", cur)
		}
		objs, err := drv.List(ctx, dirObj(cur, curID), alistmodel.ListArgs{})
		if err != nil {
			return "", mapError("resolve", err)
		}
		a.cacheChildren(cur, objs)
		nextID, found := a.cachedID(joinRelStr(cur, seg))
		if !found {
			return "", model.E(model.CodeCloudNotFound, "云端路径不存在: %q", p)
		}
		if i == len(segs)-1 {
			return nextID, nil
		}
		cur = joinRelStr(cur, seg)
	}
	return rootID, nil
}

// makeDirObj 构造带真实 ID 的目录对象。
func (a *Adapter) makeDirObj(ctx context.Context, rel string) (*alistmodel.Object, error) {
	id, err := a.resolveObjID(ctx, rel)
	if err != nil {
		return nil, err
	}
	return dirObj(rel, id), nil
}

// makeObj 构造带真实 ID 的通用对象（文件/目录均可，Move/Rename/Copy/Delete 源用）。
func (a *Adapter) makeObj(ctx context.Context, rel string) (*alistmodel.Object, error) {
	id, err := a.resolveObjID(ctx, rel)
	if err != nil {
		return nil, err
	}
	p := normalizeRel(rel)
	name := p
	if i := strings.LastIndex(p, "/"); i >= 0 {
		name = p[i+1:]
	}
	if name == "" {
		name = "/"
	}
	return &alistmodel.Object{ID: id, Path: p, Name: name}, nil
}

// cachedID 读取路径缓存。
func (a *Adapter) cachedID(rel string) (string, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	id, ok := a.idByPath[normalizeRel(rel)]
	return id, ok
}

// cacheID 写入单条路径缓存（空 ID 忽略：路径型驱动的子项 ID 可能就是路径）。
func (a *Adapter) cacheID(rel, id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.idByPath == nil {
		a.idByPath = make(map[string]string, 8)
	}
	a.idByPath[normalizeRel(rel)] = id
}

// cacheChildren 把一次目录列举的全部子项写入缓存（List 成功后调用）。
func (a *Adapter) cacheChildren(parentRel string, objs []alistmodel.Obj) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.idByPath == nil {
		a.idByPath = make(map[string]string, len(objs))
	}
	for _, o := range objs {
		if o == nil || o.GetID() == "" {
			continue
		}
		a.idByPath[normalizeRel(joinRelStr(parentRel, o.GetName()))] = o.GetID()
	}
}

// splitRelSegments 把归一化路径拆成段（"/" → 空；"/a/b" → [a b]）。
func splitRelSegments(rel string) []string {
	p := normalizeRel(rel)
	if p == "/" {
		return nil
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	out := parts[:0]
	for _, seg := range parts {
		if seg != "" && seg != "." {
			out = append(out, seg)
		}
	}
	return out
}

// renameCacheEntry 处理重命名/移动后的缓存迁移：源路径条目沿用其 ID 迁到新路径
// （同一次会话内 ID 不变）；目标侧新条目无 ID 时不写（下次 List 自然补齐）。
func (a *Adapter) renameCacheEntry(srcRel string, to model.CloudPath) {
	srcKey := normalizeRel(srcRel)
	dstKey := normalizeRel(to.CloudString())
	a.mu.Lock()
	defer a.mu.Unlock()
	if id, ok := a.idByPath[srcKey]; ok {
		a.idByPath[dstKey] = id
		delete(a.idByPath, srcKey)
	}
	delete(a.idByPath, srcKey)
}

// forgetCacheEntry 删除缓存条目（Delete 成功后）。
func (a *Adapter) forgetCacheEntry(rel string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.idByPath, normalizeRel(rel))
}
