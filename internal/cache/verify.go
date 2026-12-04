// SPDX-License-Identifier: AGPL-3.0-or-later
// verify.go —— 缓存完整性校验作业（FR-47 / openapi `/cache/verify` 三条）。
//
// 职责：把 cache_entries 里「声称有本地内容」的条目逐条与磁盘事实对账，
// 发现缺失 / 截断 / 不可读的条目，判死后交给回源重建。
//
// 三个设计约束（改之前先读）：
//  1. **限速**（SDD §FR-47 注释）：每 10ms 处理 1 条（≈100 条/s），对正常传输的
//     影响 <5%。不要为了"跑得快"去掉 ticker——校验会和回源/上传抢磁盘。
//  2. **作业生命周期与 HTTP 请求解耦**：POST 返回 202 后请求 ctx 立即被取消，
//     作业必须挂在 Background 上，否则受理即自杀。
//  3. **单作业并发**：同时只允许一个校验作业（契约 `SYS_BUSY` 409）。两个作业
//     同时读同一批文件没有意义，还容易把同一条目判两次。
package cache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// 校验模式（openapi `mode` 枚举）。
const (
	VerifyModeQuick = "quick" // 只核元数据：存在性 + 长度与索引一致
	VerifyModeFull  = "full"  // 额外整文件读一遍（发现截断/坏道/短读）
)

// 作业状态（openapi GET 的 `phase` 是自由字符串，这里给五个取值）。
//
// interrupted 是本轮新增：进程重启后库里 phase 仍为 running、但没有进程在跑，
// 说明作业**必然被中断**（依据 internal/app/singleinstance_windows.go 的单实例锁——
// 同一用户同一数据目录只允许一个进程，库里 running 却没人持有作业 = 上一个进程已死）。
const (
	VerifyPhaseRunning     = "running"
	VerifyPhaseInterrupted = "interrupted" // 重启后发现的中断作业（可续传、可取消）
	VerifyPhaseDone        = "done"
	VerifyPhaseFailed      = "failed"
	VerifyPhaseCanceled    = "canceled"
)

// 作业参数。
const (
	// verifyInterval 是每条之间的节流间隔（SDD：10ms/条 ≈ 100 条/s）。
	verifyInterval = 10 * time.Millisecond
	// verifyBatch 是单页取多少条（键集分页，见 store.CacheEntryStore.ListForVerify）。
	verifyBatch = 200
	// verifyKeepFinished 是保留多少个已结束作业的进度快照：GET 在作业结束后仍要
	// 能查到终态，但不能无限堆积（每个 100 字节 × 无限次校验）。
	verifyKeepFinished = 32
	// verifyReadBuf 是全量校验的读缓冲（64KiB 对顺序读足够，不吃内存）。
	verifyReadBuf = 64 << 10
	// verifyRecoverLimit 是启动恢复时**自动续传**的作业上限。
	//
	// 取 1 的理由：校验作业有单作业并发位（同 package 的 running 字段 / 契约 SYS_BUSY），
	// 同时只能跑一个；一次重启把历史上十几个 running 作业全部拉起来既没有并发位可用、
	// 也毫无价值（旧的长跑作业多半已经过时，用户会重新发起）。所以「一律转 interrupted、
	// 只把最近一个续到 running，其余保持 interrupted 可查可取消」。要改这个数得先放开
	// 并发位——那是另一条契约决策，不是调参。
	verifyRecoverLimit = 1
)

// VerifySnapshot 是一次作业的进度快照（值类型，出锁后不再变）。
type VerifySnapshot struct {
	JobID        string
	Mode         string
	Phase        string
	Checked      int64 // 已核对条数（含不一致的）
	Inconsistent int64 // 其中判定为损坏的条数
	Total        int64 // 首轮 COUNT 得到的待校验总数（0 = 尚未取到）
	EtaMs        int64 // 预估剩余毫秒（checked==0 或已结束时为 0）
	StartedAt    int64 // Unix 毫秒
	FinishedAt   int64 // Unix 毫秒（0 = 未结束）
}

// verifyJob 是作业的内存态（字段读写一律持 Verifier.mu）。
type verifyJob struct {
	id           string
	mode         string
	phase        string
	checked      int64
	inconsistent int64
	total        int64
	cursor       int64 // 键集分页游标：上一页最大 id
	startedAt    int64
	finishedAt   int64
	cancel       context.CancelFunc
	done         chan struct{}
}

