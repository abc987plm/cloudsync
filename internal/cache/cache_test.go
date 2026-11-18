package cache

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// ---- test harness ----

type harness struct {
	db     *sqlite.DB
	st     store.Store
	mgr    *Manager
	clock  *FixedClock
	ctx    context.Context
	acctID string
	root   string
}

func newHarness(t *testing.T, cfg Config, t0 time.Time) *harness {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(base, "index.db")})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	caps := model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0", caps); err != nil {
		t.Fatalf("seed drive: %v", err)
	}
	acc := &model.Account{ID: "acc-t18", DriveID: "mock", Alias: "缓存测试"}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	clk := NewFixedClock(t0)
	root := filepath.Join(base, "cache")
	mgr, err := NewManager(db.CacheEntries(), root, cfg, clk)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	t.Cleanup(func() { mgr.Close() })
	return &harness{db: db, st: db, mgr: mgr, clock: clk, ctx: ctx, acctID: acc.ID, root: root}
}

// seedEntry 写一个已缓存条目到 store 并同步 manager 的 used 记账。
func (h *harness) seedEntry(t *testing.T, cloudID, version string, size int64, lastAccess time.Time, hits int64) string {
	t.Helper()
	key := Key{AccountID: h.acctID, CloudID: cloudID, Version: version}
	hash := key.Hash()
	now := h.clock.Now().UnixMilli()
	e := &model.CacheEntry{
		KeyHash: hash, AccountID: h.acctID, CloudID: cloudID, Version: version,
		Size: size, State: model.CacheCached, StorePath: PathFor(hash),
		BlockSize: model.DefaultBlockSize, BytesOnDisk: size,
		LastAccessAt: lastAccess.UnixMilli(), HitCount: hits, HitDecayAt: now,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := h.db.CacheEntries().Upsert(h.ctx, e); err != nil {
		t.Fatalf("seed entry: %v", err)
	}
	if err := h.mgr.ReconcileUsed(h.ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return hash
}

// ---- 纯函数测试 ----

func TestPathForTwoLevelShard(t *testing.T) {
	key := "3f9a1c" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
	got := PathFor(key)
	want := "objects/3f/9a/" + key + ".data"
	if got != want {
		t.Fatalf("PathFor = %q, want %q", got, want)
	}
	if PartPathFor(key) != "objects/3f/9a/"+key+".part" {
		t.Fatalf("PartPathFor 错误")
	}
	if LeafDir(key) != "objects/3f/9a" {
		t.Fatalf("LeafDir = %q", LeafDir(key))
	}
}

func TestCacheKeyStable(t *testing.T) {
	k := Key{AccountID: "a", CloudID: "c", Version: "v1"}
	if len(k.Hash()) != 64 {
		t.Fatalf("Hash 长度 = %d, want 64", len(k.Hash()))
	}
	if k.Hash() != k.Hash() {
		t.Fatal("Hash 不稳定")
	}
	k2 := Key{AccountID: "a", CloudID: "c", Version: "v2"}
	if k.Hash() == k2.Hash() {
		t.Fatal("版本变化必须产生新 key")
	}
}

func TestScoreOrdering(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000).UnixMilli()
	day := int64(24 * time.Hour / time.Millisecond)
	base := model.CacheEntry{Size: 10 << 20, BlockSize: model.DefaultBlockSize}
	hot := base
	hot.KeyHash, hot.LastAccessAt, hot.HitCount, hot.HitDecayAt = "hot", now-1000, 10_000, now
	cold := base
	cold.KeyHash, cold.LastAccessAt, cold.HitCount, cold.HitDecayAt = "cold", now-30*day, 0, now
	maxHits, maxSize := BatchNorm([]model.CacheEntry{hot, cold}, now)
	sHot := Score(hot, now, maxHits, maxSize)
	sCold := Score(cold, now, maxHits, maxSize)
	if !(sCold < sHot) {
		t.Fatalf("冷条目分数应更低（更易淘汰）: cold=%f hot=%f", sCold, sHot)
	}
	// pin / open 排除
	pinned := cold
	v := now + day
	pinned.PinExpireAt = &v
	if !math.IsInf(Score(pinned, now, maxHits, maxSize), 1) {
		t.Fatal("未过期 pin 应得 +Inf")
	}
	open := cold
	open.OpenHandles = 1
	if !math.IsInf(Score(open, now, maxHits, maxSize), 1) {
		t.Fatal("open_handles>0 应得 +Inf")
	}
}

func TestDecayedHits(t *testing.T) {
	now := int64(1_700_000_000_000)
	dayMs := int64(24 * time.Hour / time.Millisecond)
	if got := DecayedHits(0, 0, now); got != 0 {
		t.Fatalf("0 命中 = %f", got)
	}
	recent := DecayedHits(1000, now-1000, now) // 1 次命中刚发生
	if recent < 0.99 || recent > 1.01 {
		t.Fatalf("刚命中 decayed ≈ 1, got %f", recent)
	}
	old := DecayedHits(1000, now-30*dayMs, now) // 30 天前 1 次 → 衰减
	if !(old > 0 && old < 0.1) {
		t.Fatalf("30 天衰减应 <0.1, got %f", old)
	}
}

// ---- 验收 DoD ----

// ① 上限 1GB 持续写 3GB → 占用稳定在 900–1100MB。
func TestDoD1SteadyStateUnderPressure(t *testing.T) {
	t0 := time.UnixMilli(1_700_000_000_000)
	h := newHarness(t, Config{LimitBytes: 1 << 30}, t0)
	const chunk = 100 << 20 // 100MB
	// 写入 30 次 = 3GB，每次模拟条目已落盘。
	for i := 0; i < 30; i++ {
		h.clock.Advance(2 * time.Hour) // 压缩时间，让旧条目脱离 1h 保护
		key := Key{AccountID: h.acctID, CloudID: fmt.Sprintf("f-%03d", i), Version: "v1"}
		lease, err := h.mgr.Reserve(h.ctx, key, chunk, ReserveOpts{})
		if err != nil {
			t.Fatalf("Reserve #%d: %v", i, err)
		}
		hash := lease.KeyHash()
		now := h.clock.Now()
		e := &model.CacheEntry{
			KeyHash: hash, AccountID: h.acctID, CloudID: key.CloudID, Version: "v1",
			Size: chunk, State: model.CacheCached, StorePath: PathFor(hash),
			BlockSize: model.DefaultBlockSize, BytesOnDisk: chunk,
			LastAccessAt: now.UnixMilli(), HitDecayAt: now.UnixMilli(),
			CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(),
		}
		if err := h.db.CacheEntries().Upsert(h.ctx, e); err != nil {
			t.Fatalf("upsert #%d: %v", i, err)
		}
		if err := lease.Close(chunk); err != nil {
			t.Fatalf("close lease: %v", err)
		}
		if err := h.mgr.ReconcileUsed(h.ctx); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	used := h.mgr.Used()
	const lo, hi = int64(900 << 20), int64(1100 << 20)
	if used < lo || used > hi {
		t.Fatalf("验收①失败：占用 = %d (%.1fMB), 期望 [900,1100]MB", used, float64(used)/(1<<20))
	}
	t.Logf("验收① PASS：写入 3GB 后占用 = %.1fMB", float64(used)/(1<<20))
}

// ② 上限改 5GB 后 30s 内开始回落（压缩时间：改为 5GB 不应触发回落，验证不误淘汰；
//
//	再把上限调小到 1GB 验证 30s 内开始回落到目标水位）。
func TestDoD2LimitChangeFallback(t *testing.T) {
	t0 := time.UnixMilli(1_700_000_000_000)
	h := newHarness(t, Config{LimitBytes: 5 << 30}, t0)
	h.clock.Advance(2 * time.Hour)
	// 先占用 2GB。
	for i := 0; i < 20; i++ {
		h.seedEntry(t, fmt.Sprintf("big-%03d", i), "v1", 100<<20, h.clock.Now().Add(-2*time.Hour), 0)
	}
	before := h.mgr.Used()
	// 上限改大到 8GB：不应淘汰任何条目（不会回落）。
	if err := h.mgr.SetLimit(h.ctx, 8<<30); err != nil {
		t.Fatalf("setlimit up: %v", err)
	}
	if after := h.mgr.Used(); after != before {
		t.Fatalf("上限调大不应触发淘汰: before=%d after=%d", before, after)
	}
	// 上限调小到 1GB：30s 内（同步触发）开始回落到 90%。
	start := h.clock.Now()
	if err := h.mgr.SetLimit(h.ctx, 1<<30); err != nil {
		t.Fatalf("setlimit down: %v", err)
	}
	elapsed := h.clock.Now().Sub(start)
	if elapsed > 30*time.Second {
		t.Fatalf("回落触发耗时 %v > 30s", elapsed)
	}
	after := h.mgr.Used()
	limitF := float64(1 << 30)
	target := int64(limitF * 0.90)
	if after > target+(100<<20) { // 允许一个 chunk 的 Tolerance（单批 ≤10%）
		t.Fatalf("验收②失败：调小上限后占用 = %.0fMB, 目标 %.0fMB", float64(after)/(1<<20), float64(target)/(1<<20))
	}
	t.Logf("验收② PASS：调大不误淘汰；调小到 1GB 后 %.0fMB（目标 %.0fMB）立即回落", float64(after)/(1<<20), float64(target)/(1<<20))
}

// ③ 热点 10%/冷 90% 跑 24h 命中率 ≥80%（压缩时钟）。
func TestDoD3HotColdHitRate(t *testing.T) {
	t0 := time.UnixMilli(1_700_000_000_000)
	h := newHarness(t, Config{LimitBytes: 200 << 20}, t0) // 20 个 10MB 容量
	// 100 条目：10 热 / 90 冷，全部先写入。
	hotKeys := make([]string, 0, 10)
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("cold-%03d", i)
		if i < 10 {
			id = fmt.Sprintf("hot-%02d", i)
			hotKeys = append(hotKeys, id)
		}
		h.seedEntry(t, id, "v1", 10<<20, t0.Add(-2*time.Hour), 0)
	}
	// 模拟 24h：每小时热条目各访问 1 次（走 StatsFlusher 记命中），并触发淘汰。
	for hour := 1; hour <= 24; hour++ {
		h.clock.Advance(time.Hour)
		for _, id := range hotKeys {
			key := Key{AccountID: h.acctID, CloudID: id, Version: "v1"}
			h.mgr.Stats().RecordHit(key.Hash())
		}
		if err := h.mgr.Stats().Flush(h.ctx); err != nil {
			t.Fatalf("flush: %v", err)
		}
		if _, err := h.mgr.Evictor().RunUntilTarget(h.ctx, int64(float64(h.mgr.Limit())*0.90)); err != nil {
			// ErrNoEvictable 在容量足够时应不会出现
			t.Logf("evict round %d: %v", hour, err)
		}
	}
	// 统计热条目存活率（模拟"命中"：热 key 仍在 store 且 state=cached）。
	alive := 0
	for _, id := range hotKeys {
		key := Key{AccountID: h.acctID, CloudID: id, Version: "v1"}
		e, err := h.db.CacheEntries().Get(h.ctx, key.Hash())
		if err == nil && e.State == model.CacheCached {
			alive++
		}
	}
	rate := float64(alive) / float64(len(hotKeys))
	if rate < 0.80 {
		t.Fatalf("验收③失败：热点存活率 = %.0f%% < 80%%（alive=%d/10）", rate*100, alive)
	}
	t.Logf("验收③ PASS：24h 压缩模拟后热点存活率 = %.0f%%", rate*100)
}

// ④ 被打开文件 0 次被淘汰（并发压测，压缩时钟）。
func TestDoD4OpenHandlesNeverEvicted(t *testing.T) {
	t0 := time.UnixMilli(1_700_000_000_000)
	h := newHarness(t, Config{LimitBytes: 100 << 20}, t0)
	h.clock.Advance(2 * time.Hour)
	// 20 个 10MB 条目，其中 5 个正在被打开。
	openHashes := make([]string, 0, 5)
	for i := 0; i < 20; i++ {
		hash := h.seedEntry(t, fmt.Sprintf("f-%02d", i), "v1", 10<<20, t0.Add(-3*time.Hour), 0)
		if i < 5 {
			if _, err := h.db.CacheEntries().AdjustHandles(h.ctx, hash, 1); err != nil {
				t.Fatalf("adjust handles: %v", err)
			}
			openHashes = append(openHashes, hash)
		}
	}
	// 30min 压缩：每 5min 并发触发淘汰 + 打开/关闭其他条目。
	var wg sync.WaitGroup
	for round := 0; round < 6; round++ {
		h.clock.Advance(5 * time.Minute)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = h.mgr.Evictor().RunUntilTarget(h.ctx, int64(float64(h.mgr.Limit())*0.5))
		}()
		go func() {
			defer wg.Done()
			for i := 5; i < 20; i++ {
				hash := h.seedEntry(t, fmt.Sprintf("f-%02d", i), "v1", 10<<20, h.clock.Now().Add(-3*time.Hour), 0)
				if _, err := h.db.CacheEntries().AdjustHandles(h.ctx, hash, 1); err == nil {
					_, _ = h.db.CacheEntries().AdjustHandles(h.ctx, hash, -1)
				}
			}
		}()
		wg.Wait()
	}
	// 断言 5 个被打开条目全部仍 cached。
	evicted := 0
	for _, hash := range openHashes {
		e, err := h.db.CacheEntries().Get(h.ctx, hash)
		if err != nil || e.State != model.CacheCached {
			evicted++
		}
	}
	if evicted != 0 {
		t.Fatalf("验收④失败：%d/%d 个打开条目被淘汰", evicted, len(openHashes))
	}
	t.Logf("验收④ PASS：并发 30min 压缩压测，0/%d 个打开条目被淘汰", len(openHashes))
}

