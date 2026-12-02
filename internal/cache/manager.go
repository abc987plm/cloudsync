package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// 缓存哨兵错误。
var (
	// ErrCacheFull 表示后台/预取任务因缓存已满被拒（用户显式 Critical 写不受此限）。
	ErrCacheFull = errors.New("cache: 缓存已满且无可淘汰项")
	// ErrNoEvictable 表示淘汰器候选耗尽仍未达标（UAT-20）。
	ErrNoEvictable = errors.New("cache: 缓存已满且无可用淘汰候选")
)

// Config 是缓存管理器配置（上限可运行时变更，FR-41）。
type Config struct {
	// LimitBytes 是缓存上限（字节）；默认 1GB。
	LimitBytes int64
	// MaxSingleFileRatio 是"大文件"阈值占上限比例（默认 0.25）。
	// 超过阈值的单文件允许不预占，避免大文件挤死小文件（SDD §8.4 步骤 1）。
	MaxSingleFileRatio float64
	// EvictTrigger 是触发淘汰的水位（默认 0.95）；EvictTarget 是目标水位（默认 0.90），滞回避免抖动。
	EvictTrigger float64
	EvictTarget  float64
	// EvictWait 是 Reserve 内同步淘汰的最长等待（默认 10s）。
	EvictWait time.Duration
	// FlushInterval 是命中计数落库间隔（默认 30s）。
	FlushInterval time.Duration
}

// DefaultConfig 返回默认配置（1GB 上限）。
func DefaultConfig() Config {
	return Config{
		LimitBytes:         1 << 30,
		MaxSingleFileRatio: 0.25,
		EvictTrigger:       0.95,
		EvictTarget:        0.90,
		EvictWait:          10 * time.Second,
		FlushInterval:      30 * time.Second,
	}
}

// normalize 填充零值为默认值并夹紧非法值。
func (c *Config) normalize() {
	if c.LimitBytes <= 0 {
		c.LimitBytes = 1 << 30
	}
	if c.MaxSingleFileRatio <= 0 || c.MaxSingleFileRatio >= 1 {
		c.MaxSingleFileRatio = 0.25
	}
	if c.EvictTrigger <= 0 || c.EvictTrigger > 1 {
		c.EvictTrigger = 0.95
	}
	if c.EvictTarget <= 0 || c.EvictTarget >= c.EvictTrigger {
		c.EvictTarget = c.EvictTrigger * (0.90 / 0.95)
	}
	if c.EvictWait <= 0 {
		c.EvictWait = 10 * time.Second
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 30 * time.Second
	}
}

// ReserveOpts 是 Reserve 的选项。
type ReserveOpts struct {
	// Critical=true 表示用户显式打开——允许短时超限 5%（SDD §8.4 步骤 3），
	// 且绕过"大文件不预占"的常规拒绝。
	Critical bool
}

// Lease 是一次预留的句柄；Close 结算实际用量。
// 并发安全：Close 幂等。
type Lease struct {
	mgr      *Manager
	size     int64
	keyHash  string
	critical bool
	large    bool
	closed   bool
	mu       sync.Mutex
}

// KeyHash 返回本次预留的缓存键。
func (l *Lease) KeyHash() string { return l.keyHash }

// IsLarge 表示本次写入被标记为大文件（未预占）。
func (l *Lease) IsLarge() bool { return l.large }

// Close 结算预留：actual 为实际落盘字节（<=size 正常；大文件按实际）。
// 幂等：多次调用只结算一次。
func (l *Lease) Close(actual int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if actual < 0 {
		actual = 0
	}
	l.mgr.settle(l.size, actual)
	return nil
}

// Manager 是缓存数据面门面。所有增加缓存占用的写入都必须经 Reserve（SDD §8.4 唯一入口）。
type Manager struct {
	store  store.CacheEntryStore
	layout *Layout
	clock  Clock
	cfg    Config
	cfgMu  sync.RWMutex

	used     atomic.Int64 // 当前实际占用（bytes_on_disk 之和，由 Reserve/evict 维护）
	reserved atomic.Int64 // 已预留未结算的字节

	stats   *Stats
	flusher *StatsFlusher
	evictor *Evictor

	// 命中刷盘 goroutine 生命周期
	stop     chan struct{}
	stopOnce sync.Once
}