// Verifier 是校验作业管理器（进程内单例，由 app 装配进 CacheAPIAdapter）。
//
// 作业状态**内存 + 落表双源**（M5「落表 + 断点续传」）：
//   - 落表（VerifyJobStore）是唯一事实源：进程重启后作业仍可查，并可从 cursor 续传；
//   - 内存 map 是热态缓存与并发位持有者（running 字段）；
//   - 未装配 jobStore（老测试/未注入）时退化为纯内存，行为与 v8 前一致。
type Verifier struct {
	st     store.CacheEntryStore
	layout *Layout
	clock  Clock
	vjobs  store.VerifyJobStore // 作业持久化面（可为 nil：纯内存模式）

	// interval 可被同包测试改成 0（关闭节流）；生产恒为 verifyInterval。
	interval     time.Duration
	batch        int
	keepFinished int

	mu      sync.Mutex
	jobs    map[string]*verifyJob
	running string // 当前运行中的 jobID（"" = 空闲）
	seq     uint64
}

// NewVerifier 构造校验器；st 与 layout 必填（缺失时 Start 返回 SYS_NOT_BUILT）。
func NewVerifier(st store.CacheEntryStore, layout *Layout, clock Clock) *Verifier {
	if clock == nil {
		clock = realClock{}
	}
	return &Verifier{
		st: st, layout: layout, clock: clock,
		interval: verifyInterval, batch: verifyBatch, keepFinished: verifyKeepFinished,
		jobs: make(map[string]*verifyJob),
	}
}

// SetJobStore 注入作业持久化面（app 装配处调用；不注入则退化为纯内存模式）。
func (v *Verifier) SetJobStore(js store.VerifyJobStore) {
	if v != nil {
		v.vjobs = js
	}
}