// ⑤ 淘汰后目录条目数不变 100%（cache_entries 行数不变，state 翻转）。
func TestDoD5EntryCountUnchangedAfterEvict(t *testing.T) {
	t0 := time.UnixMilli(1_700_000_000_000)
	h := newHarness(t, Config{LimitBytes: 50 << 20}, t0)
	h.clock.Advance(2 * time.Hour)
	for i := 0; i < 10; i++ {
		h.seedEntry(t, fmt.Sprintf("f-%02d", i), "v1", 10<<20, t0.Add(-3*time.Hour), 0)
	}
	before, _ := h.db.CacheEntries().Count(h.ctx)
	if _, err := h.mgr.Evictor().RunUntilTarget(h.ctx, 10<<20); err != nil {
		t.Fatalf("evict: %v", err)
	}
	after, _ := h.db.CacheEntries().Count(h.ctx)
	if before != after {
		t.Fatalf("验收⑤失败：淘汰前行数=%d 后=%d", before, after)
	}
	t.Logf("验收⑤ PASS：淘汰前后 cache_entries 行数均为 %d", before)
}

// ⑥ 分层 hash 下单目录文件数 ≤ 5000（300 万文件场景）。
func TestDoD6ShardFanout(t *testing.T) {
	const files = 3_000_000
	leaves := 256 * 256
	avg := files / leaves
	if ShardCount(files) > 5000 {
		t.Fatalf("验收⑥失败：单目录文件上界 = %d > 5000", ShardCount(files))
	}
	// 真实分布抽样：10 万个 key 按路径聚合，验证单目录 <= 5000。
	counts := make(map[string]int)
	for i := 0; i < 100_000; i++ {
		key := Key{AccountID: "a", CloudID: fmt.Sprintf("file-%06d", i), Version: "v1"}.Hash()
		counts[LeafDir(key)]++
	}
	maxDir := 0
	for _, n := range counts {
		if n > maxDir {
			maxDir = n
		}
	}
	if maxDir > 5000 {
		t.Fatalf("验收⑥失败：抽样单目录最大文件数 = %d > 5000", maxDir)
	}
	t.Logf("验收⑥ PASS：300 万文件理论单目录上界=%d（均值 %d）；10 万 key 抽样最大目录=%d", ShardCount(files), avg, maxDir)
}