// NewManager 构造管理器；store 与 root 必填，clock 为 nil 用真实时钟。
func NewManager(st store.CacheEntryStore, root string, cfg Config, clock Clock) (*Manager, error) {
	if st == nil {
		return nil, model.E(model.CodeParamInvalid, "cache.Manager 需要 store.CacheEntryStore")
	}
	cfg.normalize()
	if clock == nil {
		clock = realClock{}
	}
	layout := NewLayout(root)
	if err := layout.Ensure(); err != nil {
		return nil, err
	}
	stats := &Stats{}
	m := &Manager{
		store: st, layout: layout, clock: clock, cfg: cfg,
		stats: stats, flusher: NewStatsFlusher(st, stats, clock),
		stop: make(chan struct{}),
	}
	m.evictor = NewEvictor(st, layout, clock, stats, &m.used)
	// 从 store 重建实际占用（崩溃恢复，SDD §8.4 L2761）。
	used, err := st.SumBytesOnDisk(context.Background())
	if err != nil {
		return nil, err
	}
	m.used.Store(used)
	// panic 兜底（P1 十八轮）：命中计数落库循环是常驻 goroutine。它炸掉的
	// 后果只是统计停更（淘汰决策按内存计数仍可继续），绝不能带走进程。
	// 本包不持有 logger（Manager 只依赖 store/clock），传 nil 回落默认日志器。
	go logx.Guard("cache_flush", nil, m.flushLoop)
	return m, nil
}

func (m *Manager) flushLoop() {
	ticker := time.NewTicker(m.currentConfig().FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = m.flusher.Flush(context.Background())
		case <-m.stop:
			return
		}
	}
}

func (m *Manager) currentConfig() Config {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	return m.cfg
}

// Close 停止后台刷新（幂等）。
func (m *Manager) Close() {
	m.stopOnce.Do(func() { close(m.stop) })
	_ = m.flusher.Flush(context.Background())
}

// Layout 返回布局。
func (m *Manager) Layout() *Layout { return m.layout }

// Stats 返回统计刷新器。
func (m *Manager) Stats() *StatsFlusher { return m.flusher }

// Used 返回当前占用。
func (m *Manager) Used() int64 { return m.used.Load() }

// Limit 返回当前上限。
func (m *Manager) Limit() int64 { return m.currentConfig().LimitBytes }

// CachePolicyHybrid 是唯一实现的淘汰策略 token（openapi policy 枚举之一）。
const CachePolicyHybrid = "hybrid"

// Policy 返回当前生效的淘汰策略 token（openapi `lru|lfu|hybrid`）。
//
// 为什么恒为 hybrid：本包的淘汰打分（见 score.go）同时用 recency(w1=0.5)、
// frequency(w2=0.3)、size(w3=0.2) 三项加权（SDD §8.3），是标准 hybrid，
// 既不是纯 LRU 也不是纯 LFU。Config 目前没有 policy 字段（策略不可选），
// 所以这里返回唯一实现，而不是回一个「听起来更简单」的 lru 去骗 UI。
func (m *Manager) Policy() string { return CachePolicyHybrid }

// SetLimit 动态变更上限并立即投递淘汰到新目标水位（FR-41：30s 内开始回落）。
// 同步触发首轮淘汰，保证"开始回落"可观测；后台 ticker 继续维持水位。
func (m *Manager) SetLimit(ctx context.Context, limit int64) error {
	if limit <= 0 {
		return model.E(model.CodeParamInvalid, "缓存上限必须为正数")
	}
	m.cfgMu.Lock()
	m.cfg.LimitBytes = limit
	target := int64(float64(limit) * m.cfg.EvictTarget)
	m.cfgMu.Unlock()
	_, err := m.evictor.Run(ctx, target)
	return err
}

// settle 结算预留：used += actual；reserved -= size。
func (m *Manager) settle(size, actual int64) {
	m.reserved.Add(-size)
	m.used.Add(actual)
}