// Recover 是进程启动时的作业恢复（FR-47「落表 + 断点续传」）。
//
// 两步：
//  1. **一律**把库里 phase='running' 的作业转 interrupted。依据是
//     internal/app/singleinstance_windows.go 的单实例锁：本进程拿锁成功 ⇒ 不可能有
//     另一个进程在跑同一份索引 ⇒ 库里还写着 running 的作业必然是上一个进程留下的
//     死作业。不转的话 GET 会永远显示一个"跑不完的 running"。
//  2. 只把最近 verifyRecoverLimit 个**自动续传**：phase 回 running，从 cursor 继续，
//     checked/inconsistent 接着累加；其余保持 interrupted，可查可取消。
//
// 续传不改变任何既有约束：并发位（只起一个）、10ms/条限速、open_handles>0 跳过、
// 判死先库后文件、游标严格前进、作业 ctx 挂 Background，全部照旧。
//
// 三条边界（改之前先读）：
//
//	a) open_handles>0 被跳过的条目重启后**不再扫**——与不重启完全一致（跳过就是跳过），
//	   续传不会使它变差，也不会回头补扫。
//	b) full 模式只能按**文件粒度**续传：读到一半的文件不保留字节进度，重启后从
//	   cursor 指向的下一个文件开始，那个半途文件本轮不重读（下一轮再看）。
//	c) 「running 必为中断」的唯一依据是单实例锁；若未来放开多实例（同库共享），
//	   这条推断就不成立，必须改成租约/心跳，否则会把活着的作业误判中断。
func (v *Verifier) Recover(ctx context.Context) error {
	if v == nil || v.st == nil || v.layout == nil || v.vjobs == nil {
		return nil // 未装配持久化面：无从恢复，纯内存模式照旧
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unfinished, err := v.vjobs.ListUnfinishedVerifyJobs(ctx, 0)
	if err != nil {
		return err
	}
	if len(unfinished) == 0 {
		return nil
	}
	resumed := 0
	for i := range unfinished {
		rec := unfinished[i]
		// ① 先落库转 interrupted（顺序：先落表后起协程，避免 GET 读到 running 的假活状态）。
		if err := v.vjobs.FinishVerifyJob(ctx, rec.JobID, VerifyPhaseInterrupted, 0); err != nil {
			slog.Warn("cache_verify_recover_mark_failed", "job", rec.JobID, "err", err.Error())
			continue
		}
		j := &verifyJob{
			id: rec.JobID, mode: rec.Mode, phase: VerifyPhaseInterrupted,
			checked: rec.Checked, inconsistent: rec.Inconsistent, total: rec.Total,
			cursor: rec.Cursor, startedAt: rec.StartedAt,
			done: make(chan struct{}),
		}
		v.mu.Lock()
		v.jobs[j.id] = j
		v.mu.Unlock()
		// ② 只自动续传最近 N 个（ListUnfinished 已按 started_at 倒序）。
		if resumed >= verifyRecoverLimit {
			continue
		}
		if v.resume(j) {
			resumed++
		}
	}
	if resumed > 0 {
		slog.Info("cache_verify_recovered", "unfinished", len(unfinished), "resumed", resumed)
	}
	return nil
}

// resume 把一条 interrupted 作业拉起为 running 并从 cursor 继续；并发位被占时返回 false。
//
// KNOWN-3（本轮修复）：`FinishVerifyJob(running)` 落库失败时**不续跑**。否则库里是
// `interrupted`、内存是 `running`：用户 GET 走持久化回落看到 interrupted，以为作业停了；
// 而真崩溃后新进程的 Recover 只捞 phase='running'，这条作业永远捞不回来。宁可明确停在
// 「可查可取消的 interrupted」，也不要「GET 说断了、实际在跑」。回滚在 v.mu 内做。
func (v *Verifier) resume(j *verifyJob) bool {
	v.mu.Lock()
	if v.running != "" {
		v.mu.Unlock()
		return false
	}
	if j.phase != VerifyPhaseInterrupted && j.phase != VerifyPhaseRunning {
		v.mu.Unlock()
		return false
	}
	j.phase = VerifyPhaseRunning
	j.finishedAt = 0
	v.running = j.id
	v.mu.Unlock()

	if v.vjobs != nil {
		if err := v.vjobs.FinishVerifyJob(context.Background(), j.id, VerifyPhaseRunning, 0); err != nil {
			slog.Warn("cache_verify_resume_mark_failed", "job", j.id, "err", err.Error())
			// 回滚到 interrupted：只回滚「仍是我们刚置的状态」，避免覆盖期间被 Cancel 的终态。
			v.mu.Lock()
			if j.phase == VerifyPhaseRunning && v.running == j.id {
				j.phase = VerifyPhaseInterrupted
				j.finishedAt = 0
				v.running = ""
			}
			v.mu.Unlock()
			return false
		}
	}

	// 落库成功后才创建 ctx/cancel 并起协程。落库窗口内若被 Cancel（phase 已 canceled），
	// 这里不应再起一个"复活"的循环。
	ctx, cancel := context.WithCancel(context.Background())
	v.mu.Lock()
	if j.phase != VerifyPhaseRunning || v.running != j.id {
		v.mu.Unlock()
		cancel()
		return false
	}
	j.done = make(chan struct{})
	j.cancel = cancel
	v.mu.Unlock()

	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("cache_verify_panic", "job", j.id, "panic", rec)
				v.finish(j, VerifyPhaseFailed)
			}
		}()
		v.run(ctx, j)
	}()
	return true
}

// Start 受理一次校验（异步执行），返回初始快照。
//
// 错误面：
//   - mode 不是 quick/full（含大小写不同）→ PARAM_INVALID 400；
//   - 已有作业在跑 → SYS_BUSY 409（契约第 74 行的错误列）；
//   - 未装配 store/layout → SYS_NOT_BUILT。
func (v *Verifier) Start(_ context.Context, mode string) (*VerifySnapshot, error) {
	if v == nil || v.st == nil || v.layout == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存校验器未装配")
	}
	switch mode {
	case "":
		mode = VerifyModeQuick
	case VerifyModeQuick, VerifyModeFull:
	default:
		return nil, model.E(model.CodeParamInvalid, "mode 只能是 quick 或 full，收到 %q", mode)
	}

	v.mu.Lock()
	if v.running != "" {
		id := v.running
		v.mu.Unlock()
		return nil, model.E(model.CodeSysBusy, "已有校验作业在运行: %s", id)
	}
	now := v.clock.Now().UnixMilli()
	v.seq++
	j := &verifyJob{
		id:        fmt.Sprintf("vf-%d-%d", now, v.seq),
		mode:      mode,
		phase:     VerifyPhaseRunning,
		startedAt: now,
		done:      make(chan struct{}),
	}
	// 作业 ctx 与请求 ctx 解耦：见文件头约束 2。
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	v.jobs[j.id] = j
	v.running = j.id
	snap := v.snapshotLocked(j)
	v.mu.Unlock()

	// 落表受理记录：重启后这个 jobId 仍可查、可从 cursor 续传（cursor=0 即从头）。
	// 落库失败不拒绝受理——校验本身是幂等只读扫描，最坏是这次作业不能续传。
	if v.vjobs != nil {
		if err := v.vjobs.CreateVerifyJob(context.Background(), &model.VerifyJob{
			JobID: j.id, Mode: j.mode, Phase: VerifyPhaseRunning,
			StartedAt: j.startedAt,
		}); err != nil {
			slog.Warn("cache_verify_create_failed", "job", j.id, "err", err.Error())
		}
	}

	go func() {
		defer func() {
			// panic 兜底：一个坏行不该带走整个进程（P1 十八轮口径）。
			if rec := recover(); rec != nil {
				slog.Error("cache_verify_panic", "job", j.id, "panic", rec)
				v.finish(j, VerifyPhaseFailed)
			}
		}()
		v.run(ctx, j)
	}()
	return snap, nil
}

