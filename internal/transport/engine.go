// Package transport 实现 M1 的**单线程**传输引擎（T-08）。
//
// 能力边界（M1 明确不做）：不做多线程并发、不做限速、不做优先级队列、
// 不做跨账号中转。这些是 T-17/T-21 的范围。M1 的目标是"一个任务从入队到
// 落地字节级正确"，而不是"吞吐最大化"。
//
// 分层：transport 只依赖 model / store / driver。
// 禁止 import sync / api —— 引擎不认识"同步盘"也不认识 HTTP。
//
// 核心不变式（每一条都有单测兜底）：
//  1. 任务状态只经 store 变更，进程内状态永远是 DB 的投影（重启后靠 running→queued 恢复）；
//  2. 每次失败都恰好落到一条 ErrorPolicy 上（retry / backoff / 停账号 / 终态失败）；
//  3. 断点续传靠"本地指纹 + 分片位图"两件东西：指纹变了就作废重来，
//     位图决定跳过哪些分片（重启后最多重传 1 个分片）；
//  4. 进度事件最多每 500ms 一次，避免把 UI 的 IPC 通道打爆。

package transport

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// 引擎默认参数。
const (
	// DefaultProgressTick 是进度落库/上报的最小间隔（500ms，与 T-10 的进度条刷新同频）。
	DefaultProgressTick = 500 * time.Millisecond
	// DefaultRetryBase 是退避基数（0.5s，指数增长）。
	DefaultRetryBase = 500 * time.Millisecond
	// DefaultMaxAttempt 是单任务最大尝试次数（含首次）。
	DefaultMaxAttempt = 5
	// maxBackoff 是退避上限（避免把任务挂死一天）。
	maxBackoff = 30 * time.Second
	// eventBuffer 是事件通道缓冲；满了就丢弃进度事件（状态由 DB 兜底）。
	eventBuffer = 256
)

// DriverProvider 按账号取驱动实例。
//
// 为什么用接口而不是直接拿 driver.Registry：注册表只负责"造"，账号级的
// 实例缓存/复用（一个账号一个 stateful 实例）在 app 装配层；引擎只管"要一个能用的"。
type DriverProvider interface {
	// Driver 返回该账号已 Init 的驱动实例（实现方负责缓存与并发安全）。
	Driver(ctx context.Context, accountID string) (driver.Driver, error)
}

// AccountStatusHook 是"停账号"策略的执行者（由 app 注入，写 accounts 表并发通知）。
//
// 引擎不碰 accounts 表：账号状态是业务层的概念，引擎只上报"这个账号出什么事了"。
type AccountStatusHook func(accountID string, status model.AccountStatus, reason string)

// Options 是引擎的构造参数。
type Options struct {
	// Store 是索引库（必填）。
	Store store.Store
	// Drivers 是驱动提供者（必填）。
	Drivers DriverProvider
	// ProgressTick 覆盖默认 500ms。
	ProgressTick time.Duration
	// RetryBase 覆盖默认 500ms。
	RetryBase time.Duration
	// MaxAttempt 覆盖默认 5 次。
	MaxAttempt int
	// Now 可注入时钟（测试用）。
	Now func() time.Time
	// OnAccountStatus 可为 nil（此时"停账号"策略只记日志与事件，不改库）。
	OnAccountStatus AccountStatusHook
	// Logger 可为 nil。
	Logger Logger
}

// Logger 是引擎依赖的最小日志面（避免直接依赖 logx，便于测试注入）。
type Logger interface {
	Warn(msg string, kv ...any)
	Info(msg string, kv ...any)
}

// nopLogger 是默认日志实现。
type nopLogger struct{}

// Warn 实现 Logger。
func (nopLogger) Warn(string, ...any) {}

// Info 实现 Logger。
func (nopLogger) Info(string, ...any) {}

// Engine 是单线程传输引擎。
type Engine struct {
	opts Options
	q    *queue

	mu       sync.Mutex
	running  map[string]context.CancelFunc
	started  bool
	stopping bool
	root     context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	events   chan Event
	closeOne sync.Once

	statMu sync.Mutex
	stats  Stats
}

