// 本文件承载 WebDAV 的元数据与结构变更（List/Stat/Delta/Mkdir/Move/Copy/Delete）。
//
// 路径换算的唯一入口是 cloudRel：虚拟路径（带空间段、段已转义）→ WebDAV 的
// 账号内相对路径（未转义）。所有方法都只认这一种形态，避免"有的方法转义、
// 有的方法不转义"这种最难查的 bug。

package webdav

import (
	"context"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// requireClient 返回已初始化的客户端。
func (d *Driver) requireClient() (*client, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.cli == nil {
		return nil, model.E(model.CodeSysInvalidState, "WebDAV 驱动尚未 Init")
	}
	return d.cli, nil
}

// cloudRel 把虚拟路径换算成"账号内相对路径（未转义）"。
//
// 空间段处理：单空间驱动的第 3 段就是空间段（"根目录"），必须剥掉；
// 若第 3 段不是空间段（调用方直接用 Join 拼了不含空间段的路径），
// 则整条路径就是空间内路径 —— 这种容错让驱动能被更下层直接使用而不炸。
func cloudRel(p model.CloudPath) (string, error) {
	segs := p.Segments()
	if len(segs) == 0 {
		return "", nil
	}
	space := DefaultSpace().PathSegment
	if segs[0] != space && segs[0] != SpaceRootID {
		return model.UnescapePath(p.RelPath)
	}
	if len(segs) == 1 {
		return "", nil
	}
	return model.UnescapePath(strings.Join(segs[1:], model.PathSeparator))
}

// decodeSegment 把（可能已转义的）路径段还原成云端真实名。
//
// 容错设计：driver.Driver 的 name 参数在 v2 契约里没写明是"转义段"还是"真实名"
// （mock 驱动按转义段处理）。这里先按转义段解，解不开就当真实名用 ——
// 两种调用方都能工作，且不会因为名字里有个孤立的 '%' 就整个失败。
func decodeSegment(seg string) string {
	if raw, err := model.UnescapeSegment(seg); err == nil {
		return raw
	}
	return seg
}

// joinRel 拼接相对路径（parent 为空时直接返回 name）。
func joinRel(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

// sortKeyOf 生成列表排序/游标键：目录在前，同名时按自然序。
//
// 用"单字符串键"而不是结构体比较，是为了能直接当游标用（可比较、可序列化）。
func sortKeyOf(e model.CloudEntry) string {
	prefix := "1"
	if e.IsDir {
		prefix = "0"
	}
	return prefix + "\x00" + model.NaturalKey(e.Name)
}

// List 实现 driver.Driver。
//
// WebDAV 的 PROPFIND Depth:1 一次返回全部子项（协议本身没有分页），
// 因此这里的分页是"服务端一次取全、驱动侧切片"的视图分页：
// 游标是上一页最后一项的排序键，下一页从"键更大"的位置开始。
// 这样即使两次调用之间目录有新增，也不会重复返回已给过的条目。
//
// 目录枚举结果走 TTL 缓存（见 cache.go）：Readdir 会在一次打开里翻 N 页，
// 没有缓存就是 N 次全量 PROPFIND + N 次全量排序。缓存命中时只做二分切片。
// 写操作成功后会主动失效受影响目录，正确性不依赖 TTL 自然过期。
func (d *Driver) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	cli, err := d.requireClient()
	if err != nil {
		return nil, err
	}
	rel, err := cloudRel(dir)
	if err != nil {
		return nil, err
	}
	var entries []model.CloudEntry
	if d.listCache != nil && !d.cacheOff {
		entries, err = d.listCache.get(rel, d.clock, func() ([]model.CloudEntry, error) {
			return cli.fetchListing(ctx, rel)
		})
	} else {
		entries, err = cli.fetchListing(ctx, rel)
	}
	if err != nil {
		return nil, err
	}

	start := 0
	if page.Cursor != "" {
		// 游标是排序键，二分找到第一个更大的位置。
		start = sort.Search(len(entries), func(i int) bool {
			return sortKeyOf(entries[i]) > page.Cursor
		})
	}
	limit := page.NormalizeLimit()
	res := &model.ListResult{Total: int64(len(entries))}
	if start >= len(entries) {
		res.Entries = []model.CloudEntry{}
		return res, nil
	}
	end := start + limit
	if end > len(entries) {
		end = len(entries)
	}
	// 拷出本页而不是直接切片返回：缓存里的 entries 是只读快照，
	// 不能让调用方拿到与其共享底层数组的子切片后被意外改写。
	res.Entries = make([]model.CloudEntry, end-start)
	copy(res.Entries, entries[start:end])
	if end < len(entries) {
		res.HasMore = true
		res.NextCursor = sortKeyOf(entries[end-1])
	}
	return res, nil
}

// fetchListing 抓取并排序某目录的全部子项（缓存未命中的真实工作）。
//
// 与协议/缓存无关的纯抓取：PROPFIND Depth:1 → 逐条 entryOf → 跳过目录自身 → 排序。
// 返回的切片一旦发布给缓存即视为只读。
func (c *client) fetchListing(ctx context.Context, rel string) ([]model.CloudEntry, error) {
	ms, err := c.propfind(ctx, rel, 1)
	if err != nil {
		return nil, err
	}
	entries := make([]model.CloudEntry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		ent, eerr := c.entryOf(r)
		if eerr != nil {
			return nil, eerr
		}
		if ent.CloudID == rel || ent.Name == "" {
			continue // PROPFIND Depth:1 会把目录自己也算进来
		}
		entries = append(entries, ent)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return sortKeyOf(entries[i]) < sortKeyOf(entries[j])
	})
	return entries, nil
}

