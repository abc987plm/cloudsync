// Package sync 实现变更检测到同步提交之间的稳定中间层（T-12，SDD ADR-02）。
//
// 五段管线（ADR-02）：
//
//	USN 原始事件 ──► ①归一化 ──► ②抑制过滤 ──► ③合并去抖 ──► ④写入完成判定 ──► ⑤重命名配对 ──► ChangeSet ──► ChangeSink
//
// 文件分工：
//   - intake.go（本文件）：管线骨架、归一化（FRN→路径上溯）、事件风暴保护、输出 ChangeSet；
//   - debounce.go：静默窗口合并（800ms，大文件 3s），min-heap + 单驱动；
//   - stable.go：写入完成判定（双采样 + 共享句柄探测 + copy_on_upload 标记）；
//   - selfwrite.go：WriteTicket 回环抑制（FRN+USN 水位+期望值三元票据）；
//   - renamemap.go：FRN 重命名配对（30s 窗口，OLD/NEW 两条记录同 FRN）。
//
// 并发模型：Feed 由 USN reader goroutine 调用；Pump 由定时器 goroutine 调用；
// 两者经 mu 互斥。Submit（Sink）阻塞调用方（SDD：队列满必须阻塞，防止丢失）。
//
// 假时钟：Options.Now 可注入（transport.Options.Now 同模式），防抖/稳定窗
// 测试不真睡——推进假时钟后手动调 Pump 即可。
package sync