// Stats 是引擎的累计计数器（UI 的"已完成/失败"用）。
type Stats struct {
	// Done 是成功完成的任务数。
	Done int64 `json:"done"`
	// Failed 是终态失败的任务数。
	Failed int64 `json:"failed"`
	// Canceled 是被取消的任务数。
	Canceled int64 `json:"canceled"`
	// Retried 是重试次数。
	Retried int64 `json:"retried"`
}

// New 构造引擎（不启动 worker，需调用 Start）。
func New(opts Options) (*Engine, error) {
	if opts.Store == nil {
		return nil, model.E(model.CodeParamInvalid, "transport: Store 不得为空")
	}
	if opts.Drivers == nil {
		return nil, model.E(model.CodeParamInvalid, "transport: Drivers 不得为空")
	}
	if opts.ProgressTick <= 0 {
		opts.ProgressTick = DefaultProgressTick
	}
	if opts.RetryBase <= 0 {
		opts.RetryBase = DefaultRetryBase
	}
	if opts.MaxAttempt <= 0 {
		opts.MaxAttempt = DefaultMaxAttempt
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = nopLogger{}
	}
	return &Engine{
		opts:    opts,
		q:       newQueue(),
		running: make(map[string]context.CancelFunc, 8),
		events:  make(chan Event, eventBuffer),
	}, nil
}

// now 返回当前时间。
func (e *Engine) now() time.Time { return e.opts.Now() }

// Events 返回事件流（消费方负责持续读取，否则进度事件会被丢弃）。
func (e *Engine) Events() <-chan Event { return e.events }

// Stats 返回累计计数器快照。
func (e *Engine) Stats() Stats {
	e.statMu.Lock()
	defer e.statMu.Unlock()
	return e.stats
}

// QueueDepth 返回待执行任务数（内存队列长度，`GET /system/metrics` 用）。
//
// 语义边界：这是**内存队列**深度，不含"已落库为 queued 但尚未装进队列"的
// 任务（重启后由 Start 的装载阶段一次性入队）。要"库里还有多少没做"请查
// transfer_tasks 的 state 分布，不要把这个数字当权威。
func (e *Engine) QueueDepth() int {
	if e.q == nil {
		return 0
	}
	return e.q.len()
}

// RunningCount 返回在飞任务数（已取到槽位、正在执行的 worker 条目）。
func (e *Engine) RunningCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.running)
}

// addStat 累加计数器。
func (e *Engine) addStat(fn func(*Stats)) {
	e.statMu.Lock()
	fn(&e.stats)
	e.statMu.Unlock()
}

// emit 发送事件；通道满时丢弃（状态真相始终在 DB 里）。
func (e *Engine) emit(ev Event) {
	if ev.At.IsZero() {
		ev.At = e.now()
	}
	select {
	case e.events <- ev:
	default:
	}
}

// Start 启动 worker：① 把遗留的 running 降级为 queued；② 装载队列；③ 起一个 goroutine。
//
// 单线程：只有一个 worker goroutine，同一时刻最多一个传输任务在跑。
// 这不是省事，而是 M1 的硬约束——并发一上来，限速/优先级/公平性全都要重做。
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return nil
	}
	root, cancel := context.WithCancel(ctx)
	e.root, e.cancel = root, cancel
	e.started = true
	e.stopping = false
	e.mu.Unlock()

	// ① 重启恢复：上一条进程留下的 running 是"幽灵状态"，必须降级否则永远卡住。
	n, err := e.opts.Store.Transfers().ResetRunningToQueued(root)
	if err != nil {
		cancel()
		return err
	}
	if n > 0 {
		e.opts.Logger.Warn("transport.restart_recovered", "count", n)
	}

	// ② 装载 queued 任务（按 store 的优先级+创建时间顺序）。
	queued, err := e.opts.Store.Transfers().List(root, store.TransferQuery{
		States: []model.TransferState{model.TransferQueued},
		Limit:  1000,
	})
	if err != nil {
		cancel()
		return err
	}
	for i := range queued {
		e.q.push(queued[i].ID)
	}
	// ③ 单 worker。
	// panic 兜底（P1 十八轮）：worker 是常驻消费循环，且是**云端响应解码**的
	// 落点（驱动返回异常结构 / 分片位图边界）。它炸掉等于传输停摆，但绝不能
	// 带走进程：兜住后 drain 完队列就退出，UI 侧表现为"任务不动"，
	// 日志 app.goroutine_panic 里能拿到 goroutine=transfer_worker 与栈。
	// 注：logx 是叶子日志门面（零云盘依赖），不破坏本包"只依赖 model/store/
	// driver"的分层约定（它不属于任何业务层）。Logger 是本地最小接口（见
	// Logger 定义，为便于测试注入而不直接吃 *slog.Logger），故此处传 nil
	// 回落 slog.Default()——生产上即装配好的全局日志器。
	e.wg.Add(1)
	go logx.Guard("transfer_worker", nil, e.worker)
	e.opts.Logger.Info("transport.started", "queued", len(queued))
	return nil
}