// Progress 返回作业进度；未知 jobID 返回 404。
//
// 重启后可查（M5「落表」）：内存里没有该作业时回落到 verify_jobs 表，而不是直接 404。
// 这样即使作业不属于"最近 N 个自动续传"的那批（只标 interrupted 不续跑），
// GET 仍能看到它的进度与阶段；真续传起来时 checked 会继续涨（running）。
//
// 为什么用 CLOUD_NOT_FOUND 而不是 STORE_NOT_FOUND：契约第 75 行把该端点的 404
// 码写死成 CLOUD_NOT_FOUND，客户端是按码分支的（STORE_NOT_FOUND 也会拼出 404，
// 但落到 UI 上是另一句提示）。要改这条得先改契约，别只改代码。
func (v *Verifier) Progress(jobID string) (*VerifySnapshot, error) {
	if v == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存校验器未装配")
	}
	v.mu.Lock()
	j := v.jobs[jobID]
	if j != nil {
		snap := v.snapshotLocked(j)
		v.mu.Unlock()
		return snap, nil
	}
	v.mu.Unlock()
	return v.progressFromStore(jobID)
}

// progressFromStore 是 Progress 的持久化回落：按 job_id 读 verify_jobs 拼快照。
func (v *Verifier) progressFromStore(jobID string) (*VerifySnapshot, error) {
	if v.vjobs == nil {
		return nil, model.E(model.CodeCloudNotFound, "校验作业不存在: %s", jobID)
	}
	rec, err := v.vjobs.GetVerifyJob(context.Background(), jobID)
	if err != nil {
		if errors.Is(err, store.ErrNodeNotFound) {
			return nil, model.E(model.CodeCloudNotFound, "校验作业不存在: %s", jobID)
		}
		return nil, err
	}
	return v.snapshotFromRecord(rec), nil
}

// Cancel 取消运行中的作业；已结束（done/failed/canceled）返回 SYS_INVALID_STATE 409。
//
// 语义（契约：FR-47「校验可取消」+ UI-8 取消按钮）：停止扫描、释放句柄，
// **保留**已发现的不一致计数与已做的纠正动作，phase 转 canceled。
func (v *Verifier) Cancel(jobID string) (*VerifySnapshot, error) {
	if v == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存校验器未装配")
	}
	v.mu.Lock()
	j := v.jobs[jobID]
	if j == nil {
		// 只标 interrupted、未续跑的作业不在内存里——走持久化回落，别 404。
		v.mu.Unlock()
		return v.cancelFromStore(jobID)
	}
	if j.phase != VerifyPhaseRunning && j.phase != VerifyPhaseInterrupted {
		phase := j.phase
		v.mu.Unlock()
		return nil, model.E(model.CodeSysInvalidState, "校验作业已结束（%s），无法取消", phase)
	}
	// 先置终态再取消：run 每处理一条之前都会读 phase，看到非 running 就收手，
	// 所以返回给客户端的 checked/inconsistent 不会被后续条目改掉。
	// interrupted 也允许取消（重启留下的作业，用户可以选择放弃而不是等它续跑）。
	j.phase = VerifyPhaseCanceled
	j.finishedAt = v.clock.Now().UnixMilli()
	finished := j.finishedAt
	if v.running == jobID {
		v.running = ""
	}
	cancel := j.cancel
	if cancel != nil {
		cancel()
	}
	snap := v.snapshotLocked(j)
	v.mu.Unlock()

	// 落表：重启后不能还在库里看到一条"取消不掉的 running/interrupted"。
	if v.vjobs != nil {
		if err := v.vjobs.FinishVerifyJob(context.Background(), jobID, VerifyPhaseCanceled, finished); err != nil {
			slog.Warn("cache_verify_cancel_persist_failed", "job", jobID, "err", err.Error())
		}
	}

	// 等 goroutine 退出（最多 2s）：不等的话调用方拿到 200 时文件句柄可能还没释放，
	// 紧接着的"重新扫描"会和上一轮的残影抢文件。
	// interrupted 从未起过 run goroutine（cancel==nil），没有需要等的协程。
	if cancel != nil {
		select {
		case <-j.done:
		case <-time.After(2 * time.Second):
		}
	}
	return snap, nil
}

