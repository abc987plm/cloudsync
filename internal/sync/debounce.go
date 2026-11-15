package sync

// debounce.go 实现 ③ 合并去抖（SDD §4.2.3）。
//
// 设计要点：
//   - 静默窗口默认 800ms（SRS FR-33），可配 200–5000ms；
//   - 大文件窗口 3s：size > 2GB 或连续事件累计增长 > 512MB 时自动放大；
//   - map[path]*pending + 全局最小堆（按 fireAt）——不用 per-path timer，
//     避免 1 万 timer 的内存与调度开销；
//   - 合批上限：单次 Due 最多处理 500 个路径，剩余顺延；
//   - 事件风暴保护：pending 超上限时把「受影响的顶层目录」标记为 dirty 并
//     丢弃细粒度事件，交由子树 diff 补齐（正确性优先，牺牲实时性）。

import (
	"container/heap"
	"strings"
	"time"
)

// SDD §4.2.3 的默认参数（与 model.DefaultDebounceMs 同源语义）。
const (
	// DefaultDebounceWindow 是静默窗口（SRS FR-33 的 800ms）。
	DefaultDebounceWindow = 800 * time.Millisecond
	// MinDebounceWindow / MaxDebounceWindow 是可配边界。
	MinDebounceWindow = 200 * time.Millisecond
	MaxDebounceWindow = 5000 * time.Millisecond
	// BigFileWindow 是大文件静默窗口（SRS 边界要求）。
	BigFileWindow = 3 * time.Second
	// BigFileSizeThreshold 是"大文件"的 size 阈值（2GB）。
	BigFileSizeThreshold = int64(2) << 30
	// BigSizeDeltaThreshold 是连续事件累计增长的阈值（512MB）。
	BigSizeDeltaThreshold = int64(512) << 20
	// DefaultMaxBatch 是单次 Due 的处理上限（SDD §4.2.3）。
	DefaultMaxBatch = 500
	// DefaultMaxPending 是 pending 上限（SDD §4.2.7：intake 通道 65536）。
	DefaultMaxPending = 65536
)

// DebounceOptions 是去抖参数（零值字段取 SDD 默认）。
type DebounceOptions struct {
	// Window 覆盖静默窗口（<=0 用默认 800ms；越界钳制到 200ms–5s）。
	Window time.Duration
	// BigFileWindow 覆盖大文件窗口（<=0 用默认 3s）。
	BigFileWindow time.Duration
	// MaxBatch 覆盖单次 Due 上限（<=0 用默认 500）。
	MaxBatch int
	// MaxPending 覆盖风暴保护阈值（<=0 用默认 65536）。
	MaxPending int
	// Now 可注入时钟（nil 用 time.Now；Intake 构造时统一传入）。
	Now func() time.Time
}

// pendingItem 是一条待稳定的路径。
type pendingItem struct {
	ev        NormEvent // 最新事件（合批取最新）
	fireAt    time.Time
	sizeDelta int64 // 连续事件累计增长（大文件判定）
	index     int   // 堆内下标（heap.Interface 维护）
}

// debounceHeap 按 fireAt 的最小堆。
type debounceHeap []*pendingItem

func (h debounceHeap) Len() int           { return len(h) }
func (h debounceHeap) Less(i, j int) bool { return h[i].fireAt.Before(h[j].fireAt) }
func (h debounceHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *debounceHeap) Push(x any)        { it := x.(*pendingItem); it.index = len(*h); *h = append(*h, it) }
func (h *debounceHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	it.index = -1
	return it
}

// dirtySubtree 是事件风暴降级产生的脏子树标记。
type dirtySubtree struct {
	syncRootID string
	topRel     string // 受影响的顶层目录（同步盘根下第一级；根自身为 ""）
}

// Debouncer 是 ③ 合并去抖。
type Debouncer struct {
	opts     DebounceOptions
	pending  map[string]*pendingItem // key: syncRootID + "\x00" + relPath
	heap     debounceHeap
	dirty    []dirtySubtree
	dirtySet map[string]bool // 去重键：syncRootID + "\x00" + topRel
}

// NewDebouncer 构造去抖器。
func NewDebouncer(opts DebounceOptions, now func() time.Time) *Debouncer {
	if opts.Now == nil {
		opts.Now = now
	}
	if opts.Window <= 0 {
		opts.Window = DefaultDebounceWindow
	}
	if opts.Window < MinDebounceWindow {
		opts.Window = MinDebounceWindow
	}
	if opts.Window > MaxDebounceWindow {
		opts.Window = MaxDebounceWindow
	}
	if opts.BigFileWindow <= 0 {
		opts.BigFileWindow = BigFileWindow
	}
	if opts.MaxBatch <= 0 {
		opts.MaxBatch = DefaultMaxBatch
	}
	if opts.MaxPending <= 0 {
		opts.MaxPending = DefaultMaxPending
	}
	return &Debouncer{
		opts:     opts,
		pending:  make(map[string]*pendingItem, 256),
		dirtySet: make(map[string]bool, 8),
	}
}