// Stop 停止引擎：取消在跑的任务，等 worker 退出，关闭事件通道。
func (e *Engine) Stop(ctx context.Context) error {
	e.mu.Lock()
	if !e.started || e.stopping {
		e.mu.Unlock()
		return nil
	}
	e.stopping = true
	cancel := e.cancel
	e.mu.Unlock()

	cancel()
	e.q.close()
	e.wg.Wait()
	e.closeOne.Do(func() { close(e.events) })

	e.mu.Lock()
	e.started = false
	e.mu.Unlock()
	e.opts.Logger.Info("transport.stopped")
	return nil
}

// Submit 入队一个新任务。
// ActiveFileKeys 实现 sync.ActiveKeySource：返回该账号在队列中真正活跃
// （queued/running）的任务 FileKey 集合（P0 十轮陈旧活动态自愈的判断依据）。
func (e *Engine) ActiveFileKeys(ctx context.Context, accountID string) (map[string]bool, error) {
	tasks, err := e.opts.Store.Transfers().List(ctx, store.TransferQuery{
		AccountID: accountID,
		States:    []model.TransferState{model.TransferQueued, model.TransferRunning},
		Limit:     1000,
	})
	if err != nil {
		return nil, err
	}
	keys := make(map[string]bool, len(tasks))
	for i := range tasks {
		if tasks[i].FileKey != "" {
			keys[tasks[i].FileKey] = true
		}
	}
	return keys, nil
}

func (e *Engine) Submit(ctx context.Context, t *model.TransferTask) error {
	if t == nil {
		return model.E(model.CodeParamInvalid, "transport: 任务不得为空")
	}
	if t.ID == "" {
		id, err := newID()
		if err != nil {
			return err
		}
		t.ID = id
	}
	if t.CreatedAt == 0 {
		t.CreatedAt = e.now().UnixMilli()
	}
	if t.State == "" {
		t.State = model.TransferQueued
	}
	if t.MaxAttempt <= 0 {
		t.MaxAttempt = e.opts.MaxAttempt
	}
	if err := e.opts.Store.Transfers().Create(ctx, t); err != nil {
		return err
	}
	e.q.push(t.ID)
	e.emit(Event{Kind: EventQueued, TaskID: t.ID, Total: t.Size})
	return nil
}

// Cancel 取消一个任务。
//
// 两种情形：正在跑 → 取消其 ctx，由 worker 落 canceled 状态；
// 还在排队/未开始 → 直接落 canceled 并从队列摘除。
func (e *Engine) Cancel(ctx context.Context, id string) error {
	e.mu.Lock()
	cancel := e.running[id]
	e.mu.Unlock()
	if cancel != nil {
		cancel()
		return nil
	}
	e.q.remove(id)
	t, err := e.opts.Store.Transfers().Get(ctx, id)
	if err != nil {
		return err
	}
	switch t.State {
	case model.TransferDone, model.TransferFailed, model.TransferCanceled:
		return model.E(model.CodeSyncStateInvalid, "任务已结束（%s），无法取消", t.State)
	}
	if err := e.opts.Store.Transfers().SetState(ctx, id, model.TransferCanceled,
		string(model.CodeNetCanceled), "用户取消", e.now().UnixMilli()); err != nil {
		return err
	}
	e.addStat(func(s *Stats) { s.Canceled++ })
	e.emit(Event{Kind: EventCanceled, TaskID: id, Code: model.CodeNetCanceled})
	return nil
}

