package cache

import (
	"context"
	"sync"

	"github.com/cloudsync/drive/internal/store"
)

// Stats 是缓存运行时统计（命中率、淘汰量等，SDD §8.3）。
type Stats struct {
	mu           sync.Mutex
	hits         int64
	misses       int64
	evictions    int64
	evictedBytes int64
	skippedLock  int64 // 淘汰前 tryOpen 被占用而跳过（§8.3 保障 3）
	fullRejects  int64 // Reserve 因缓存满而拒绝（后台任务）
}

// StatsSnapshot 是统计快照。
type StatsSnapshot struct {
	Hits         int64   `json:"hits"`
	Misses       int64   `json:"misses"`
	Evictions    int64   `json:"evictions"`
	EvictedBytes int64   `json:"evictedBytes"`
	SkippedLock  int64   `json:"skippedLock"`
	FullRejects  int64   `json:"fullRejects"`
	HitRate      float64 `json:"hitRate"`
}

func (s *Stats) recordHit()  { s.mu.Lock(); s.hits++; s.mu.Unlock() }
func (s *Stats) recordMiss() { s.mu.Lock(); s.misses++; s.mu.Unlock() }
func (s *Stats) addEviction(n, bytes int64) {
	s.mu.Lock()
	s.evictions += n
	s.evictedBytes += bytes
	s.mu.Unlock()
}
func (s *Stats) addSkipped()    { s.mu.Lock(); s.skippedLock++; s.mu.Unlock() }
func (s *Stats) addFullReject() { s.mu.Lock(); s.fullRejects++; s.mu.Unlock() }

// Snapshot 返回统计快照（命中率 = hits/(hits+misses)，无访问时为 0）。
func (s *Stats) Snapshot() StatsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := StatsSnapshot{
		Hits: s.hits, Misses: s.misses, Evictions: s.evictions,
		EvictedBytes: s.evictedBytes, SkippedLock: s.skippedLock, FullRejects: s.fullRejects,
	}
	if total := s.hits + s.misses; total > 0 {
		snap.HitRate = float64(s.hits) / float64(total)
	}
	return snap
}

// hitState 是 hit_count 的内存衰减状态（每 30s 或淘汰前批量落库，SDD §8.3 L2709）。
type hitState struct {
	countMilli int64
	decayMs    int64
}

// StatsFlusher 定期把内存命中计数批量落库，避免读路径写盘。
type StatsFlusher struct {
	store   store.CacheEntryStore
	stats   *Stats
	clock   Clock
	mu      sync.Mutex
	pending map[string]hitState
}

// NewStatsFlusher 构造刷新器。
func NewStatsFlusher(st store.CacheEntryStore, stats *Stats, clock Clock) *StatsFlusher {
	if clock == nil {
		clock = realClock{}
	}
	return &StatsFlusher{store: st, stats: stats, clock: clock, pending: make(map[string]hitState)}
}

// RecordHit 记录一次命中到内存（不写盘），并递增统计。
func (f *StatsFlusher) RecordHit(keyHash string) {
	f.stats.recordHit()
	nowMs := f.clock.Now().UnixMilli()
	f.mu.Lock()
	cur := f.pending[keyHash]
	n, decay := NextHitCount(cur.countMilli, cur.decayMs, nowMs)
	f.pending[keyHash] = hitState{countMilli: n, decayMs: decay}
	f.mu.Unlock()
}

// RecordMiss 记录一次未命中。
func (f *StatsFlusher) RecordMiss() { f.stats.recordMiss() }

// Flush 把内存命中计数批量落库（返回错误但不丢数据：保留 pending 供下次重试）。
func (f *StatsFlusher) Flush(ctx context.Context) error {
	f.mu.Lock()
	batch := f.pending
	f.pending = make(map[string]hitState)
	f.mu.Unlock()
	for key, st := range batch {
		if err := f.store.RecordAccess(ctx, key, f.clock.Now().UnixMilli(), st.countMilli, st.decayMs); err != nil {
			// 落库失败：合并回 pending（保留衰减状态），下次重试。
			f.mu.Lock()
			if cur, ok := f.pending[key]; ok && cur.countMilli > st.countMilli {
				st = cur
			}
			f.pending[key] = st
			f.mu.Unlock()
			return err
		}
	}
	return nil
}

// PendingCount 返回待落库条目数（测试自检）。
func (f *StatsFlusher) PendingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending)
}
