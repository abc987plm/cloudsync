package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// 隔离与熔断参数（SDD 增量 §4.4 崩溃补偿设计）。
const (
	// panicDisableThreshold 是连续 panic 次数达到该值后熔断驱动。
	panicDisableThreshold = 3
	// panicDisableDuration 是熔断持续时长。
	panicDisableDuration = 30 * time.Minute
	// statsSampleSize 是延迟直方图的环形缓冲长度（够算 P95）。
	statsSampleSize = 512
)

// SafeCall 执行一次驱动调用，把 panic 转成 DRIVER_PANIC 错误。
//
// 这是方案 A（单进程内置驱动）下崩溃隔离的**唯一屏障**：一个驱动里的空指针、
// 越界或除零会直接带走整个守护进程，而进程一挂同步盘全部失效。
// 因此每一次驱动调用都必须经过本函数（Guard 包装器已自动保证）。
func SafeCall(fn func() error) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = model.E(model.CodeDriverPanic, "%v", rec).WithCause(
				fmt.Errorf("panic: %v\n%s", rec, debug.Stack()))
		}
	}()
	return fn()
}

// SafeCallCtx 在 SafeCall 基础上加超时：ctx 无 deadline 时使用 timeout。
func SafeCallCtx(ctx context.Context, timeout time.Duration, fn func(context.Context) error) error {
	callCtx := ctx
	if timeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}
	return SafeCall(func() error { return fn(callCtx) })
}

// Stats 是按方法名统计的调用指标（成功/失败数 + 延迟分位）。
//
// 只保留最近 statsSampleSize 个样本用于分位计算：分位数本来就只需要近似值，
// 而全量保存会把内存拖成"跑一天涨一截"的类型。
type Stats struct {
	mu  sync.Mutex
	ops map[string]*opStat
}

// opStat 是单个方法的统计。
type opStat struct {
	calls  atomic.Int64
	errs   atomic.Int64
	panics atomic.Int64
	total  atomic.Int64 // 累计耗时（纳秒）
	mu     sync.Mutex
	ring   []time.Duration
	next   int
}

// NewStats 创建指标容器。
func NewStats() *Stats {
	return &Stats{ops: make(map[string]*opStat, 32)}
}

// stat 取（或创建）某方法的统计槽。
func (s *Stats) stat(op string) *opStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.ops[op]
	if !ok {
		st = &opStat{ring: make([]time.Duration, 0, statsSampleSize)}
		s.ops[op] = st
	}
	return st
}

// observe 记录一次调用。
func (s *Stats) observe(op string, d time.Duration, err error, panicked bool) {
	st := s.stat(op)
	st.calls.Add(1)
	st.total.Add(d.Nanoseconds())
	if err != nil {
		st.errs.Add(1)
	}
	if panicked {
		st.panics.Add(1)
	}
	st.mu.Lock()
	if len(st.ring) < statsSampleSize {
		st.ring = append(st.ring, d)
	} else {
		st.ring[st.next] = d
		st.next = (st.next + 1) % statsSampleSize
	}
	st.mu.Unlock()
}

// OpSnapshot 是单个方法对外暴露的指标快照。
type OpSnapshot struct {
	Op     string  `json:"op"`
	Calls  int64   `json:"calls"`
	Errors int64   `json:"errors"`
	Panics int64   `json:"panics"`
	AvgMs  float64 `json:"avgMs"`
	P50Ms  float64 `json:"p50Ms"`
	P95Ms  float64 `json:"p95Ms"`
	MaxMs  float64 `json:"maxMs"`
}

// Snapshot 导出全部方法的指标（按方法名排序，便于比对与断言）。
func (s *Stats) Snapshot() []OpSnapshot {
	s.mu.Lock()
	names := make([]string, 0, len(s.ops))
	for k := range s.ops {
		names = append(names, k)
	}
	s.mu.Unlock()
	sort.Strings(names)
	out := make([]OpSnapshot, 0, len(names))
	for _, name := range names {
		s.mu.Lock()
		st := s.ops[name]
		s.mu.Unlock()
		if st == nil {
			continue
		}
		snap := OpSnapshot{Op: name, Calls: st.calls.Load(), Errors: st.errs.Load(), Panics: st.panics.Load()}
		if c := snap.Calls; c > 0 {
			snap.AvgMs = float64(st.total.Load()) / float64(c) / 1e6
		}
		st.mu.Lock()
		samples := make([]time.Duration, len(st.ring))
		copy(samples, st.ring)
		st.mu.Unlock()
		if len(samples) > 0 {
			sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
			snap.P50Ms = float64(samples[len(samples)*50/100]) / 1e6
			snap.P95Ms = float64(samples[len(samples)*95/100]) / 1e6
			snap.MaxMs = float64(samples[len(samples)-1]) / 1e6
		}
		out = append(out, snap)
	}
	return out
}