// worker 是唯一的执行 goroutine。
func (e *Engine) worker() {
	defer e.wg.Done()
	for {
		id, ok := e.q.pop(e.root)
		if !ok {
			return
		}
		e.runTask(e.root, id)
	}
}

// runTask 执行一个任务的全部尝试（含重试），并在结束时落库终态。
func (e *Engine) runTask(parent context.Context, id string) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	e.mu.Lock()
	e.running[id] = cancel
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.running, id)
		e.mu.Unlock()
	}()

	task, err := e.opts.Store.Transfers().Get(ctx, id)
	if err != nil {
		// Get 的等待被取消打断：行还是 queued（终态缺失），按取消收尾，
		// 否则 Cancel 已返回 200 而任务永远停在 queued（幽灵态，同 T-16 flaky）。
		if ctx.Err() != nil {
			e.finishCanceled(parent, id)
			return
		}
		if !errors.Is(err, store.ErrTransferNotFound) {
			e.opts.Logger.Warn("transport.load_task_failed", "id", id, "err", err)
		}
		return
	}
	if task.State != model.TransferQueued {
		return // 已被取消或已完成（队列里可能留有陈旧 ID）
	}
	if err := e.opts.Store.Transfers().MarkRunning(ctx, id, e.now().UnixMilli()); err != nil {
		// MarkRunning 的写回执等待被打断的两种情形：
		//   a) ctx 已取消（Cancel 落在 MarkRunning 提交与写者回执之间）——
		//      此时行可能已被写成 running，绝不能静默 return 留幽灵态
		//      （T-16 flaky 根因：TestTransfersListDetailCancel 等不到 canceled）；
		//      按取消收尾（SetState canceled 幂等覆盖 running）。
		//   b) 写者真故障——保持现状，由重启恢复（running→queued）兜底。
		if ctx.Err() != nil {
			e.finishCanceled(parent, id)
		} else {
			e.opts.Logger.Warn("transport.mark_running_failed", "id", id, "err", err.Error())
		}
		return
	}
	task.State = model.TransferRunning
	e.emit(Event{Kind: EventStarted, TaskID: id, Total: task.Size, Attempt: task.Attempt})

	for attempt := task.Attempt + 1; ; attempt++ {
		err := e.execute(ctx, task)
		if err == nil && ctx.Err() != nil {
			// 取消落在"驱动不感知 ctx 的执行窗口"内且驱动返回成功：
			// 用户取消意图优先，不得以 done 收尾（否则取消与完成竞态时
			// 出现"取消了却 done"的幽灵结果——T-16 flaky 根因修复）。
			err = ctx.Err()
		}
		if err == nil {
			e.finishOK(parent, id, task)
			return
		}
		// 用户取消：落 canceled（用 parent 的"不带取消"副本去写库，否则写不进去）。
		if ctx.Err() != nil {
			e.finishCanceled(parent, id)
			return
		}
		decision := Decide(err, attempt)
		if !e.applyDecision(parent, task, decision, attempt) {
			return
		}
		// applyDecision 返回 true 表示"还应继续尝试"，循环继续。
		task.Attempt = attempt
	}
}

// execute 按任务类型分发；M1 只支持上传与下载。
func (e *Engine) execute(ctx context.Context, t *model.TransferTask) error {
	switch t.Kind {
	case model.TransferUpload:
		return e.runUpload(ctx, t)
	case model.TransferDownload:
		return e.runDownload(ctx, t)
	case model.TransferMkdir:
		return e.runMkdir(ctx, t)
	default:
		return model.E(model.CodeDriverUnsupported,
			"M1 传输引擎只实现 upload/download，任务类型 %s 暂不支持", t.Kind)
	}
}

// finishOK 落完成态。
func (e *Engine) finishOK(parent context.Context, id string, t *model.TransferTask) {
	ctx := context.WithoutCancel(parent)
	now := e.now().UnixMilli()
	if err := e.opts.Store.Transfers().SetState(ctx, id, model.TransferDone, "", "", now); err != nil {
		e.opts.Logger.Warn("transport.finish_failed", "id", id, "err", err)
	}
	e.addStat(func(s *Stats) { s.Done++ })
	e.emit(Event{Kind: EventDone, TaskID: id, Bytes: t.Size, Total: t.Size})
}