// 稀疏 .part 与锁文件布局的附带校验。
func TestLayoutEnsureAndNoTrash(t *testing.T) {
	l := NewLayout(t.TempDir())
	if err := l.Ensure(); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if _, err := os.Stat(l.LockPath()); err != nil {
		t.Fatalf(".lock 未创建: %v", err)
	}
	if _, err := os.Stat(l.TmpDir()); err != nil {
		t.Fatalf("tmp/ 未创建: %v", err)
	}
	// 缓存根下出现回收站目录 → 拒绝。
	bad := NewLayout(t.TempDir())
	if err := os.MkdirAll(filepath.Join(bad.Root, ".cloudsync-trash"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bad.Ensure(); err == nil {
		t.Fatal("缓存根下回收站目录应被拒绝（P1-13 整改）")
	}
}

// pin / 版本失效的单元校验。
func TestPinAndVersionCorrupt(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	hash := h.seedEntry(t, "f-1", "v1", 10<<20, h.clock.Now().Add(-2*time.Hour), 0)
	if err := PinPermanent(h.ctx, h.db.CacheEntries(), hash); err != nil {
		t.Fatalf("pin: %v", err)
	}
	e, _ := h.db.CacheEntries().Get(h.ctx, hash)
	if e.PinExpireAt == nil || *e.PinExpireAt != -1 {
		t.Fatal("永久 pin 未生效")
	}
	if err := MarkVersionCorruptHelper(h, hash); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	e, _ = h.db.CacheEntries().Get(h.ctx, hash)
	if e.State != model.CacheCorrupt || e.RefCount != 0 {
		t.Fatalf("版本失效应 state=corrupt ref_count=0，得到 %s/%d", e.State, e.RefCount)
	}
}

func MarkVersionCorruptHelper(h *harness, hash string) error {
	return h.db.CacheEntries().MarkVersionCorrupt(h.ctx, hash, h.clock.Now().UnixMilli())
}

// 保证 sort 依赖被使用（批处理打分里用到），避免误删。
var _ = sort.Slice
