package cache

import (
	"context"
	"errors"
	"sort"
	"sync/atomic"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// EvictReport 是一次淘汰的报告。
type EvictReport struct {
	Candidates int64 `json:"candidates"`
	Evicted    int64 `json:"evicted"`
	FreedBytes int64 `json:"freedBytes"`
	Skipped    int64 `json:"skipped"`
	// Bytes 是 Preview 的影响面字节数（执行时 FreedBytes 才是真实释放量）。
	Bytes int64 `json:"bytes"`
}

// DehydrateHook 在删除 .data **之前**把对应占位文件脱水（M3 T-21）。
//
// 为什么必须先脱水：先删缓存内容再脱水，中间窗口里占位文件仍是已水合形态，
// 一旦脱水失败就会留下"看起来有内容、实际读不到"的幽灵文件。
// 返回 freed 供调用方记账参考；失败时淘汰器跳过该条且**不** MarkEvicted。
type DehydrateHook func(ctx context.Context, keyHash, absPath string) (freed int64, err error)

// Evictor 按 SDD §8.3 的混合 LRU+LFU 淘汰。
type Evictor struct {
	store  store.CacheEntryStore
	layout *Layout
	clock  Clock
	stats  *Stats
	used   *atomic.Int64

	dehydrateHook DehydrateHook
}

// SetDehydrateHook 注入脱水钩子（nil = 只做数据面，M2 行为）。
func (e *Evictor) SetDehydrateHook(h DehydrateHook) { e.dehydrateHook = h }

// Preview 只做候选筛选与打分，不删除任何内容（供 /cache/evict 影响面确认）。
func (e *Evictor) Preview(ctx context.Context, limit int) (EvictReport, error) {
	rep := EvictReport{}
	nowMs := e.clock.Now().UnixMilli()
	cands, err := e.store.ListEvictCandidates(ctx, nowMs-recentProtectMs, limit)
	if err != nil {
		return rep, err
	}
	rep.Candidates = int64(len(cands))
	for _, c := range cands {
		if Excluded(c, nowMs) {
			continue
		}
		if c.BytesOnDisk > 0 {
			rep.Bytes += c.BytesOnDisk
		}
	}
	return rep, nil
}

// NewEvictor 构造淘汰器。
func NewEvictor(st store.CacheEntryStore, layout *Layout, clock Clock, stats *Stats, used *atomic.Int64) *Evictor {
	if clock == nil {
		clock = realClock{}
	}
	return &Evictor{store: st, layout: layout, clock: clock, stats: stats, used: used}
}

// recentProtectMs 是"最近 1 小时访问过的绝不淘汰"的时间保护（SDD §8.3 步骤 1）。
const recentProtectMs = int64(time.Hour / time.Millisecond)

// Run 执行一次淘汰到 target（占用 ≤ target 即达标），返回报告。
// 达标返回 nil；候选耗尽仍未达标返回 ErrNoEvictable（含部分淘汰结果）。
func (e *Evictor) Run(ctx context.Context, target int64) (EvictReport, error) {
	rep := EvictReport{}
	nowMs := e.clock.Now().UnixMilli()
	current := e.used.Load()
	if current <= target {
		return rep, nil
	}
	need := current - target

	// 1. SQL 粗筛候选（最近 1h 访问过的排除）。
	cands, err := e.store.ListEvictCandidates(ctx, nowMs-recentProtectMs, 2000)
	if err != nil {
		return rep, err
	}
	rep.Candidates = int64(len(cands))
	if len(cands) == 0 {
		return rep, ErrNoEvictable
	}

	// 2. 内存里完整打分，升序（最该淘汰的先走）。
	batchHits, batchSize := BatchNorm(cands, nowMs)
	type scored struct {
		entry model.CacheEntry
		score float64
	}
	scoredCands := make([]scored, 0, len(cands))
	for _, c := range cands {
		if Excluded(c, nowMs) {
			continue
		}
		scoredCands = append(scoredCands, scored{c, Score(c, nowMs, batchHits, batchSize)})
	}
	sort.Slice(scoredCands, func(i, j int) bool {
		return scoredCands[i].score < scoredCands[j].score
	})

	// 3. 逐个淘汰（每个独立小事务，失败不影响其他）。
	for _, sc := range scoredCands {
		if need <= 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		// a. 再次校验 open_handles（乐观并发，SDD §8.3 步骤 3a）。
		fresh, err := e.store.Get(ctx, sc.entry.KeyHash)
		if err != nil || fresh.OpenHandles > 0 || (fresh.PinExpireAt != nil &&
			(*fresh.PinExpireAt == -1 || *fresh.PinExpireAt > nowMs)) {
			rep.Skipped++
			e.stats.addSkipped()
			continue
		}
		// b. 先脱水占位，再删除 .data / .part（T-21：evict.go:96 的注释落地）。
		//    脱水失败 → 跳过该条、不 MarkEvicted、不动 .data；
		//    这样"淘汰成功"的 DB 状态永远对应一个真的已脱水占位。
		if e.dehydrateHook != nil {
			dataPath := e.layout.DataPath(fresh.KeyHash)
			if _, dhErr := e.dehydrateHook(ctx, fresh.KeyHash, dataPath); dhErr != nil {
				rep.Skipped++
				e.stats.addSkipped()
				continue
			}
		}
		_ = removeFile(e.layout.DataPath(fresh.KeyHash))
		_ = removeFile(e.layout.PartPath(fresh.KeyHash))
		// c/d. 落库 + 清 sync_state 缓存面（同事务）。
		if err := e.store.MarkEvicted(ctx, fresh.KeyHash, nowMs); err != nil {
			rep.Skipped++
			continue
		}
		freed := fresh.BytesOnDisk
		if freed < 0 {
			freed = 0
		}
		e.used.Add(-freed)
		rep.FreedBytes += freed
		rep.Evicted++
		need -= freed
	}
	e.stats.addEviction(rep.Evicted, rep.FreedBytes)

	if e.used.Load() > target && rep.Evicted > 0 && need > 0 {
		return rep, ErrNoEvictable
	}
	return rep, nil
}

// RunUntilTarget 反复 Run 直到达标或连续两轮无进展（供上限变更/测试用）。
func (e *Evictor) RunUntilTarget(ctx context.Context, target int64) (EvictReport, error) {
	total := EvictReport{}
	for i := 0; i < 1000; i++ {
		if e.used.Load() <= target {
			return total, nil
		}
		rep, err := e.Run(ctx, target)
		total.Candidates += rep.Candidates
		total.Evicted += rep.Evicted
		total.FreedBytes += rep.FreedBytes
		total.Skipped += rep.Skipped
		if err != nil && !errors.Is(err, ErrNoEvictable) {
			return total, err
		}
		if rep.FreedBytes == 0 {
			if errors.Is(err, ErrNoEvictable) {
				return total, ErrNoEvictable
			}
			return total, nil
		}
	}
	return total, ErrNoEvictable
}