import (
	"context"
	"log/slog"
	"path/filepath"
	stdsync "sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// ---- 管线数据结构（SDD §4.2.1） ----

// OpKind 是归一化后的操作类型。
type OpKind string

// 操作类型枚举（SDD §4.2.1 NormEvent.Op）。
const (
	OpUnknown   OpKind = "unknown"
	OpCreate    OpKind = "create"
	OpModify    OpKind = "modify"
	OpDelete    OpKind = "delete"
	OpRename    OpKind = "rename"     // renamemap 配对后的合成操作
	OpRenameOld OpKind = "rename_old" // RENAME_OLD_NAME 原始半条
	OpRenameNew OpKind = "rename_new" // RENAME_NEW_NAME 原始半条
)

// RawEvent 是归一化的输入（SDD §4.2.1 原文结构 + IsDir）。
//
// 与 usn.Record 字段一一对应，多出 VolumeID 与读取时刻 At；
// 保留独立类型以便测试直接构造而不依赖 USN 平台层。
type RawEvent struct {
	VolumeID  uint64 // 卷序列号
	USN       int64
	FRN       uint64
	ParentFRN uint64
	Name      string // 仅末段；重命名事件才有
	Reason    uint32 // USN_REASON_*
	At        int64  // Unix ms（读事件的时刻）
	IsDir     bool   // 目录标志（usn.Record.IsDir()）
}

// NormEvent 是归一化的输出（SDD §4.2.1 原文结构）。
type NormEvent struct {
	SyncRootID string
	RelPath    string // 相对同步盘根，/ 分隔，UTF-8；根目录自身为 ""
	// FromPath 仅 OpRename：旧相对路径（配对/DB 兜底补全）。
	FromPath string
	IsDir    bool
	Op       OpKind
	FRN      uint64
	USN      int64
	// Size/Mtime 归一阶段不 stat，置 -1；由 ④ 稳定判定补齐（SDD 原文语义）。
	Size  int64
	Mtime int64
	// CaseOnly 仅在 OpRename 上出现：仅大小写变更（SRS FR-25），两步改名不产生上传。
	CaseOnly bool
}

// ChangeKind 是稳定变更集的动作类型。
type ChangeKind string

// 动作枚举。
const (
	ChangeUpsert  ChangeKind = "upsert"  // 上传/更新（进入「待上传」）
	ChangeDelete  ChangeKind = "delete"  // 删除传播
	ChangeRename  ChangeKind = "rename"  // 重命名（云端 move，不传内容）
	ChangeSubtree ChangeKind = "subtree" // 子树对账提示（事件风暴降级）
	ChangeRecheck ChangeKind = "recheck" // 重启恢复的"待重新校验"路径
)

// StableChange 是单个稳定变更（④⑤ 之后的最小提交单元）。
type StableChange struct {
	SyncRootID  string
	Kind        ChangeKind
	RelPath     string
	FromRelPath string // 仅 rename：旧相对路径
	IsDir       bool
	FRN         uint64
	Size        int64 // upsert 时来自稳定采样；delete/rename 为 -1
	Mtime       int64 // 同上
	// CopyOnUpload 独占句柄共享冲突 → 上传前先拷贝（SDD §4.2.4）。
	CopyOnUpload bool
	// CaseOnly 仅大小写的重命名（走两步改名，不产生上传）。
	CaseOnly bool
}

// ChangeSet 是提交给下游（T-13 Scheduler / T-14 apply）的稳定变更集。
type ChangeSet struct {
	SyncRootID string
	Changes    []StableChange
}

// ChangeSink 是管线输出的消费接口（T-13/T-14 实现；mock 计数也走这里）。
//
// 实现方可以内部排队；Submit 返回 nil 即视为已接收。
// SDD §4.2.7：队列满时必须阻塞 intake，防止丢失——由实现方决定阻塞方式。
type ChangeSink interface {
	Submit(ctx context.Context, cs ChangeSet) error
}

// RootInfo 是归一化需要的同步盘静态信息（app 层从 store.SyncRoots() 装配）。
type RootInfo struct {
	ID        string
	VolumeID  uint64
	RootFRN   uint64
	LocalPath string // 绝对路径，无尾分隔符
}

// ---- 归一化：FRN → 路径（SDD §4.2.1 ①） ----

// PathResolver 把 (volumeID, frn) 上溯成同步盘内相对路径。
//
// Normalizer 是基于 usn_frn_index + LRU 缓存的生产实现；
// 测试可注入假实现（不依赖 store）。
type PathResolver interface {
	// Resolve 返回 (syncRootID, relPath)；ok=false 表示不属于任何同步盘（丢弃）。
	Resolve(volumeID, frn uint64) (rootID, relPath string, ok bool)
}

// normMaxEntries 是 frnPathCache 的容量（SDD §4.2.1：LRU 65536）。
const normMaxEntries = 65536

// normEntry 是路径缓存的值。
type normEntry struct {
	rootID  string
	relPath string
	tick    int64 // LRU 时钟（命中即刷新）
}

// Normalizer 是 PathResolver 的生产实现。
//
// 上溯规则（SDD §4.2.1）：逐级取 parentFRN ≤ 64 层；命中同步盘根 FRN 停止；
// 上溯到卷根（parent == 自身）仍未命中 → 不属于任何同步盘，丢弃（绝大多数
// 事件走这条快路径：缓存未命中 + 索引未命中即返回）。
// 前提：调用方必须先把本批记录写入 frn 索引（Intake.Feed 负责），
// 否则新建目录下的文件无法上溯。
type Normalizer struct {
	mu    stdsync.Mutex
	roots []RootInfo
	cache map[uint64]normEntry
	idx   store.USNIndexStore
}

// NewNormalizer 构造归一化器。idx 可为 nil（纯测试：只靠 PrimeCache 喂）。
func NewNormalizer(roots []RootInfo, idx store.USNIndexStore) *Normalizer {
	return &Normalizer{
		roots: roots,
		cache: make(map[uint64]normEntry, 1024),
		idx:   idx,
	}
}

// normKey 混合卷与 FRN 成缓存键（避免跨卷 FRN 碰撞）。
func normKey(volumeID, frn uint64) uint64 { return volumeID<<32 ^ frn ^ frn>>32 }

// SetRoots 更新同步盘清单并清空缓存（绑定/解绑同步盘时调用）。
func (n *Normalizer) SetRoots(roots []RootInfo) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.roots = roots
	n.cache = make(map[uint64]normEntry, 1024)
}

// PrimeCache 直接注入一条解析结果（测试与重启预热用）。
func (n *Normalizer) PrimeCache(volumeID, frn uint64, rootID, relPath string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lruPut(normKey(volumeID, frn), rootID, relPath, int64(len(n.cache)))
}

