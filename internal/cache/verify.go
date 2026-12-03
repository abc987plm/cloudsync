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

// 作业状态（openapi GET 的 `phase` 是自由字符串，这里给四个取值）。
const (
	VerifyPhaseRunning  = "running"
	VerifyPhaseDone     = "done"
	VerifyPhaseFailed   = "failed"
	VerifyPhaseCanceled = "canceled"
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
// 作业状态**只在内存**：进程重启后校验作业消失，GET 会 404。这是有意的——
// 校验是幂等的只读扫描，重启后重跑一次即可，没有必要为它建表和迁移。
type Verifier struct {
	st     store.CacheEntryStore
	layout *Layout
	clock  Clock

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
// 为什么用 CLOUD_NOT_FOUND 而不是 STORE_NOT_FOUND：契约第 75 行把该端点的 404
// 码写死成 CLOUD_NOT_FOUND，客户端是按码分支的（STORE_NOT_FOUND 也会拼出 404，
// 但落到 UI 上是另一句提示）。要改这条得先改契约，别只改代码。
func (v *Verifier) Progress(jobID string) (*VerifySnapshot, error) {
	if v == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存校验器未装配")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	j := v.jobs[jobID]
	if j == nil {
		return nil, model.E(model.CodeCloudNotFound, "校验作业不存在: %s", jobID)
	}
	return v.snapshotLocked(j), nil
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
		v.mu.Unlock()
		return nil, model.E(model.CodeCloudNotFound, "校验作业不存在: %s", jobID)
	}
	if j.phase != VerifyPhaseRunning {
		phase := j.phase
		v.mu.Unlock()
		return nil, model.E(model.CodeSysInvalidState, "校验作业已结束（%s），无法取消", phase)
	}
	// 先置终态再取消：run 每处理一条之前都会读 phase，看到非 running 就收手，
	// 所以返回给客户端的 checked/inconsistent 不会被后续条目改掉。
	j.phase = VerifyPhaseCanceled
	j.finishedAt = v.clock.Now().UnixMilli()
	if v.running == jobID {
		v.running = ""
	}
	j.cancel()
	snap := v.snapshotLocked(j)
	v.mu.Unlock()

	// 等 goroutine 退出（最多 2s）：不等的话调用方拿到 200 时文件句柄可能还没释放，
	// 紧接着的"重新扫描"会和上一轮的残影抢文件。
	select {
	case <-j.done:
	case <-time.After(2 * time.Second):
	}
	return snap, nil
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

// finish 收尾：置终态、释放并发位、裁剪历史快照。
func (v *Verifier) finish(j *verifyJob, phase string) {
	v.mu.Lock()
	if j.phase == VerifyPhaseRunning {
		j.phase = phase
		j.finishedAt = v.clock.Now().UnixMilli()
	}
	if v.running == j.id {
		v.running = ""
	}
	v.pruneLocked()
	v.mu.Unlock()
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
	now := v.clock.Now().UnixMilli()
	eta := int64(0)
	if j.phase == VerifyPhaseRunning && j.checked > 0 && j.total > j.checked {
		if elapsed := now - j.startedAt; elapsed > 0 {
			eta = int64(float64(elapsed) / float64(j.checked) * float64(j.total-j.checked))
		}
	}
	return &VerifySnapshot{
		JobID: j.id, Mode: j.mode, Phase: j.phase,
		Checked: j.checked, Inconsistent: j.inconsistent,
		Total: j.total, EtaMs: eta,
		StartedAt: j.startedAt, FinishedAt: j.finishedAt,
	}
}