// pendingKey 生成 map 键。
func pendingKey(rootID, rel string) string { return rootID + "\x00" + rel }

// Touch 记录一次事件：同路径合批（每事件重置静默窗口，SDD"静默"语义）。
//
// 返回 true 表示合并进已有 pending（计数用）；已被脏子树代表的事件直接丢弃。
func (d *Debouncer) Touch(ev NormEvent) bool {
	// 事件风暴保护（SDD §4.2.3）：脏子树已整体代表该顶层目录，
	// 后续细粒度事件丢弃（正确性由子树 diff 保证）。
	if d.dirtySet[pendingKey(ev.SyncRootID, topLevelOf(ev.RelPath))] {
		return false
	}
	key := pendingKey(ev.SyncRootID, ev.RelPath)
	if it, ok := d.pending[key]; ok {
		// 大文件判定：累计增长超过阈值或已知 size 超阈值 → 窗口放大。
		if it.ev.Size >= 0 && ev.Size >= 0 && ev.Size > it.ev.Size {
			it.sizeDelta += ev.Size - it.ev.Size
		}
		it.ev = ev
		it.fireAt = d.opts.Now().Add(d.windowFor(ev, it.sizeDelta))
		heap.Fix(&d.heap, it.index)
		return true
	}
	it := &pendingItem{
		ev:     ev,
		fireAt: d.opts.Now().Add(d.windowFor(ev, 0)),
	}
	d.pending[key] = it
	heap.Push(&d.heap, it)
	// 风暴保护：超上限 → 顶层目录转脏子树，丢弃其细粒度 pending。
	if len(d.pending) > d.opts.MaxPending {
		d.markDirtyLocked(ev.SyncRootID, ev.RelPath)
	}
	return false
}

// windowFor 计算该事件的静默窗口（大文件放大规则，SDD §4.2.3）。
func (d *Debouncer) windowFor(ev NormEvent, sizeDelta int64) time.Duration {
	if sizeDelta > BigSizeDeltaThreshold || (ev.Size >= 0 && ev.Size > BigFileSizeThreshold) {
		return d.opts.BigFileWindow
	}
	return d.opts.Window
}

// Due 取出到期路径（按 fireAt 升序，最多 MaxBatch 条；剩余顺延）。
func (d *Debouncer) Due(now time.Time) []NormEvent {
	out := make([]NormEvent, 0, 8)
	for len(out) < d.opts.MaxBatch && len(d.heap) > 0 {
		it := d.heap[0]
		if it.fireAt.After(now) {
			break
		}
		heap.Pop(&d.heap)
		delete(d.pending, pendingKey(it.ev.SyncRootID, it.ev.RelPath))
		out = append(out, it.ev)
	}
	return out
}

// markDirtyLocked 把事件所属的顶层目录标记为脏子树，并丢弃该目录下的
// 细粒度 pending（SDD §4.2.3：不阻塞 USN reader，用脏子树表示）。
func (d *Debouncer) markDirtyLocked(rootID, relPath string) {
	top := topLevelOf(relPath)
	key := pendingKey(rootID, top)
	if d.dirtySet[key] {
		return
	}
	d.dirtySet[key] = true
	d.dirty = append(d.dirty, dirtySubtree{syncRootID: rootID, topRel: top})
	// 丢弃该顶层目录下的 pending（已由脏子树整体代表）。
	for k, it := range d.pending {
		if it.ev.SyncRootID == rootID && topLevelOf(it.ev.RelPath) == top {
			if it.index >= 0 && it.index < len(d.heap) {
				heap.Remove(&d.heap, it.index)
			}
			delete(d.pending, k)
		}
	}
}

// topLevelOf 取相对路径的顶层目录（根自身返回 ""）。
func topLevelOf(rel string) string {
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	// 单段路径（根下直接放文件）：顶层就是根目录本身。
	return ""
}

// DrainDirty 取出并清空脏子树标记。
func (d *Debouncer) DrainDirty() []dirtySubtree {
	out := d.dirty
	d.dirty = nil
	d.dirtySet = make(map[string]bool, 8)
	return out
}

// Len 返回当前 pending 数（自检/测试用）。
func (d *Debouncer) Len() int { return len(d.pending) }