// Resolve 实现 PathResolver。
func (n *Normalizer) Resolve(volumeID, frn uint64) (string, string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	key := normKey(volumeID, frn)
	if e, ok := n.cache[key]; ok {
		return e.rootID, e.relPath, true
	}
	// 上溯：segments 收集文件名（叶→根顺序），cur 从 frn 向上走。
	var segments []string
	cur := frn
	for depth := 0; depth < 64; depth++ {
		// 命中同步盘根：反拼路径。
		for _, r := range n.roots {
			if r.VolumeID == volumeID && r.RootFRN == cur {
				rel := joinSegments(segments)
				n.lruPut(key, r.ID, rel, n.nextTick())
				return r.ID, rel, true
			}
		}
		if n.idx == nil {
			return "", "", false
		}
		e, err := n.idx.LookupByFRN(context.Background(), volumeID, cur)
		if err != nil || e == nil {
			return "", "", false
		}
		if e.ParentFRN == cur {
			return "", "", false // 到卷根仍未命中同步盘
		}
		segments = append(segments, e.Name)
		cur = e.ParentFRN
	}
	// 超 64 层：异常链（SDD：丢弃，子树待对账）。
	return "", "", false
}

// nextTick 生成 LRU 时钟（单调递增即可，不要求是真实时间）。
func (n *Normalizer) nextTick() int64 { return int64(len(n.cache)) + 1 }

// joinSegments 反拼相对路径（segments 顺序为 叶→根，需反转）。
func joinSegments(segments []string) string {
	if len(segments) == 0 {
		return ""
	}
	out := segments[len(segments)-1]
	for i := len(segments) - 2; i >= 0; i-- {
		out += "/" + segments[i]
	}
	return out
}

// lruPut 写入缓存，超容量时淘汰 tick 最旧的条目。
//
// O(n) 扫描只在满时触发（每 65536 次命中一次），毫秒级，可接受。
func (n *Normalizer) lruPut(key uint64, rootID, relPath string, tick int64) {
	if len(n.cache) >= normMaxEntries {
		var oldestKey uint64
		oldest := int64(1) << 62
		for k, e := range n.cache {
			if e.tick < oldest {
				oldest = e.tick
				oldestKey = k
			}
		}
		delete(n.cache, oldestKey)
	}
	n.cache[key] = normEntry{rootID: rootID, relPath: relPath, tick: tick}
}

// ---- Intake：管线骨架（SDD §4.2.7 状态机） ----

// Options 是 Intake 的构造参数。
type Options struct {
	// Roots 是同步盘清单（绑定/解绑后用 SetRoots 更新）。
	Roots []RootInfo
	// Sink 是稳定变更集的输出（必填）。
	Sink ChangeSink
	// Store 是索引库（可 nil：纯单测，索引维护关闭、上溯走 Resolver 注入）。
	Store store.Store
	// Resolver 覆盖默认 Normalizer（测试注入；nil 且 Store 非 nil 时按 Store 构造）。
	Resolver PathResolver
	// Suppressor 是回环抑制器（可 nil：不做抑制）。
	Suppressor *Suppressor
	// Now 可注入时钟（测试用）。
	Now func() time.Time
	// Debounce 覆盖去抖参数（零值字段取 SDD 默认）。
	Debounce DebounceOptions
	// Stable 覆盖稳定判定参数（零值字段取 SDD 默认）。
	Stable StableOptions
	// Rename 覆盖重命名配对参数（零值字段取 SDD 默认）。
	Rename RenameOptions
	// MaxStablePerPump 覆盖每轮稳定采样上限（0 = 500，SDD §4.2.7）。
	MaxStablePerPump int
	// IndexEnabled 强制关闭 FRN 索引维护（默认开启，Store 非 nil 时生效）。
	IndexDisabled bool
}

