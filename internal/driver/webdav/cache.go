// SPDX-License-Identifier: AGPL-3.0-or-later
// cache.go —— WebDAV 目录枚举（List）的 TTL 缓存。
//
// 为什么需要它：WebDAV 的 PROPFIND 没有分页，一次只能"取全目录再切片"；而
// WinFsp 的 Readdir 固定 1000/页循环翻到底。没有缓存时，一次 Readdir = ceil(N/1000)
// 次全量 PROPFIND + 全量排序：2 万条 ≈ 20 × 8.5MB = 170MB 流量换 8.5MB 有效数据。
// 缓存后同一目录在一次打开（及 TTL 窗口）内只抓一次。
//
// 三条硬约束（改之前先读）：
//  1. **TTL 必须有上限**：Explorer 打开目录会反复 Readdir，但用户/其他端改了文件后
//     必须在有限时间内看到变化；所以只缓存 30s，不能"永久缓存"。
//  2. **容量必须有界**：大目录一条就 40k 条，若不限总量，逛几个大目录就能把内存吃光。
//     这里同时限制"缓存目录数"与"缓存条目总数"，LRU 淘汰最久未用的目录。
//  3. **写操作必须失效**：Put/Delete/Move/Copy/Mkdir 成功后必须让受影响目录的缓存失效。
//     这是正确性问题——不做就会"刚上传的文件刷新看不到"。
//
// 并发：同一目录的并发未命中由 singleflight 语义（fetching + cond）合并成一次抓取，
// 不会因为多个 Readdir 同时进来打出一串重复 PROPFIND。
package webdav

