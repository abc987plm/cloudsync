// 本文件承载假驱动的"元数据与结构变更"方法（List/Stat/Delta/Mkdir/Move/Copy/Delete）。

package mock

import (
	"context"
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"sort"
	"strings"
)

func (d *Driver) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	if err := d.inject(ctx, "List"); err != nil {
		return nil, err
	}
	prefix := dir.RelPath
	if prefix != "" {
		prefix += "/"
	}
	d.mu.RLock()
	names := make([]string, 0, 32)
	for path, e := range d.entries {
		if path == dir.RelPath {
			continue
		}
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := path[len(prefix):]
		if rest == "" || strings.Contains(rest, "/") {
			continue // 只要直接子项
		}
		if e.ent.IsTrashed {
			continue
		}
		names = append(names, rest)
	}
	children := make([]model.CloudEntry, 0, len(names))
	for _, name := range names {
		e := d.entries[prefix+name]
		if e == nil {
			continue
		}
		if page.Cursor != "" && name <= page.Cursor {
			continue
		}
		children = append(children, e.ent)
	}
	d.mu.RUnlock()

	sort.Slice(children, func(i, j int) bool {
		if children[i].IsDir != children[j].IsDir {
			return children[i].IsDir
		}
		return children[i].Name < children[j].Name
	})
	limit := page.NormalizeLimit()
	res := &model.ListResult{Total: -1}
	if len(children) > limit {
		res.Entries = children[:limit]
		res.NextCursor = children[limit-1].Name
		res.HasMore = true
	} else {
		res.Entries = children
	}
	return res, nil
}

// Stat 实现 driver.Driver。
func (d *Driver) Stat(ctx context.Context, p model.CloudPath) (*model.CloudEntry, error) {
	if err := d.inject(ctx, "Stat"); err != nil {
		return nil, err
	}
	d.mu.RLock()
	e, ok := d.entries[p.RelPath]
	d.mu.RUnlock()
	if !ok || e.ent.IsTrashed {
		return nil, model.E(model.CodeCloudNotFound, "mock: 不存在 %s", p.RelPath)
	}
	cp := e.ent
	return &cp, nil
}

// Delta 实现 driver.Driver：mock 不支持增量，返回 ErrUnsupported（验证降级路径）。
func (d *Driver) Delta(ctx context.Context, cursor model.DeltaCursor, budget model.DeltaBudget) (*model.DeltaResult, error) {
	if err := d.inject(ctx, "Delta"); err != nil {
		return nil, err
	}
	return nil, model.ErrUnsupported
}

// Mkdir 实现 driver.Driver。
func (d *Driver) Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error) {
	if err := d.inject(ctx, "Mkdir"); err != nil {
		return nil, err
	}
	if err := model.ValidateLocalName(name); err != nil {
		return nil, err
	}
	rel := joinRel(dir.RelPath, name)
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.entries[rel]; exists {
		return nil, model.E(model.CodeCloudConflict, "mock: 目录已存在 %s", rel)
	}
	ent := &model.CloudEntry{
		Name: name, IsDir: true, SizeKnown: true,
		Mtime: d.now().UnixMilli(), CloudID: "id:" + rel,
	}
	d.entries[rel] = &entry{ent: *ent}
	cp := *ent
	return &cp, nil
}

// Move 实现 driver.Driver（含子树重写）。
func (d *Driver) Move(ctx context.Context, from, to model.CloudPath) error {
	if err := d.inject(ctx, "Move"); err != nil {
		return err
	}
	return d.relocate(from.RelPath, to.RelPath, false)
}

// Copy 实现 driver.Driver（含子树复制）。
func (d *Driver) Copy(ctx context.Context, from, to model.CloudPath) error {
	if err := d.inject(ctx, "Copy"); err != nil {
		return err
	}
	return d.relocate(from.RelPath, to.RelPath, true)
}

// relocate 实现移动/复制的共同逻辑（含整棵子树的重写）。
func (d *Driver) relocate(from, to string, copyMode bool) error {
	if from == to {
		return model.E(model.CodeParamInvalid, "mock: 源与目标相同")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.entries[from]; !ok {
		return model.E(model.CodeCloudNotFound, "mock: 不存在 %s", from)
	}
	if _, exists := d.entries[to]; exists && !copyMode {
		return model.E(model.CodeCloudConflict, "mock: 目标已存在 %s", to)
	}
	prefix := from + "/"
	// 先快照子树，避免边遍历边改 map。
	type pair struct {
		src string
		dst string
		e   *entry
	}
	subtree := make([]pair, 0, 8)
	for path, e := range d.entries {
		switch {
		case path == from:
			subtree = append(subtree, pair{src: path, dst: to, e: e})
		case strings.HasPrefix(path, prefix):
			subtree = append(subtree, pair{src: path, dst: to + "/" + path[len(prefix):], e: e})
		}
	}
	if len(subtree) == 0 {
		return model.E(model.CodeCloudNotFound, "mock: 不存在 %s", from)
	}
	if !copyMode {
		for _, p := range subtree {
			delete(d.entries, p.src)
		}
	}
	for _, p := range subtree {
		var content []byte
		if p.e.content != nil {
			content = append([]byte(nil), p.e.content...)
		}
		ent := p.e.ent
		ent.Name = baseName(p.dst)
		ent.CloudID = "id:" + p.dst
		d.entries[p.dst] = &entry{ent: ent, content: content}
	}
	return nil
}

// Delete 实现 driver.Driver。
func (d *Driver) Delete(ctx context.Context, p model.CloudPath, opts driver.DeleteOptions) error {
	if err := d.inject(ctx, "Delete"); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.entries[p.RelPath]; !ok {
		return model.E(model.CodeCloudNotFound, "mock: 不存在 %s", p.RelPath)
	}
	prefix := p.RelPath + "/"
	if opts.Trash && d.caps.SupportsTrash {
		// 进回收站：保留条目但标记 is_trashed，List 会跳过。
		for path, e := range d.entries {
			if path == p.RelPath || strings.HasPrefix(path, prefix) {
				e.ent.IsTrashed = true
			}
		}
		return nil
	}
	for path := range d.entries {
		if path == p.RelPath || strings.HasPrefix(path, prefix) {
			delete(d.entries, path)
		}
	}
	return nil
}

// Upload 实现 driver.Driver（整文件上传）。