// Intake 是五段管线的编排器。
type Intake struct {
	opts   Options
	norm   PathResolver
	deb    *Debouncer
	sup    *Suppressor
	pair   *RenamePairer
	stab   *Stabilizer
	idx    store.USNIndexStore
	stable map[string]*stableItem // key: syncRootID + "\x00" + relPath

	mu      stdsync.Mutex
	pending []StableChange // 待提交缓冲（Feed/Pump 结束时 flush）
	metrics intakeMetrics
}

// stableItem 是进入 ④ 写入完成判定的路径状态。
type stableItem struct {
	ev           NormEvent
	absPath      string
	prev         *SampleResult
	probes       int
	nextCheckAt  time.Time
	copyOnUpload bool
}

// intakeMetrics 是管线的内部计数器（Stats 快照用）。
type intakeMetrics struct {
	selfSuppressedT int64 // self_suppressed_total（Suppressor 同步维护）
	eventsDropped   int64 // 不属于任何同步盘
	stormMarked     int64 // 事件风暴转脏子树次数
	renamePaired    int64
	renameExpired   int64
	debounceMerged  int64
	copyOnUpload    int64
}

// New 构造 Intake。
func New(opts Options) (*Intake, error) {
	if opts.Sink == nil {
		return nil, model.E(model.CodeParamInvalid, "sync: Sink 不得为空")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	in := &Intake{opts: opts, stable: make(map[string]*stableItem, 256)}
	switch {
	case opts.Resolver != nil:
		in.norm = opts.Resolver
	case opts.Store != nil:
		in.norm = NewNormalizer(opts.Roots, opts.Store.USNIndex())
	default:
		in.norm = NewNormalizer(opts.Roots, nil)
	}
	if opts.Store != nil && !opts.IndexDisabled {
		in.idx = opts.Store.USNIndex()
	}
	in.deb = NewDebouncer(opts.Debounce, opts.Now)
	in.sup = opts.Suppressor
	in.pair = NewRenamePairer(opts.Rename, opts.Now)
	in.stab = NewStabilizer(opts.Stable, opts.Now)
	return in, nil
}

// SetRoots 更新同步盘清单（绑定/解绑时由 app 层调用）。
func (in *Intake) SetRoots(roots []RootInfo) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.opts.Roots = roots
	if n, ok := in.norm.(*Normalizer); ok {
		n.SetRoots(roots)
	}
}