// invalidateDir 使某个目录的枚举缓存失效（写操作成功后调用）。
func (d *Driver) invalidateDir(rel string) {
	if d.listCache != nil {
		d.listCache.invalidate(rel)
	}
}

// invalidateSubtree 使 rel 及其子树的枚举缓存失效（删除/移动/覆盖复制后调用）。
func (d *Driver) invalidateSubtree(rel string) {
	if d.listCache != nil {
		d.listCache.invalidateUnder(rel)
	}
}

// clock 返回注入的时钟函数（缺省回落真实时间），供缓存按"取时刻"读时间。
func (d *Driver) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// Stat 实现 driver.Driver。
func (d *Driver) Stat(ctx context.Context, p model.CloudPath) (*model.CloudEntry, error) {
	cli, err := d.requireClient()
	if err != nil {
		return nil, err
	}
	rel, err := cloudRel(p)
	if err != nil {
		return nil, err
	}
	return cli.propfindOne(ctx, rel)
}

// Delta 实现 driver.Driver：WebDAV 没有可靠的增量接口，返回 ErrUnsupported。
//
// 为什么不用 sync-collection（RFC 6578）：实测覆盖极低（Nextcloud 需要付费版
// 或特定配置，Apache mod_dav 不支持），且 PROPFIND 报不出"已删除"条目
// （增量设计已明确放弃 WebDAV 准增量）。上层退化为周期全量扫描。
func (d *Driver) Delta(ctx context.Context, cursor model.DeltaCursor, budget model.DeltaBudget) (*model.DeltaResult, error) {
	return nil, model.ErrUnsupported
}

// Mkdir 实现 driver.Driver。
func (d *Driver) Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error) {
	raw := decodeSegment(name)
	if err := model.ValidateLocalName(raw); err != nil {
		return nil, err
	}
	cli, err := d.requireClient()
	if err != nil {
		return nil, err
	}
	parent, err := cloudRel(dir)
	if err != nil {
		return nil, err
	}
	rel := joinRel(parent, raw)
	if err := cli.mkcol(ctx, rel); err != nil {
		return nil, err
	}
	// 新目录出现在父目录的枚举里：失效父目录缓存（正确性，不能等 TTL）。
	d.invalidateDir(parent)
	return cli.propfindOne(ctx, rel)
}

// Move 实现 driver.Driver：优先原生 MOVE，不支持时降级为 COPY+DELETE。
//
// 降级是**自动且透传**的：调用方不需要知道服务端不支持 MOVE，
// 但能力位会被翻成 SupportsMove=false，API 层据此在响应里标 degraded=true。
func (d *Driver) Move(ctx context.Context, from, to model.CloudPath) error {
	cli, err := d.requireClient()
	if err != nil {
		return err
	}
	fromRel, err := cloudRel(from)
	if err != nil {
		return err
	}
	toRel, err := cloudRel(to)
	if err != nil {
		return err
	}
	if fromRel == "" || toRel == "" {
		return model.E(model.CodeParamInvalid, "不能移动账号根")
	}
	if fromRel == toRel {
		return model.E(model.CodeParamInvalid, "源与目标相同: %s", fromRel)
	}
	if toRel == fromRel+"/" || strings.HasPrefix(toRel, fromRel+"/") {
		return model.E(model.CodeParamMoveIntoSelf, "不能把 %s 移动到它自己的子目录 %s", fromRel, toRel)
	}
	// 已知不支持 MOVE 时直接走降级路径：再白试一次只会让每次移动多一次 405 往返。
	if d.Capability().SupportsMove {
		err := cli.move(ctx, fromRel, toRel, true)
		if err == nil {
			d.invalidateAfterMove(fromRel, toRel)
			return nil
		}
		if !isMethodUnsupported(err) {
			return refineSourceMissing(ctx, cli, fromRel, err)
		}
	}
	d.markDegraded(AspectMove,
		"服务端不接受 MOVE 方法（405/501）",
		"移动/重命名改为 COPY+DELETE 模拟，耗时与流量翻倍；API 响应 degraded=true")
	if cerr := d.copyInner(ctx, cli, fromRel, toRel); cerr != nil {
		return cerr
	}
	if rerr := cli.remove(ctx, fromRel); rerr != nil {
		return rerr
	}
	d.invalidateAfterMove(fromRel, toRel)
	return nil
}

// invalidateAfterMove 让一次移动/重命名影响的目录缓存失效：
// 源目录、目标目录（可能不同）以及源/目标各自的子树。
// 只失效父目录是不够的——整棵子树换了 rel，旧子目录缓存也会张冠李戴。
func (d *Driver) invalidateAfterMove(fromRel, toRel string) {
	d.invalidateDir(parentRel(fromRel))
	d.invalidateDir(parentRel(toRel))
	d.invalidateSubtree(fromRel)
	d.invalidateSubtree(toRel)
}