// finishCanceled 落取消态。
func (e *Engine) finishCanceled(parent context.Context, id string) {
	ctx := context.WithoutCancel(parent)
	now := e.now().UnixMilli()
	if err := e.opts.Store.Transfers().SetState(ctx, id, model.TransferCanceled,
		string(model.CodeNetCanceled), "用户取消", now); err != nil {
		e.opts.Logger.Warn("transport.finish_canceled_failed", "id", id, "err", err)
	}
	e.addStat(func(s *Stats) { s.Canceled++ })
	e.emit(Event{Kind: EventCanceled, TaskID: id, Code: model.CodeNetCanceled})
}

// applyDecision 执行失败策略；返回 true 表示"继续尝试"，false 表示任务已结束。
func (e *Engine) applyDecision(parent context.Context, t *model.TransferTask, d Decision, attempt int) bool {
	ctx := context.WithoutCancel(parent)
	now := e.now().UnixMilli()
	// 先按策略更新账号状态（这一步与任务成败无关，必须做）。
	if d.Policy == PolicyAccountStop && d.AccountStatus != "" && e.opts.OnAccountStatus != nil {
		e.opts.OnAccountStatus(t.AccountID, d.AccountStatus, d.Message)
	}
	exhausted := attempt >= t.MaxAttempt

	switch d.Policy {
	case PolicyRetry:
		if exhausted {
			return e.fail(ctx, t, d, attempt, now)
		}
		e.addStat(func(s *Stats) { s.Retried++ })
		e.emit(Event{Kind: EventRetry, TaskID: t.ID, Attempt: attempt, Code: d.Code, Detail: d.Message})
		return true

	case PolicyBackoff:
		if exhausted {
			return e.fail(ctx, t, d, attempt, now)
		}
		delay := d.Delay
		if delay <= 0 {
			delay = e.backoff(attempt)
		}
		e.addStat(func(s *Stats) { s.Retried++ })
		e.emit(Event{Kind: EventRetry, TaskID: t.ID, Attempt: attempt, Code: d.Code,
			Detail: d.Message, Delay: delay})
		if sleepErr := sleepCtx(parent, delay); sleepErr != nil {
			return false // 等待期间被取消；runTask 的外层已处理 canceled
		}
		return true

	case PolicyAccountStop:
		// 账号级问题：把下次重试时间推到将来并回队列，让用户在 UI 里修好账号后继续。
		if !d.Retry || exhausted {
			return e.fail(ctx, t, d, attempt, now)
		}
		next := e.now().Add(d.Delay).UnixMilli()
		if d.Delay <= 0 {
			next = e.now().Add(e.backoff(attempt)).UnixMilli()
		}
		if err := e.opts.Store.Transfers().SaveProgress(ctx, t.ID, t.UploadedBytes,
			t.ChunkBitmap, t.RemoteSession, attempt, &next); err != nil {
			e.opts.Logger.Warn("transport.persist_retry_failed", "id", t.ID, "err", err)
		}
		if err := e.opts.Store.Transfers().SetState(ctx, t.ID, model.TransferQueued,
			string(d.Code), d.Message, 0); err != nil {
			e.opts.Logger.Warn("transport.requeue_failed", "id", t.ID, "err", err)
		}
		e.emit(Event{Kind: EventRetry, TaskID: t.ID, Attempt: attempt, Code: d.Code,
			Detail: d.Message, Delay: d.Delay})
		return false
	}
	return e.fail(ctx, t, d, attempt, now)
}

// fail 落终态失败。
func (e *Engine) fail(ctx context.Context, t *model.TransferTask, d Decision, attempt int, now int64) bool {
	if err := e.opts.Store.Transfers().SetState(ctx, t.ID, model.TransferFailed,
		string(d.Code), d.Message, now); err != nil {
		e.opts.Logger.Warn("transport.fail_state_failed", "id", t.ID, "err", err)
	}
	e.addStat(func(s *Stats) { s.Failed++ })
	e.emit(Event{Kind: EventFailed, TaskID: t.ID, Attempt: attempt, Code: d.Code, Detail: d.Message})
	return false
}

// backoff 计算第 attempt 次失败后的退避时长（指数增长，封顶 30s）。
func (e *Engine) backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := e.opts.RetryBase
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	return d
}

// sleepCtx 是可被取消的等待。
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