// Feed 消费一批 USN 记录（T-11 reader 的输出）。
//
// 内部完成：FRN 索引维护 → 归一化 → 抑制 → 去抖入队 / 重命名配对 → flush。
// 返回错误仅来自索引写失败或 Sink 提交失败（事件级失败不中断批次）。
func (in *Intake) Feed(recs []usn.Record) error {
	if len(recs) == 0 {
		return nil
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	volumeID := in.volumeLocked()
	if in.idx != nil {
		if err := in.indexLocked(recs, volumeID); err != nil {
			return err
		}
	}
	for _, r := range recs {
		in.processRawLocked(RawEvent{
			VolumeID: volumeID, USN: r.Usn, FRN: r.FRN, ParentFRN: r.ParentFRN,
			Name: r.Name, Reason: r.Reason, At: r.TimestampMs, IsDir: r.IsDir(),
		})
	}
	return in.flushLocked(context.Background())
}

// FeedRaw 消费一批原始事件（测试直接构造；索引维护跳过——调用方保证可上溯）。
func (in *Intake) FeedRaw(events []RawEvent) error {
	if len(events) == 0 {
		return nil
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	for i := range events {
		in.processRawLocked(events[i])
	}
	return in.flushLocked(context.Background())
}

// volumeLocked 取事件归属卷号（单卷部署约定：取第一个同步盘的卷）。
func (in *Intake) volumeLocked() uint64 {
	if len(in.opts.Roots) > 0 {
		return in.opts.Roots[0].VolumeID
	}
	return 0
}

// indexLocked 把一批记录写入 usn_frn_index（RENAME_OLD 除外：其 parent/name
// 是改名前的旧值，写入会让索引回退）。
func (in *Intake) indexLocked(recs []usn.Record, volumeID uint64) error {
	entries := make([]model.USNFrnEntry, 0, len(recs))
	for _, r := range recs {
		if usn.EventKindOf(r.Reason) == usn.EventRenameOld {
			continue
		}
		entries = append(entries, model.USNFrnEntry{
			FRN: r.FRN, VolumeID: volumeID, ParentFRN: r.ParentFRN,
			Name: r.Name, IsDir: r.IsDir(), UpdatedUSN: r.Usn,
		})
	}
	if len(entries) == 0 {
		return nil
	}
	return in.idx.Upsert(context.Background(), entries)
}

// processRawLocked 处理单个事件：归一化 → 抑制 → 分流（SDD §4.2.7 前三态）。
func (in *Intake) processRawLocked(ev RawEvent) {
	var op OpKind
	switch usn.EventKindOf(ev.Reason) {
	case usn.EventCreate:
		op = OpCreate
	case usn.EventDelete:
		op = OpDelete
	case usn.EventModify, usn.EventEAChange:
		op = OpModify
	case usn.EventRenameOld:
		op = OpRenameOld
	case usn.EventRenameNew:
		op = OpRenameNew
	default:
		return // close / hardlink / unknown：不是内容变更（SDD §3.4 映射语义）
	}
	rootID, rel, ok := in.norm.Resolve(ev.VolumeID, ev.FRN)
	if !ok {
		// 一次性诊断（P0 十一轮）：未解析事件是"本地改了不同步"的直接线索
		// （FRN 索引缺祖先/根 FRN 不匹配/事件不属于本盘）。前 5 条 INFO 可见。
		if in.metrics.eventsDropped < 5 {
			slog.Default().Info("sync.intake.unresolved",
				"frn", ev.FRN, "parent_frn", ev.ParentFRN, "name", ev.Name,
				"volume", ev.VolumeID, "dropped_total", in.metrics.eventsDropped+1)
		}
		in.metrics.eventsDropped++
		return
	}
	if rel == "" && op != OpRenameOld && op != OpRenameNew {
		// 同步盘根目录自身的属性事件：无路径语义，丢弃。
		return
	}
	ne := NormEvent{
		SyncRootID: rootID, RelPath: rel,
		IsDir: ev.IsDir, Op: op, FRN: ev.FRN, USN: ev.USN,
		Size: -1, Mtime: -1,
	}
	// ② 抑制过滤（WriteTicket）。重命名半条不过抑制——配对后整条判定。
	if op != OpRenameOld && op != OpRenameNew && in.sup != nil {
		if drop, _ := in.sup.ShouldDrop(ne, -1, -1); drop {
			return
		}
	}
	// ⑤ 前置：重命名半条进配对器（同 FRN 30s 窗口）。
	if op == OpRenameOld || op == OpRenameNew {
		for _, out := range in.pair.Feed(ne) {
			in.dispatchNormLocked(out)
		}
		return
	}
	// OpDelete 不需要稳定判定（存在性语义），直接产出。
	if op == OpDelete {
		in.emitLocked(StableChange{
			SyncRootID: rootID, Kind: ChangeDelete,
			RelPath: rel, IsDir: ne.IsDir, FRN: ne.FRN,
			Size: -1, Mtime: -1,
		})
		return
	}
	// ③ 合并去抖。
	if in.deb.Touch(ne) {
		in.metrics.debounceMerged++
	}
}

// dispatchNormLocked 处理 renamemap 产出的合成操作。
func (in *Intake) dispatchNormLocked(ne NormEvent) {
	switch ne.Op {
	case OpRename:
		in.metrics.renamePaired++
		in.emitLocked(StableChange{
			SyncRootID: ne.SyncRootID, Kind: ChangeRename,
			RelPath: ne.RelPath, FromRelPath: ne.FromPath,
			IsDir: ne.IsDir, FRN: ne.FRN,
			Size: -1, Mtime: -1, CaseOnly: ne.CaseOnly,
		})
	case OpCreate:
		if in.sup != nil {
			if drop, _ := in.sup.ShouldDrop(ne, -1, -1); drop {
				return
			}
		}
		if in.deb.Touch(ne) {
			in.metrics.debounceMerged++
		}
	case OpDelete:
		in.metrics.renameExpired++
		in.emitLocked(StableChange{
			SyncRootID: ne.SyncRootID, Kind: ChangeDelete,
			RelPath: ne.RelPath, IsDir: ne.IsDir, FRN: ne.FRN,
			Size: -1, Mtime: -1,
		})
	}
}

// emitLocked 把稳定变更放入待提交缓冲。
func (in *Intake) emitLocked(c StableChange) {
	in.pending = append(in.pending, c)
}

// flushLocked 提交缓冲：按 syncRoot 分组为 ChangeSet 交给 Sink。
//
// 失败语义：某 root 提交失败时，未提交的变更放回缓冲等待下一轮
// （Sink 阻塞/重试语义由实现方决定；intake 不丢事件）。
func (in *Intake) flushLocked(ctx context.Context) error {
	if len(in.pending) == 0 {
		return nil
	}
	byRoot := make(map[string][]StableChange, 4)
	order := make([]string, 0, 4)
	for _, c := range in.pending {
		if _, ok := byRoot[c.SyncRootID]; !ok {
			order = append(order, c.SyncRootID)
		}
		byRoot[c.SyncRootID] = append(byRoot[c.SyncRootID], c)
	}
	remaining := make([]StableChange, 0, len(in.pending))
	var firstErr error
	for _, rootID := range order {
		cs := ChangeSet{SyncRootID: rootID, Changes: byRoot[rootID]}
		if err := in.opts.Sink.Submit(ctx, cs); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			remaining = append(remaining, byRoot[rootID]...)
			continue
		}
	}
	in.pending = remaining
	return firstErr
}

// Pump 驱动到期任务：重命名窗口过期 → 去抖到期 → 稳定采样 → 提交。
//
// 生产由 Run 定时调用；测试在推进假时钟后手动调用（每次 Pump 是一轮）。
func (in *Intake) Pump() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	now := in.opts.Now()

	// ⑤a 重命名窗口过期（OLD-only → OpDelete）。
	for _, ne := range in.pair.Expire(now) {
		in.dispatchNormLocked(ne)
	}

	// ③→④ 去抖到期 → 进入稳定判定。
	for _, ne := range in.deb.Due(now) {
		key := ne.SyncRootID + "\x00" + ne.RelPath
		if _, exists := in.stable[key]; exists {
			continue
		}
		if ne.IsDir {
			// 对目录：跳过 A/B，直接判稳（SDD §4.2.4）。
			in.emitLocked(StableChange{
				SyncRootID: ne.SyncRootID, Kind: ChangeUpsert,
				RelPath: ne.RelPath, IsDir: true, FRN: ne.FRN,
				Size: -1, Mtime: -1,
			})
			continue
		}
		in.stable[key] = &stableItem{
			ev:          ne,
			absPath:     in.absPath(ne.SyncRootID, ne.RelPath),
			nextCheckAt: now,
		}
	}

	// ④ 稳定判定：每轮最多 MaxStablePerPump 条（SDD §4.2.7：500 条/轮）。
	maxStable := in.opts.MaxStablePerPump
	if maxStable <= 0 {
		maxStable = 500
	}
	checked := 0
	for key, item := range in.stable {
		if checked >= maxStable {
			break
		}
		if item.nextCheckAt.After(now) {
			continue
		}
		checked++
		cur := in.stab.Sample(item.absPath)
		if !cur.Exists {
			// 文件消失（改名/删除先于我们采样）：丢弃，等下一条事件。
			delete(in.stable, key)
			continue
		}
		// ② 抑制复核：此时有真实 size/mtime，票据期望值校验在此生效。
		if in.sup != nil {
			ne := item.ev
			ne.Size, ne.Mtime = cur.Size, cur.Mtime
			if drop, _ := in.sup.ShouldDrop(ne, cur.Size, cur.Mtime); drop {
				delete(in.stable, key)
				continue
			}
		}
		if item.prev == nil {
			item.prev = &cur
			item.nextCheckAt = now.Add(in.stab.opts.SampleGap)
			continue
		}
		stable, reason := in.stab.Stable(*item.prev, cur)
		if !stable {
			item.prev = &cur
			item.probes++
			switch {
			case reason == reasonSharingViolation && item.probes >= in.stab.opts.MaxProbe:
				// 独占句柄 → copy_on_upload（SDD §4.2.4）：按当前属性直接产出。
				item.copyOnUpload = true
				in.metrics.copyOnUpload++
				in.emitUpsertLocked(item, cur)
				delete(in.stable, key)
			case item.probes >= in.stab.opts.MaxProbe*20:
				// 连续 10 分钟不稳定 → 按当前属性产出（下游标 pending_upload）。
				in.emitUpsertLocked(item, cur)
				delete(in.stable, key)
			default:
				item.nextCheckAt = now.Add(retryAfter(in.stab.opts.MaxProbe, item.probes))
			}
			continue
		}
		in.emitUpsertLocked(item, cur)
		delete(in.stable, key)
	}

	// 事件风暴降级：脏子树 → 子树对账提示。
	for _, d := range in.deb.DrainDirty() {
		in.metrics.stormMarked++
		in.emitLocked(StableChange{
			SyncRootID: d.syncRootID, Kind: ChangeSubtree,
			RelPath: d.topRel, Size: -1, Mtime: -1,
		})
	}

	// 票据 GC（过期清理 + 落库删除）。
	if in.sup != nil {
		in.sup.GC(now)
	}
	return in.flushLocked(context.Background())
}