// cancelFromStore 取消一条不在内存里的持久化作业（重启后未自动续传的那批）。
// 终态（done/failed/canceled）返回 SYS_INVALID_STATE 409，与内存路径同口径。
func (v *Verifier) cancelFromStore(jobID string) (*VerifySnapshot, error) {
	if v.vjobs == nil {
		return nil, model.E(model.CodeCloudNotFound, "校验作业不存在: %s", jobID)
	}
	rec, err := v.vjobs.GetVerifyJob(context.Background(), jobID)
	if err != nil {
		if errors.Is(err, store.ErrNodeNotFound) {
			return nil, model.E(model.CodeCloudNotFound, "校验作业不存在: %s", jobID)
		}
		return nil, err
	}
	if rec.Phase != VerifyPhaseRunning && rec.Phase != VerifyPhaseInterrupted {
		return nil, model.E(model.CodeSysInvalidState, "校验作业已结束（%s），无法取消", rec.Phase)
	}
	now := v.clock.Now().UnixMilli()
	if err := v.vjobs.FinishVerifyJob(context.Background(), jobID, VerifyPhaseCanceled, now); err != nil {
		return nil, err
	}
	rec.Phase = VerifyPhaseCanceled
	rec.FinishedAt = now
	return v.snapshotFromRecord(rec), nil
}

// run 是作业主循环：分页取 → 逐条校验 → 落纠正 → 更新计数。
func (v *Verifier) run(ctx context.Context, j *verifyJob) {
	defer close(j.done)
	defer j.cancel()

	var tick <-chan time.Time
	if v.interval > 0 {
		t := time.NewTicker(v.interval)
		defer t.Stop()
		tick = t.C
	}

	for {
		if !v.isRunning(j) {
			return
		}
		items, total, err := v.st.ListForVerify(ctx, j.cursor, v.batch)
		if err != nil {
			if ctx.Err() != nil {
				return // 被取消时的查询失败不是作业失败
			}
			slog.Warn("cache_verify_list_failed", "job", j.id, "err", err.Error())
			v.finish(j, VerifyPhaseFailed)
			return
		}
		if j.cursor == 0 {
			v.setTotal(j, total)
		}
		if len(items) == 0 {
			v.finish(j, VerifyPhaseDone)
			return
		}
		for i := range items {
			if tick != nil {
				select {
				case <-ctx.Done():
					return
				case <-tick:
				}
			}
			if !v.isRunning(j) {
				return
			}
			bad, reason := v.check(&items[i], j.mode)
			if bad {
				v.correct(ctx, &items[i], reason)
			}
			v.advance(j, bad)
		}
		next := items[len(items)-1].ID
		if next <= j.cursor {
			// 防御：键集游标必须严格前进。存储层若返回重复页（历史上把 `id > ?`
			// 写成 `id >= ?` 就是这个后果），继续下去会变成死循环——不报错、不结束、
			// 一直吃 CPU 和 DB 连接，比直接失败难发现得多。
			slog.Warn("cache_verify_cursor_stuck", "job", j.id, "cursor", j.cursor, "next", next)
			v.finish(j, VerifyPhaseFailed)
			return
		}
		j.cursor = next
		// 页边界落库（每页一次）：崩溃后从下一页继续，不会重扫已完成的页。
		// 放在 cursor 前进之后：若放在之前，重启会从本页头再扫一遍 → 重复计数。
		v.persistProgress(j)
	}
}