// Copy 实现 driver.Driver：优先原生 COPY，不支持时降级为递归 GET+PUT。
func (d *Driver) Copy(ctx context.Context, from, to model.CloudPath) error {
	cli, err := d.requireClient()
	if err != nil {
		return err
	}
	fromRel, err := cloudRel(from)
	if err != nil {
		return err
	}
	toRel, err := cloudRel(to)
	if err != nil {
		return err
	}
	if fromRel == "" {
		return model.E(model.CodeParamInvalid, "不能复制账号根")
	}
	if fromRel == toRel {
		return model.E(model.CodeParamInvalid, "源与目标相同: %s", fromRel)
	}
	if strings.HasPrefix(toRel, fromRel+"/") {
		return model.E(model.CodeParamMoveIntoSelf, "不能把 %s 复制到它自己的子目录 %s", fromRel, toRel)
	}
	cerr := refineSourceMissing(ctx, cli, fromRel, d.copyInner(ctx, cli, fromRel, toRel))
	if cerr == nil {
		// 复制会新建/覆盖目标：失效目标目录及其子树（源目录不变）。
		d.invalidateDir(parentRel(toRel))
		d.invalidateSubtree(toRel)
	}
	return cerr
}

// copyInner 执行一次复制：原生 COPY 失败于 405 时退化为递归复制。
func (d *Driver) copyInner(ctx context.Context, cli *client, fromRel, toRel string) error {
	if d.Capability().SupportsCopy {
		err := cli.copyReq(ctx, fromRel, toRel, true)
		if err == nil {
			return nil
		}
		if !isMethodUnsupported(err) {
			return err
		}
	}
	d.markDegraded(AspectCopy,
		"服务端不接受 COPY 方法（405/501）",
		"复制改为递归 GET+PUT 模拟，大目录会显著变慢；API 响应 degraded=true")
	return d.copyTree(ctx, cli, fromRel, toRel)
}

// copyTree 递归复制（最底层降级实现）。
func (d *Driver) copyTree(ctx context.Context, cli *client, fromRel, toRel string) error {
	if err := ctx.Err(); err != nil {
		return model.Wrap(model.CodeNetTimeout, err, "复制被取消")
	}
	src, err := cli.propfindOne(ctx, fromRel)
	if err != nil {
		return err
	}
	if !src.IsDir {
		return copyFileStream(ctx, cli, fromRel, toRel, src.Size)
	}
	if err := cli.mkcol(ctx, toRel); err != nil {
		if ae, ok := model.AsAppError(err); !ok || ae.Code != model.CodeCloudConflict {
			return err
		}
		// 目标目录已存在：按"合并内容"处理（与 COPY+Overwrite:T 的语义一致）。
	}
	ms, err := cli.propfind(ctx, fromRel, 1)
	if err != nil {
		return err
	}
	for _, r := range ms.Responses {
		child, cerr := cli.entryOf(r)
		if cerr != nil {
			return cerr
		}
		if child.CloudID == fromRel || child.Name == "" {
			continue
		}
		if err := d.copyTree(ctx, cli, joinRel(fromRel, child.Name), joinRel(toRel, child.Name)); err != nil {
			return err
		}
	}
	return nil
}

// copyFileStream 用 GET + PUT 流式复制单个文件。
//
// 关键点：PUT 的 body 工厂每次被调用都重新发一次 GET（幂等），
// 这样 httpclient 的重试逻辑能整条链路重放，而不用把整个文件读进内存。
func copyFileStream(ctx context.Context, cli *client, fromRel, toRel string, size int64) error {
	factory := func() (io.ReadCloser, error) {
		resp, err := cli.get(ctx, fromRel, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			raw, _ := readBody(resp, 8<<10)
			return nil, mapStatusError("GET", resp.StatusCode, resp.Header, raw)
		}
		return resp.Body, nil
	}
	_, err := cli.put(ctx, toRel, size, factory)
	return err
}

// Delete 实现 driver.Driver。
//
// 回收站：标准 WebDAV 没有回收站语义，因此 opts.Trash 被忽略（硬删除）。
// 这一点已由 Capability.SupportsTrash=false 声明，上层不会以为能恢复。
func (d *Driver) Delete(ctx context.Context, p model.CloudPath, opts driver.DeleteOptions) error {
	cli, err := d.requireClient()
	if err != nil {
		return err
	}
	rel, err := cloudRel(p)
	if err != nil {
		return err
	}
	if rel == "" {
		return model.E(model.CodeParamInvalid, "不能删除账号根")
	}
	if err := cli.remove(ctx, rel); err != nil {
		return err
	}
	// 删除是幂等的（404 也算成功），但"上一次已删掉"时缓存同样需要清掉残留：
	// 无论服务端回 204 还是 404，都失效父目录与 rel 子树。
	d.invalidateDir(parentRel(rel))
	d.invalidateSubtree(rel)
	return nil
}