// emitUpsertLocked 产出一条「待上传」稳定变更（验收①的目标态）。
func (in *Intake) emitUpsertLocked(item *stableItem, cur SampleResult) {
	in.emitLocked(StableChange{
		SyncRootID: item.ev.SyncRootID, Kind: ChangeUpsert,
		RelPath: item.ev.RelPath, IsDir: item.ev.IsDir, FRN: item.ev.FRN,
		Size: cur.Size, Mtime: cur.Mtime, CopyOnUpload: item.copyOnUpload,
	})
}

// absPath 拼同步盘本地绝对路径（找不到 root 时退化为相对路径本身）。
func (in *Intake) absPath(rootID, rel string) string {
	for _, r := range in.opts.Roots {
		if r.ID == rootID {
			if rel == "" {
				return r.LocalPath
			}
			return filepath.Join(r.LocalPath, filepath.FromSlash(rel))
		}
	}
	return filepath.FromSlash(rel)
}

// retryAfter 计算 ④ 的重试等待：前 maxProbe 次每 500ms（累计 3s），之后 30s。
func retryAfter(maxProbe, probes int) time.Duration {
	if probes < maxProbe {
		return 500 * time.Millisecond
	}
	return 30 * time.Second
}

// Run 生产模式的驱动循环（Pump 每 tick 一次，ctx 取消退出）。
func (in *Intake) Run(ctx context.Context, tick time.Duration) {
	if tick <= 0 {
		tick = 200 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// Sink 失败不终止管线（flushLocked 已把失败变更放回缓冲，下轮重试）。
			_ = in.Pump()
		}
	}
}

// Stats 返回计数器快照（验收④的 self_suppressed_total 在此）。
func (in *Intake) Stats() map[string]int64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	m := map[string]int64{
		"events_dropped_no_root": in.metrics.eventsDropped,
		"storm_subtree_marked":   in.metrics.stormMarked,
		"rename_paired":          in.metrics.renamePaired,
		"rename_expired_delete":  in.metrics.renameExpired,
		"debounce_merged":        in.metrics.debounceMerged,
		"copy_on_upload":         in.metrics.copyOnUpload,
		"pending_stable":         int64(len(in.stable)),
	}
	if in.sup != nil {
		// self_suppressed_total 以 Suppressor 的原子计数为准（验收④口径）。
		m["self_suppressed_total"] = in.sup.SuppressedTotal()
		for k, v := range in.sup.Stats() {
			m["self_suppressed_"+string(k)] = v
		}
	}
	return m
}