// check 核对单条：返回 (是否损坏, 原因)。
//
// quick 只看元数据（存在性 + 长度），full 额外整文件读一遍。**没有哈希基准**：
// schema 没有内容哈希列，所以 full 也不能声称"内容与云端一致"，它能发现的是
// 文件缺失、长度为 0、长度与索引不符、读不出来、读到一半短读——这些都是
// 本地能确证的事实，不做超出证据的判断。
func (v *Verifier) check(e *model.CacheEntry, mode string) (bool, string) {
	abs := v.absPathOf(e)
	if abs == "" {
		return true, "store_path 为空，无法定位缓存文件"
	}
	fi, err := statFile(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return true, "缓存文件缺失"
		}
		return true, "缓存文件不可访问: " + err.Error()
	}
	if fi.IsDir() {
		return true, "缓存路径是目录而非文件"
	}
	got := fi.Size()
	switch e.State {
	case model.CacheCached, model.CachePinning:
		// 完整缓存：文件长度必须等于索引记录的云端长度。
		if e.Size > 0 && got != e.Size {
			return true, fmt.Sprintf("文件长度 %d 与索引 %d 不一致", got, e.Size)
		}
	case model.CachePartial:
		// 部分缓存：长度应介于 (0, Size]；0 字节的"部分缓存"没有可用内容。
		if got == 0 && e.Size > 0 {
			return true, "partial 条目没有本地内容"
		}
		if e.Size > 0 && got > e.Size {
			return true, fmt.Sprintf("部分缓存长度 %d 超过文件总长 %d", got, e.Size)
		}
	}
	if mode != VerifyModeFull {
		return false, ""
	}
	n, err := hashFile(abs)
	if err != nil {
		return true, "全量读取失败: " + err.Error()
	}
	if n != got {
		return true, fmt.Sprintf("全量读取只拿到 %d 字节，文件声称 %d", n, got)
	}
	return false, ""
}

// correct 把损坏条目判死：先改库（唯一事实源），再删磁盘文件。
//
// 顺序不能反：先删文件后改库，一旦改库失败就留下"索引说 cached、文件已没了"的行，
// 下一轮校验又要重新发现一次；先改库后删文件，最坏情况是留下一个不再被引用的
// 孤儿文件（占盘但不计费），不会产生"读到假内容"。
func (v *Verifier) correct(ctx context.Context, e *model.CacheEntry, reason string) {
	now := v.clock.Now().UnixMilli()
	if err := v.st.MarkCorruptDropped(ctx, e.KeyHash, now); err != nil {
		slog.Warn("cache_verify_mark_failed", "key", e.KeyHash, "reason", reason, "err", err.Error())
		return
	}
	slog.Warn("cache_verify_corrupt", "key", e.KeyHash, "path", e.StorePath, "reason", reason)
	_ = removeFile(v.absPathOf(e))
}

// absPathOf 解析条目的磁盘绝对路径。
//
// store_path 有两种历史形态：hydrate 写入的是**绝对路径**（Layout.DataPath），
// 早期/测试行可能是相对缓存根的 "objects/xx/yy/<key>.data"。两种都要认。
func (v *Verifier) absPathOf(e *model.CacheEntry) string {
	p := strings.TrimSpace(e.StorePath)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return p
	}
	return AbsPath(v.layout.Root, p)
}

// hashFile 流式读完整文件，返回读到的字节数（sha256 结果只用于让读取不可省略）。
func hashFile(path string) (int64, error) {
	f, err := openFileRead(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, verifyReadBuf)
	n, err := io.CopyBuffer(h, f, buf)
	if err != nil {
		return n, err
	}
	return n, nil
}

// ---- 内部状态维护（全部持锁）----

func (v *Verifier) isRunning(j *verifyJob) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return j.phase == VerifyPhaseRunning
}

func (v *Verifier) setTotal(j *verifyJob, total int64) {
	v.mu.Lock()
	j.total = total
	v.mu.Unlock()
}

func (v *Verifier) advance(j *verifyJob, bad bool) {
	v.mu.Lock()
	if j.phase == VerifyPhaseRunning {
		j.checked++
		if bad {
			j.inconsistent++
		}
	}
	v.mu.Unlock()
}