import (
	"container/list"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

const (
	// listCacheTTL 是目录枚举缓存的有效期。
	//
	// 30s 的依据：一次"打开目录 + 翻页"通常在数秒内完成，30s 足以覆盖整个 Readdir
	// 循环；同时保证用户在别处改动文件后，最长 30s 就能在资源管理器里看到。
	// 再长会让"外部改动看不到"变成用户可感知的缺陷；再短则缓存收益下降。
	listCacheTTL = 30 * time.Second
	// listCacheMaxDirs 是缓存目录数上限（LRU）。
	// 64 的依据：一次浏览通常只展开少数目录；64 个目录的 map/链表开销可忽略。
	listCacheMaxDirs = 64
	// listCacheMaxEntries 是缓存条目总数上限（LRU 按目录淘汰）。
	// 100000 的依据：单目录解析上限也是 10 万条（见 xml.go 的 maxPropfindEntries），
	// 即最多缓存"一个大目录"或多个中等目录；CloudEntry 约 200B，10 万条约 20–40MB，
	// 在桌面端可接受，且不会让内存随浏览历史无限增长。
	listCacheMaxEntries = 100000
)

// cachedDir 是一个目录的缓存值：**已排序**的条目快照 + 抓取时刻。
//
// entries 一旦发布即只读（List 只做切片+拷贝一页），不需要每次加锁复制整个切片。
type cachedDir struct {
	rel       string
	entries   []model.CloudEntry
	fetchedAt time.Time
	elem      *list.Element // LRU 节点（指向 list.Element 里的 *cachedDir）
}

// dirListCache 是"目录 rel → 已排序条目"的 TTL + LRU 缓存。
type dirListCache struct {
	mu    sync.Mutex
	cond  *sync.Cond
	dirs  map[string]*cachedDir
	lru   list.List // Front = 最近使用
	total int       // 缓存条目总数
	// fetching 记录正在抓取的目录（singleflight）：同一目录并发未命中只发一次请求。
	fetching map[string]bool
}

// newDirListCache 构造空缓存。
func newDirListCache() *dirListCache {
	c := &dirListCache{
		dirs:     make(map[string]*cachedDir),
		fetching: make(map[string]bool),
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// reset 清空缓存（Init/Close 时调用，避免跨账号/跨配置残留旧目录内容）。
func (c *dirListCache) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.dirs = make(map[string]*cachedDir)
	c.lru.Init()
	c.total = 0
	c.fetching = make(map[string]bool)
	c.mu.Unlock()
}

// get 返回目录 key 的已排序条目（只读，调用方不得修改返回切片里的元素）。
//
// 命中且未过期 → 直接返回（并刷新 LRU）；否则调用 fetch 抓取。同一目录并发未命中
// 会被合并：只有一个 goroutine 真正调用 fetch，其余在 cond 上等待。
//
// clock 由调用方注入（测试可快进时钟验证 TTL）。**必须是取时刻的函数而不是一个
// time.Time**：命中判定要读"当前"时间，而写入的 fetchedAt 必须取**抓取完成**时刻。
// 若两者共用一个入口时间戳，单次抓取耗时 > TTL 时（超大目录/慢链路）条目一写进去就
// 已过期，缓存恰好对最需要它的目录失效——每次 Readdir 都重抓。
func (c *dirListCache) get(key string, clock func() time.Time, fetch func() ([]model.CloudEntry, error)) ([]model.CloudEntry, error) {
	c.mu.Lock()
	for {
		if e := c.dirs[key]; e != nil && clock().Sub(e.fetchedAt) < listCacheTTL {
			c.lru.MoveToFront(e.elem)
			ents := e.entries
			c.mu.Unlock()
			return ents, nil
		}
		if !c.fetching[key] {
			c.fetching[key] = true
			break
		}
		// 另一个 goroutine 正在抓同一目录：等它完成，避免重复 PROPFIND。
		c.cond.Wait()
	}
	c.mu.Unlock()

	ents, err := fetch()
	if ents == nil && err == nil {
		ents = []model.CloudEntry{}
	}

	c.mu.Lock()
	delete(c.fetching, key)
	if err != nil {
		c.cond.Broadcast()
		c.mu.Unlock()
		return nil, err
	}
	// fetchedAt 取**抓取完成**时刻：抓取耗时超过 TTL 时，条目写入后仍在完整 TTL 内可用。
	c.putLocked(key, ents, clock())
	out := c.dirs[key].entries
	c.cond.Broadcast()
	c.mu.Unlock()
	return out, nil
}

// putLocked 写入一条缓存并按 LRU + 容量上限淘汰（调用方持锁）。
// now 必须是**抓取完成**时刻（见 get 的说明）。
func (c *dirListCache) putLocked(key string, entries []model.CloudEntry, now time.Time) {
	if e := c.dirs[key]; e != nil {
		c.total -= len(e.entries)
		e.entries = entries
		e.fetchedAt = now
		c.total += len(entries)
		c.lru.MoveToFront(e.elem)
	} else {
		e := &cachedDir{rel: key, entries: entries, fetchedAt: now}
		e.elem = c.lru.PushFront(e)
		c.dirs[key] = e
		c.total += len(entries)
	}
	// 淘汰：目录数超限，或总条目超限。永不淘汰刚刚写入的 Front。
	for (c.lru.Len() > listCacheMaxDirs || c.total > listCacheMaxEntries) && c.lru.Len() > 1 {
		back := c.lru.Back()
		if back == nil || back == c.lru.Front() {
			break
		}
		e, ok := back.Value.(*cachedDir)
		if !ok {
			break
		}
		c.lru.Remove(back)
		delete(c.dirs, e.rel)
		c.total -= len(e.entries)
	}
}

// invalidate 使单个目录（精确 rel）的缓存失效。
func (c *dirListCache) invalidate(rel string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.dirs[rel]; e != nil {
		c.lru.Remove(e.elem)
		delete(c.dirs, rel)
		c.total -= len(e.entries)
	}
}

// invalidateUnder 使 rel 及其整个子树（rel+"/..."）的目录缓存失效。
//
// 目录被删除/移动/覆盖复制时，其子目录的缓存内容也不再可信——只失效父目录不够。
// rel==""（账号根）时清空全部（根的子树就是所有目录）。
func (c *dirListCache) invalidateUnder(rel string) {
	if c == nil {
		return
	}
	if rel == "" {
		c.reset()
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.dirs {
		if k == rel || strings.HasPrefix(k, rel+"/") {
			c.lru.Remove(e.elem)
			delete(c.dirs, k)
			c.total -= len(e.entries)
		}
	}
}

// parentRel 返回某相对路径的父目录（根目录返回 ""）。
func parentRel(rel string) string {
	rel = strings.TrimSuffix(rel, "/")
	if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
		return rel[:idx]
	}
	return ""
}