// Breaker 是驱动级熔断器：连续 panic 达阈值后禁用一段时间（DRIVER_PANIC_DISABLED）。
type Breaker struct {
	mu         sync.Mutex
	streak     int
	disabledTo time.Time
	now        func() time.Time
}

// NewBreaker 创建熔断器。
func NewBreaker() *Breaker {
	return &Breaker{now: time.Now}
}

// Allow 判断当前是否允许调用；不允许时返回 DRIVER_PANIC_DISABLED。
func (b *Breaker) Allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.disabledTo.IsZero() {
		return nil
	}
	if b.now().Before(b.disabledTo) {
		remain := b.disabledTo.Sub(b.now()).Round(time.Second)
		return model.E(model.CodeDriverPanicDisabled, "驱动已熔断，剩余 %s", remain)
	}
	// 熔断到期：清零并放行。
	b.disabledTo = time.Time{}
	b.streak = 0
	return nil
}

// Record 记录一次调用结果：panicked 时累加连击，否则清零。
func (b *Breaker) Record(panicked bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !panicked {
		b.streak = 0
		return
	}
	b.streak++
	if b.streak >= panicDisableThreshold {
		b.disabledTo = b.now().Add(panicDisableDuration)
		b.streak = 0
	}
}

// State 返回 (当前连击数, 熔断到期时刻)。
func (b *Breaker) State() (int, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.streak, b.disabledTo
}

// Reset 手动解除熔断（POST /drivers/{id}/reset-breaker）。
func (b *Breaker) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.streak = 0
	b.disabledTo = time.Time{}
}

// GuardOptions 是 Guard 的行为开关。
type GuardOptions struct {
	// Timeout 是单次调用超时，0 表示用 DefaultTimeout。
	Timeout time.Duration
	// Stats 可注入共享指标容器；nil 时新建。
	Stats *Stats
	// Breaker 可注入共享熔断器；nil 时新建。
	Breaker *Breaker
}

// guarded 是 Driver 的装饰器：每个方法都经过 SafeCall + 超时 + 指标 + 熔断。
type guarded struct {
	inner Driver
	opt   GuardOptions
}

// Guard 包装驱动实例，使其所有调用都被 panic 隔离。
func Guard(d Driver, opt GuardOptions) Driver {
	if opt.Timeout <= 0 {
		opt.Timeout = DefaultTimeout
	}
	if opt.Stats == nil {
		opt.Stats = NewStats()
	}
	if opt.Breaker == nil {
		opt.Breaker = NewBreaker()
	}
	return &guarded{inner: d, opt: opt}
}

// ResetBreaker 清除受守护实例的熔断状态（`POST /drivers/{driveId}/reset-breaker`）。
//
// 返回 (重置前的连击数, 是否命中了受守护实例)。非 Guard 包装的实例返回 ok=false
// ——调用方据此区分"这个实例没有熔断器"与"熔断器已清零"，不要静默当成功。
//
// 注意熔断器是**per 实例**的（Guard 在未注入 Breaker 时自己 New 一个），
// 所以"重置某个 driveId"在服务层是"遍历所有该 driveId 的账号实例逐个重置"，
// 不存在全局开关可清。
func ResetBreaker(d Driver) (panicCount int, ok bool) {
	g, isGuarded := d.(*guarded)
	if !isGuarded {
		return 0, false
	}
	streak, _ := g.opt.Breaker.State()
	g.opt.Breaker.Reset()
	return streak, true
}

