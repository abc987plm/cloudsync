package delta

import (
	"context"
	"sort"
	"sync/atomic"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// SnapshotSource 是 SnapshotDelta 的实现（增量设计 §6.6.1）。
//
// 本质声明（评审 P2-07）：它**不是**新的变更检测算法，而是既有的
// 「扫描式对账」在 DeltaSource 接口下的实现名。变更检测 = 云端 List 与
// nodes 基线（NodeIndex）的差分；目录级 dir_etag 短路把「全库扫描」压到
// 「只扫变更目录」。上层 reconcile 只消费 Batch，因此它对上层与 Provider 型
// delta **语义等价**（等价性由本包测试钉死）。
//
// 漏判兜底（必须实现，否则方案不可接受，§6.6.1）：
//  1. 周期全量校验：每 7 天或每 20 次增量先到者强制一次无短路全量差分；
//     全量发现漏判（策略触发 + 上轮增量无变更 + 本轮有差异）时 Drifts +1，
//     指标面映射 sync.delta_snapshot_drift（非 0 即该驱动 dir_etag 不可信的信号）。
//  2. 中途失败：List 出错即整批报错，调用方降级 DiffFull 全量比对（结果一致）。
//  3. 可关闭：settings.sync.deltaMode=full 时引擎直接走全量对账（不进本包）。
type SnapshotSource struct {
	idx   NodeIndex
	lst   Lister
	probe DirProber // 可 nil：不支持探测时增量退化为逐目录列举

	fullScanEvery  time.Duration
	fullScanEveryN int
	now            func() time.Time

	drifts         atomic.Int64
	lastHadChanges atomic.Bool
}

// NewSnapshotSource 创建快照差分源（默认 7 天 / 20 次增量触发全量校验）。
func NewSnapshotSource(idx NodeIndex, lst Lister) *SnapshotSource {
	return &SnapshotSource{
		idx:            idx,
		lst:            lst,
		fullScanEvery:  DefaultFullScanEvery,
		fullScanEveryN: DefaultFullScanEveryN,
		now:            time.Now,
	}
}

// SetDirProber 注入目录指纹探测（nil = 无短路）。
func (s *SnapshotSource) SetDirProber(p DirProber) { s.probe = p }

// SetFullScanPolicy 覆盖周期/次数兜底参数（测试用；<=0 表示关闭对应兜底）。
func (s *SnapshotSource) SetFullScanPolicy(every time.Duration, everyN int) {
	s.fullScanEvery = every
	s.fullScanEveryN = everyN
}

// Drifts 返回漏判兜底累计触发次数（sync.delta_snapshot_drift）。
func (s *SnapshotSource) Drifts() int64 { return s.drifts.Load() }

// Kind 实现 Source。
func (s *SnapshotSource) Kind() Kind { return KindSnapshot }

// Start 实现 Source：全新扫描轮次（ScanEpoch = 当前时刻毫秒）。
func (s *SnapshotSource) Start(ctx context.Context, root SyncRootRef) (Cursor, error) {
	return Cursor{
		Kind:      KindSnapshot,
		AccountID: root.AccountID,
		SpaceID:   root.SpaceID,
		RootRel:   root.RootRel,
		ScanEpoch: s.now().UnixMilli(),
		Queue:     []string{root.RootRel},
	}, nil
}

// DiffFull 无条件做一轮全量差分（无 dir_etag 短路），作为中途失败后的降级路径
// 与语义等价测试的参照实现（§6.6 must-pass 第 2 条）。
func (s *SnapshotSource) DiffFull(ctx context.Context, root SyncRootRef, budget model.DeltaBudget) (Batch, error) {
	cur, err := s.Start(ctx, root)
	if err != nil {
		return Batch{}, err
	}
	var total Batch
	for {
		b, next, err := s.Next(ctx, cur, budget)
		if err != nil {
			return Batch{}, err
		}
		total.Added = append(total.Added, b.Added...)
		total.Modified = append(total.Modified, b.Modified...)
		total.Removed = append(total.Removed, b.Removed...)
		cur = next
		if !b.Truncated {
			return total, nil
		}
	}
}

// shouldFullScan 判断本轮是否必须全量（首次 / 周期到期 / 次数到期）。
func (s *SnapshotSource) shouldFullScan(cur *Cursor) bool {
	if cur.LastFullScanAt == 0 {
		return true // 首次：无基线时间戳
	}
	if s.fullScanEvery > 0 && s.now().Sub(time.UnixMilli(cur.LastFullScanAt)) >= s.fullScanEvery {
		return true
	}
	if s.fullScanEveryN > 0 && cur.Seq >= s.fullScanEveryN {
		return true
	}
	return false
}

// diffItem 是目录内统一排序的变更项（Added/Modified/Removed 三流合一，
// 保证 LastRel 续拉断点对三种流一致生效）。
type diffItem struct {
	rel   string // 相对 RootRel 的路径（Removed 只有路径）
	entry *model.CloudEntry
	kind  itemKind
}

type itemKind uint8

const (
	itemAdded itemKind = iota
	itemModified
	itemRemoved
)

// Next 实现 Source。
//
// 算法（按目录 BFS）：
//  1. 取当前目录；增量模式先做 dir_etag 短路判定（probe + 基线一致 → 跳过）；
//  2. 完整列举该目录（跟随 List 分页直到 HasMore=false）；
//  3. 与基线 Children 差分 → Added/Modified/Removed；子目录按短路结果决定是否入队；
//  4. 预算（MaxItems/超时）耗尽 → Truncated=true，Mid+Dir+LastRel 承载断点。
//
// 轮次语义：Mid=false 且队列为空的入参游标 = 开启新一轮扫描（装载根目录）；
// 完成一轮后返回的游标（队列已排空、Mid=false）被引擎持久化，下一次 Next
// 自动开新轮。LastRel 语义：目录内变更项按 rel 排序后已 emit 到该 rel 为止（含）；
// 续拉时重列本目录、跳过 rel <= LastRel，因此 Removed 在续拉轮不会被漏报或重报。
func (s *SnapshotSource) Next(ctx context.Context, cur Cursor, budget model.DeltaBudget) (Batch, Cursor, error) {
	if cur.Kind != KindSnapshot {
		return Batch{}, cur, ErrCursorExpired
	}
	maxItems, timeout := budgetOf(budget)
	ctx, cancel := withBudgetCtx(ctx, timeout)
	defer cancel()

	// 新一轮：装载根目录（完成态/初始态游标都会走到这里）。
	if !cur.Mid && len(cur.Queue) == 0 && cur.LastRel == "" {
		cur.Queue = []string{cur.RootRel}
	}

	full := s.shouldFullScan(&cur)
	b := Batch{}
	emitted := 0

	for {
		// 终止条件 1：预算超时（软截断，不报错——调用方续拉）。
		if err := ctx.Err(); err != nil {
			b.Truncated = true
			return b, cur, nil
		}
		// 取当前目录。
		if !cur.Mid {
			if len(cur.Queue) == 0 {
				// 本轮完成：记账 Seq/LastFullScanAt 与漂移指标。
				if full {
					if cur.LastFullScanAt != 0 && !b.IsEmpty() && !s.lastHadChanges.Load() {
						// 策略触发的全量发现了增量漏判的变更。
						s.drifts.Add(1)
					}
					cur.LastFullScanAt = s.now().UnixMilli()
					cur.Seq = 0
				} else {
					cur.Seq++
				}
				s.lastHadChanges.Store(!b.IsEmpty())
				return b, cur, nil
			}
			cur.Dir = cur.Queue[0]
			cur.Queue = cur.Queue[1:]
			cur.Mid = true
			// 目录级短路（仅增量、仅目录起点、非续拉）：指纹与基线一致 → 整目录跳过。
			if !full && s.probe != nil && cur.LastRel == "" {
				dirFull := joinRel(cur.RootRel, cur.Dir)
				if rec, ok := s.idx.DirEtag(ctx, cur.AccountID, dirFull); ok && rec != "" {
					if et, perr := s.probe.DirEtag(ctx, dirFull); perr == nil && et == rec {
						cur.Mid = false
						cur.Dir = ""
						continue
					}
				}
				// 探测失败或无记录 → 退化为直接列举（不中断增量）。
			}
		}

		dirFull := joinRel(cur.RootRel, cur.Dir)
		baseline, err := s.idx.Children(ctx, cur.AccountID, dirFull)
		if err != nil {
			return Batch{}, cur, err
		}
		// 完整列举该目录（跟随分页）。
		entries, lerr := listAll(ctx, s.lst, dirFull)
		if lerr != nil {
			return Batch{}, cur, lerr
		}

		// 差分：三流合一排序。
		items, enqueue := diffDir(ctx, cur, baseline, entries, full, s.probe)
		for _, it := range items {
			if cur.LastRel != "" && it.rel <= cur.LastRel {
				continue // 续拉：跳过本目录已 emit 的前缀
			}
			if maxItems > 0 && emitted >= maxItems {
				// 预算耗尽：断点 = 已 emit 到的 rel（Mid 保持 true，续拉重列本目录）。
				b.Truncated = true
				return b, cur, nil
			}
			switch it.kind {
			case itemAdded:
				b.Added = append(b.Added, Change{Rel: it.rel, Entry: *it.entry})
			case itemModified:
				b.Modified = append(b.Modified, Change{Rel: it.rel, Entry: *it.entry})
			case itemRemoved:
				b.Removed = append(b.Removed, it.rel)
			}
			emitted++
			cur.LastRel = it.rel
		}
		cur.Queue = append(cur.Queue, enqueue...)
		cur.Mid = false  // 本目录 diff 全部 emit 完毕
		cur.LastRel = "" // 清除断点
		cur.Dir = ""
	}
}

// listAll 跟随分页游标列举完整目录（单目录条目量 = 目录大小，有界）。
func listAll(ctx context.Context, lst Lister, dir string) ([]model.CloudEntry, error) {
	var out []model.CloudEntry
	cursor := ""
	for {
		page, err := lst.List(ctx, dir, model.Page{Cursor: cursor, Limit: model.PageDefaultLimit})
		if err != nil {
			return nil, err
		}
		out = append(out, page.Entries...)
		if !page.HasMore || page.NextCursor == "" {
			return out, nil
		}
		cursor = page.NextCursor
	}
}

// diffDir 把云端条目与基线差分成统一排序的变更流，并返回需下探的子目录队列。
func diffDir(ctx context.Context, cur Cursor, baseline map[string]Baseline, entries []model.CloudEntry,
	full bool, probe DirProber) ([]diffItem, []string) {

	cloudNames := make(map[string]model.CloudEntry, len(entries))
	for _, e := range entries {
		cloudNames[e.Name] = e
	}

	items := make([]diffItem, 0, len(entries))
	var enqueue []string
	for _, e := range entries {
		base, had := baseline[e.Name]
		rel := joinRel(cur.Dir, e.Name)
		if e.IsDir {
			// 子目录：短路命中（增量 + 有基线 + 指纹一致）则不入队。
			if !full && had && probe != nil && base.Etag != "" {
				if et, err := probe.DirEtag(ctx, joinRel(cur.RootRel, rel)); err == nil && et == base.Etag {
					continue
				}
			}
			enqueue = append(enqueue, rel)
			// 目录本身也可能"变化"（此处以基线缺失视为新增；目录内容变化由子目录扫描表达）。
			if !had {
				ee := e
				items = append(items, diffItem{rel: rel, entry: &ee, kind: itemAdded})
			}
			continue
		}
		switch {
		case !had:
			ee := e
			items = append(items, diffItem{rel: rel, entry: &ee, kind: itemAdded})
		case entryChanged(base, e):
			ee := e
			items = append(items, diffItem{rel: rel, entry: &ee, kind: itemModified})
		}
	}
	for name := range baseline {
		if _, ok := cloudNames[name]; !ok {
			items = append(items, diffItem{rel: joinRel(cur.Dir, name), kind: itemRemoved})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	sort.Strings(enqueue)
	return items, enqueue
}

// entryChanged 判断基线与云端条目是否已不同（任一可比字段变化即视为变更；
// SizeKnown=false 或 Mtime=0 的字段不参与比较——云端未提供即无从比较）。
func entryChanged(base Baseline, e model.CloudEntry) bool {
	if base.IsDir != e.IsDir {
		return true
	}
	if e.SizeKnown && base.Size != e.Size {
		return true
	}
	if e.Mtime != 0 && base.Mtime != e.Mtime {
		return true
	}
	if base.Hash != "" && e.Hash != "" && base.Hash != e.Hash {
		return true
	}
	return false
}