// Reserve 为一次写入预留空间（**唯一能增加缓存占用的入口**，SDD §8.4）。
//
// 逻辑：
//  1. size > 上限*ratio → 标记 large，不预占（避免大文件挤死小文件）；
//  2. used+reserved+size > 上限*trigger → 同步淘汰到上限*target（最多等 EvictWait）；
//  3. 仍不足 → Critical 允许短时超限 5%，否则 ErrCacheFull；
//  4. 预留记账 reserved += size（崩溃后由 SumBytesOnDisk 重建）。
func (m *Manager) Reserve(ctx context.Context, key Key, size int64, opts ReserveOpts) (*Lease, error) {
	if err := key.Validate(); err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, model.E(model.CodeParamInvalid, "缓存写入大小必须为正数")
	}
	cfg := m.currentConfig()
	large := float64(size) > float64(cfg.LimitBytes)*cfg.MaxSingleFileRatio

	// 大文件不预占：直接放行（但仍受 Critical 语义约束的硬上限保护）。
	if large && !opts.Critical {
		return &Lease{mgr: m, size: size, keyHash: key.Hash(), large: true}, nil
	}

	trigger := int64(float64(cfg.LimitBytes) * cfg.EvictTrigger)
	target := int64(float64(cfg.LimitBytes) * cfg.EvictTarget)

	// 同步淘汰（带超时）。目标水位必须**扣掉本次预占**：否则当 used 已在
	// [target, trigger) 区间时，Run(target) 会认为已达标而不淘汰，导致本次写入
	// 直接顶到 trigger 之上被误拒（DoD① 的稳态场景）。
	for m.used.Load()+m.reserved.Load()+size > trigger {
		runTarget := target - size - m.reserved.Load()
		if runTarget < 0 {
			runTarget = 0
		}
		runCtx, cancel := context.WithTimeout(ctx, cfg.EvictWait)
		rep, err := m.evictor.Run(runCtx, runTarget)
		cancel()
		if err != nil && !errors.Is(err, ErrNoEvictable) {
			return nil, err
		}
		if rep.FreedBytes == 0 {
			break // 无可淘汰项，跳出走下面的拒绝/Critical 判定
		}
	}

	used := m.used.Load() + m.reserved.Load()
	hardLimit := trigger
	if opts.Critical {
		hardLimit = int64(float64(cfg.LimitBytes) * 1.05) // 用户显式打开：允许短时超限 5%
	}
	if used+size > hardLimit {
		m.stats.addFullReject()
		return nil, model.Wrap(model.CodeParamQuotaExceeded, ErrCacheFull, "缓存已满（占用 %d，上限 %d）", used, cfg.LimitBytes)
	}

	m.reserved.Add(size)
	return &Lease{mgr: m, size: size, keyHash: key.Hash(), critical: opts.Critical}, nil
}

// Evictor 返回淘汰器（测试/后台直接驱动用）。
func (m *Manager) Evictor() *Evictor { return m.evictor }

// SetDehydrateHook 把脱水钩子装到淘汰器（M3 T-21）。
// 由 app 在按 PlaceholderController.Effective() 选定路径后注入。
func (m *Manager) SetDehydrateHook(h DehydrateHook) { m.evictor.SetDehydrateHook(h) }

// EvictPreview 返回淘汰影响面（候选数/字节数），不删除任何内容。
func (m *Manager) EvictPreview(ctx context.Context) (*EvictReport, error) {
	rep, err := m.evictor.Preview(ctx, 2000)
	if err != nil {
		return nil, err
	}
	return &rep, nil
}

// ReconcileUsed 从 store 重算占用（启动或一致性校验后调用）。
func (m *Manager) ReconcileUsed(ctx context.Context) error {
	used, err := m.store.SumBytesOnDisk(ctx)
	if err != nil {
		return err
	}
	m.used.Store(used)
	return nil
}

// TryOpen 记录一次打开（open_handles++）；调用方需在关闭时调 CloseHandle。
func (m *Manager) TryOpen(ctx context.Context, keyHash string) (func(context.Context) error, error) {
	if _, err := m.store.AdjustHandles(ctx, keyHash, 1); err != nil {
		return nil, err
	}
	var once sync.Once
	return func(ctx context.Context) error {
		var err error
		once.Do(func() { _, err = m.store.AdjustHandles(ctx, keyHash, -1) })
		return err
	}, nil
}