// BreakerState 返回受守护实例的熔断状态（open/half_open/closed）与连击数。
//
// 语义映射（与 openapi `breakerState` 枚举对齐）：
//   - 熔断未到期        → open
//   - 有连击但未熔断    → half_open（下次调用会真正试一次）
//   - 无连击且未熔断    → closed
func BreakerState(d Driver) (state string, panicCount int, ok bool) {
	g, isGuarded := d.(*guarded)
	if !isGuarded {
		return "closed", 0, false
	}
	streak, until := g.opt.Breaker.State()
	now := g.opt.Breaker.now()
	switch {
	case !until.IsZero() && now.Before(until):
		return "open", streak, true
	case streak > 0:
		return "half_open", streak, true
	default:
		return "closed", 0, true
	}
}

// GuardedMeta 返回包装器持有的元信息（测试与矩阵导出用）。
func GuardedMeta(d Driver) (Meta, bool) {
	if g, ok := d.(*guarded); ok {
		return g.inner.Meta(), true
	}
	return Meta{}, false
}

// call 是所有受保护调用的统一入口。
func (g *guarded) call(ctx context.Context, op string, fn func(ctx context.Context) error) error {
	if err := g.opt.Breaker.Allow(); err != nil {
		return err
	}
	start := time.Now()
	err := SafeCallCtx(ctx, g.opt.Timeout, fn)
	dur := time.Since(start)
	panicked := err != nil && errors.Is(err, model.E(model.CodeDriverPanic))
	g.opt.Stats.observe(op, dur, err, panicked)
	g.opt.Breaker.Record(panicked)
	return err
}

// Meta 实现 Driver。
func (g *guarded) Meta() (m Meta) {
	// Meta 是纯内存读，不经过熔断（否则熔断后连"这是哪个驱动"都查不到）。
	return g.inner.Meta()
}

// Init 实现 Driver。
func (g *guarded) Init(ctx context.Context, cfg model.AccountConfig) error {
	return g.call(ctx, "Init", func(ctx context.Context) error { return g.inner.Init(ctx, cfg) })
}

// Close 实现 Driver。
func (g *guarded) Close() error {
	var err error
	_ = g.call(context.Background(), "Close", func(context.Context) error {
		err = g.inner.Close()
		return err
	})
	return err
}

// Capability 实现 Driver（纯内存读，不进指标）。
func (g *guarded) Capability() model.Capability { return g.inner.Capability() }

// Probe 实现 Driver。
func (g *guarded) Probe(ctx context.Context, spaceID string) (caps model.Capability, err error) {
	err = g.call(ctx, "Probe", func(ctx context.Context) error {
		var e error
		caps, e = g.inner.Probe(ctx, spaceID)
		return e
	})
	return caps, err
}

// Spaces 实现 Driver。
func (g *guarded) Spaces(ctx context.Context) (out []model.SpaceInfo, err error) {
	err = g.call(ctx, "Spaces", func(ctx context.Context) error {
		var e error
		out, e = g.inner.Spaces(ctx)
		return e
	})
	return out, err
}

// AuthFlow 实现 Driver。
func (g *guarded) AuthFlow(ctx context.Context, req AuthRequest) (out AuthSession, err error) {
	err = g.call(ctx, "AuthFlow", func(ctx context.Context) error {
		var e error
		out, e = g.inner.AuthFlow(ctx, req)
		return e
	})
	return out, err
}

// Quota 实现 Driver。
func (g *guarded) Quota(ctx context.Context, spaceID string) (out model.Quota, err error) {
	err = g.call(ctx, "Quota", func(ctx context.Context) error {
		var e error
		out, e = g.inner.Quota(ctx, spaceID)
		return e
	})
	return out, err
}

// AuthProbe 实现 Driver。
func (g *guarded) AuthProbe(ctx context.Context) (out *model.AuthProbeResult, err error) {
	err = g.call(ctx, "AuthProbe", func(ctx context.Context) error {
		var e error
		out, e = g.inner.AuthProbe(ctx)
		return e
	})
	return out, err
}

// List 实现 Driver。
func (g *guarded) List(ctx context.Context, dir model.CloudPath, page model.Page) (out *model.ListResult, err error) {
	err = g.call(ctx, "List", func(ctx context.Context) error {
		var e error
		out, e = g.inner.List(ctx, dir, page)
		return e
	})
	return out, err
}