// finish 收尾：落表终态、置内存终态、释放并发位、裁剪历史快照。
//
// 顺序（先落表后置内存态，且全程持锁）是刻意的：客户端一旦 GET 到 done/failed，
// 库里必然也已经是终态——否则"内存已 done、库还 running"的窗口里若进程崩溃，
// 下次重启会把一个其实已经跑完的作业再判一次 interrupted（还要多续跑一轮空扫描）。
// 代价是收尾那一刻持锁做一次写事务（经单写者，毫秒级），只发生在作业结束，不在热路径。
func (v *Verifier) finish(j *verifyJob, phase string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if j.phase != VerifyPhaseRunning {
		if v.running == j.id {
			v.running = ""
		}
		v.pruneLocked()
		return
	}
	finished := v.clock.Now().UnixMilli()
	if v.vjobs != nil {
		if err := v.vjobs.FinishVerifyJob(context.Background(), j.id, phase, finished); err != nil {
			slog.Warn("cache_verify_finish_persist_failed", "job", j.id, "phase", phase, "err", err.Error())
		}
	}
	j.phase = phase
	j.finishedAt = finished
	if v.running == j.id {
		v.running = ""
	}
	v.pruneLocked()
}

// persistProgress 把当前页进度落表（每页一次）。作业已非 running 时跳过，
// 避免取消后又被一次迟到的进度写覆盖计数（phase 本身不受影响）。
func (v *Verifier) persistProgress(j *verifyJob) {
	if v.vjobs == nil {
		return
	}
	v.mu.Lock()
	if j.phase != VerifyPhaseRunning {
		v.mu.Unlock()
		return
	}
	cursor, checked, inconsistent, total := j.cursor, j.checked, j.inconsistent, j.total
	v.mu.Unlock()
	if err := v.vjobs.UpdateVerifyJobProgress(context.Background(), j.id,
		cursor, checked, inconsistent, total, v.clock.Now().UnixMilli()); err != nil {
		slog.Warn("cache_verify_progress_persist_failed", "job", j.id, "err", err.Error())
	}
}

// pruneLocked 只保留最近 keepFinished 个已结束作业（运行中的永不裁剪）。
func (v *Verifier) pruneLocked() {
	if v.keepFinished <= 0 || len(v.jobs) <= v.keepFinished {
		return
	}
	type entry struct {
		id         string
		finishedAt int64
	}
	finished := make([]entry, 0, len(v.jobs))
	for id, j := range v.jobs {
		if j.phase == VerifyPhaseRunning {
			continue
		}
		finished = append(finished, entry{id: id, finishedAt: j.finishedAt})
	}
	if len(finished) <= v.keepFinished {
		return
	}
	// 插入排序（n 很小，不引入 sort 依赖）。
	for i := 1; i < len(finished); i++ {
		for k := i; k > 0 && finished[k].finishedAt < finished[k-1].finishedAt; k-- {
			finished[k], finished[k-1] = finished[k-1], finished[k]
		}
	}
	for i := 0; i < len(finished)-v.keepFinished; i++ {
		delete(v.jobs, finished[i].id)
	}
}

func (v *Verifier) snapshotLocked(j *verifyJob) *VerifySnapshot {
	return v.etaSnapshot(j.id, j.mode, j.phase, j.checked, j.inconsistent,
		j.total, j.startedAt, j.finishedAt)
}

// snapshotFromRecord 把 verify_jobs 行拼成快照（持久化回落 / 取消返回用）。
func (v *Verifier) snapshotFromRecord(rec *model.VerifyJob) *VerifySnapshot {
	return v.etaSnapshot(rec.JobID, rec.Mode, rec.Phase, rec.Checked, rec.Inconsistent,
		rec.Total, rec.StartedAt, rec.FinishedAt)
}

// etaSnapshot 是快照构造的唯一实现（内存态与持久化态共用，避免 ETA 公式两份）。
func (v *Verifier) etaSnapshot(jobID, mode, phase string, checked, inconsistent, total, startedAt, finishedAt int64) *VerifySnapshot {
	now := v.clock.Now().UnixMilli()
	eta := int64(0)
	if phase == VerifyPhaseRunning && checked > 0 && total > checked {
		if elapsed := now - startedAt; elapsed > 0 {
			eta = int64(float64(elapsed) / float64(checked) * float64(total-checked))
		}
	}
	return &VerifySnapshot{
		JobID: jobID, Mode: mode, Phase: phase,
		Checked: checked, Inconsistent: inconsistent,
		Total: total, EtaMs: eta,
		StartedAt: startedAt, FinishedAt: finishedAt,
	}
}