// Stat 实现 Driver。
func (g *guarded) Stat(ctx context.Context, p model.CloudPath) (out *model.CloudEntry, err error) {
	err = g.call(ctx, "Stat", func(ctx context.Context) error {
		var e error
		out, e = g.inner.Stat(ctx, p)
		return e
	})
	return out, err
}

// Delta 实现 Driver。
func (g *guarded) Delta(ctx context.Context, cursor model.DeltaCursor, budget model.DeltaBudget) (out *model.DeltaResult, err error) {
	err = g.call(ctx, "Delta", func(ctx context.Context) error {
		var e error
		out, e = g.inner.Delta(ctx, cursor, budget)
		return e
	})
	return out, err
}

// Mkdir 实现 Driver。
func (g *guarded) Mkdir(ctx context.Context, dir model.CloudPath, name string) (out *model.CloudEntry, err error) {
	err = g.call(ctx, "Mkdir", func(ctx context.Context) error {
		var e error
		out, e = g.inner.Mkdir(ctx, dir, name)
		return e
	})
	return out, err
}

// Move 实现 Driver。
func (g *guarded) Move(ctx context.Context, from, to model.CloudPath) error {
	return g.call(ctx, "Move", func(ctx context.Context) error { return g.inner.Move(ctx, from, to) })
}

// Copy 实现 Driver。
func (g *guarded) Copy(ctx context.Context, from, to model.CloudPath) error {
	return g.call(ctx, "Copy", func(ctx context.Context) error { return g.inner.Copy(ctx, from, to) })
}

// Delete 实现 Driver。
func (g *guarded) Delete(ctx context.Context, p model.CloudPath, opts DeleteOptions) error {
	return g.call(ctx, "Delete", func(ctx context.Context) error { return g.inner.Delete(ctx, p, opts) })
}

// Upload 实现 Driver。
func (g *guarded) Upload(ctx context.Context, sess UploadSession, r io.ReaderAt) (out *model.CloudEntry, err error) {
	err = g.call(ctx, "Upload", func(ctx context.Context) error {
		var e error
		out, e = g.inner.Upload(ctx, sess, r)
		return e
	})
	return out, err
}

// Download 实现 Driver。
func (g *guarded) Download(ctx context.Context, p model.CloudPath, w io.Writer, opts DownloadOptions) error {
	return g.call(ctx, "Download", func(ctx context.Context) error {
		return g.inner.Download(ctx, p, w, opts)
	})
}

// DownloadRange 实现 Driver。
func (g *guarded) DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (n int, err error) {
	err = g.call(ctx, "DownloadRange", func(ctx context.Context) error {
		var e error
		n, e = g.inner.DownloadRange(ctx, p, offset, length, dst)
		return e
	})
	return n, err
}

// CreateUploadSession 实现 Driver。
func (g *guarded) CreateUploadSession(ctx context.Context, p model.CloudPath, size int64, plan model.Plan) (out model.UploadSessionData, err error) {
	err = g.call(ctx, "CreateUploadSession", func(ctx context.Context) error {
		var e error
		out, e = g.inner.CreateUploadSession(ctx, p, size, plan)
		return e
	})
	return out, err
}

// ResumeUploadSession 实现 Driver。
func (g *guarded) ResumeUploadSession(ctx context.Context, d model.UploadSessionData, p model.CloudPath, size int64) (ok bool, err error) {
	err = g.call(ctx, "ResumeUploadSession", func(ctx context.Context) error {
		var e error
		ok, e = g.inner.ResumeUploadSession(ctx, d, p, size)
		return e
	})
	return ok, err
}

// CompleteUpload 实现 Driver。
func (g *guarded) CompleteUpload(ctx context.Context, d model.UploadSessionData) (out *model.CloudEntry, err error) {
	err = g.call(ctx, "CompleteUpload", func(ctx context.Context) error {
		var e error
		out, e = g.inner.CompleteUpload(ctx, d)
		return e
	})
	return out, err
}

// AbortUpload 实现 Driver。
func (g *guarded) AbortUpload(ctx context.Context, d model.UploadSessionData) error {
	return g.call(ctx, "AbortUpload", func(ctx context.Context) error { return g.inner.AbortUpload(ctx, d) })
}

// 编译期断言：guarded 必须完整实现 Driver。
var _ Driver = (*guarded)(nil)
