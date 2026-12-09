// reconcile.go：对账（首次全量 + 增量）——T-14，SDD §9.3/§9.4。
//
// 首次对账（Run，mode=full）：
//
//	阶段 1  云端目录树 BFS（并发 4，pageSize 200，条目 500/事务落 nodes）
//	阶段 2  本地快照（internal/fs/local 流式遍历，只元数据不读内容）
//	阶段 3  差异 → StateInput → Compute（复用 T-13）→ sync_state 批量落库
//	        → pending_upload/pending_download 提交传输任务
//
// 硬性约束（SDD）：
//   - 只比元数据不拉内容（验收②：下载流量 <50MB —— 本文件从不调用 Download）；
//   - 分批流式：云端 500/事务落库、本地回调流式消费；全树仅保留比对必需的
//     元数据索引 cloudIdx（约 80B/条目，9.4 万条 ≈ 8MB，内存预算 ≤150MB）；
//   - 可取消（ctx 贯穿）、可续跑：断点 = nodes.dir_loaded_at == roundStart，
//     roundStart 持久化在 settings KV（key= reconcile_round:{rootID}），
//     续跑时已完成目录改从 DB 读子树，不重复 List（验收③）；
//   - `<根>/.cloudsync-trash` 在两侧扫描中一律剪枝（SDD §9.5 唯一定义点）。
//
// 增量对账（PollOnce，FR-34 路径 B）：目录级 mtime 比对——父目录列举时
// 记录子目录 mtime，子目录 mtime 未变且已扫描过 → 跳过其 List；未跳过的
// 目录内做 (新增/修改/删除) 三类元数据 diff，逐条走 T-13 状态机。
package sync

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"log/slog"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	stdsync "sync"
	"time"

	"github.com/cloudsync/drive/internal/fs/local"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// CloudLister 是对账所需的云端元数据窄接口（生产注入 driver.Driver，测试注入 fake）。
//
// 刻意不依赖完整 Driver 接口：对账只读目录树，测试实现成本从"实现 20+ 方法"
// 降为"实现 1 个 List"。
type CloudLister interface {
	List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error)
}

// Mode 是对账模式（openapi：full 首次全量 / repair 重建索引）。
type Mode string

// 对账模式枚举。
const (
	// ModeFull 首次/常规全量对账。
	ModeFull Mode = "full"
	// ModeRepair 重建：清空该同步盘的 sync_state 后重扫（nodes 走 upsert 覆盖，
	// 残留孤儿行由 child_count 机制收敛；SDD §13 故障表口径）。
	ModeRepair Mode = "repair"
)

// ReconcileError 是对账过程中单个目录的失败条目（openapi ReconcileProgress.errors）。
type ReconcileError struct {
	Dir  string `json:"dir"`
	Code string `json:"code"`
}

// ReconcileProgress 是一次对账的可观测进度快照（openapi ReconcileProgress）。
//
// 相位口径（与 openapi enum 一致）：
//
//	scan_cloud   云端目录树 BFS 列举（Total 未知 = -1）
//	scan_local   本地快照遍历 + 逐条比对（Total = 云端索引条目数，已知下界）
//	diff         比对完成、开始批量落库
//	placeholders 状态行落库完成、进入占位创建/任务提交
//	done         本轮成功收尾（Total = Scanned）
//	failed       真实错误中止（ctx 取消**不**报此相位，见 reportFailure）
//
// idle / paused 不在对账器职责内：由 API 层按会话状态给出（对账器无权断言
// "用户暂停"还是"进程退出"）。
type ReconcileProgress struct {
	Phase   string           `json:"phase"`
	Scanned int64            `json:"scanned"`
	Total   int64            `json:"total"` // -1 = 未知
	ETAms   *int64           `json:"etaMs,omitempty"`
	Errors  []ReconcileError `json:"errors,omitempty"`
}

// progressErrorLimit 是进度快照里失败目录明细的条数上限（超出丢弃）。
//
// 进度面是观测用的：满屏失败时逐条透出既撑内存也让 UI 无意义地膨胀，
// 故明细截断到 20 条；**总计数**不受此限（见 Report.Errors）。
const progressErrorLimit = 20

// progressReportEvery 是本地遍历阶段的进度上报粒度（每处理这么多条目报一次）。
const progressReportEvery = 200

// errCode 取错误的稳定错误码（无法识别时兜底 SYS_INTERNAL，保证 code 非空）。
func errCode(err error) string {
	if err == nil {
		return string(model.CodeSysInternal)
	}
	if c := model.CodeOf(err); c != "" {
		return string(c)
	}
	return string(model.CodeSysInternal)
}

// Report 是一次对账的差异报告（四类差异 + 附加计数，SDD §9.3）。
type Report struct {
	// OnlyLocal 仅本地存在。
	OnlyLocal int64
	// OnlyCloud 仅云端存在。
	OnlyCloud int64
	// BothDiffer 双端均有但内容不同（含类型不匹配）。
	BothDiffer int64
	// BothSame 双端一致。
	BothSame int64
	// PendingDelete 待删除裁决（删除场景单列）。
	PendingDelete int64
	// Conflict 双端变且指纹不同（Compute 判 conflict）。
	Conflict int64
	// Skipped 被剪枝条目数（.cloudsync-trash 等）。
	Skipped int64
	// Errors 非致命错误数（单目录/单条目失败，不中断）。
	Errors int64
	// ListRequests 本轮云端 List 请求数（验收③的请求数口径）。
	ListRequests int64
	// TasksSubmitted 本轮提交的传输任务数。
	TasksSubmitted int64
	// InlineDownloads 是按阈值（L1 小文件预下载）升级为下载的条目数（P0 十三轮）。
	InlineDownloads int64
	// ConflictHealed 是"内容等价、仅 mtime 不同"被自愈为 synced 的冲突数（P0 十四轮）。
	ConflictHealed int64
	// PlaceholdersCreated 本轮创建的占位数（文件+目录；T-19）。
	PlaceholdersCreated int64
	// PlaceholderFailed 占位创建失败数（单条失败不中断对账）。
	PlaceholderFailed int64
	// OnlyLocalSample 是至多 onlyLocalSampleSize 条"仅本地"条目的相对路径。
	//
	// 用途：方向切换确认流的 `ConfirmChallenge.impact.sample`（用户要看到
	// "哪些文件将不再同步"，空样本等于让用户在盲签）。与 OnlyLocal **同源同轮**
	// 采集，因此样本非空时其条数必然 ≤ OnlyLocal；为空表示本轮没有本地独有条目。
	//
	// 为什么不查 sync_state：本地独有条目在状态表里可能是 `local_only`、
	// `pending_upload`，甚至**尚无行**（文件刚落地、本轮对账还没跑过）——
	// 按 state 查会稳定漏样，实测"影响面 3 个文件、样本 0 条"。见 P0 十九轮。
	OnlyLocalSample []string
	// ErrorDirs 是本轮失败目录明细（至多 progressErrorLimit 条），内部传递用：
	// 上层读它填 openapi ReconcileProgress.errors。不参与序列化（Report 本身
	// 也从不整体序列化，这里显式 `json:"-"` 只是防止将来误用）。
	//
	// 语义与 Errors 的关系：Errors 是**计数**（含拿不到目录名的聚合计数，
	// 例如本地 Walk 的逐条跳过、任务提交失败），ErrorDirs 是**有目录名的明细**，
	// 因此 len(ErrorDirs) ≤ Errors 只在下限意义上成立——明细被截断或某处只有
	// 计数时会更少，二者不要求相等。
	ErrorDirs []ReconcileError `json:"-"`
	// errMu 保护 ErrorDirs：scanCloud 的多个 BFS worker 会并发上报失败目录。
	errMu stdsync.Mutex
	// errSink 是实时副本的接收方（由 Run/PollOnce 接到 Reconciler.noteErr）。
	errSink func(ReconcileError)
}

// noteErrorDir 记录一条失败目录明细（超限丢弃，不报错、不改计数）。
//
// 为什么双写两处（Report.ErrorDirs + errSink → Reconciler.errs）：
//   - Report.ErrorDirs 是"本轮聚合结果"，Run 返回后由上层一次性读取，可安全
//     带上限截断；
//   - 进度快照（snapshot）可能在**任意时刻被任意 worker 触发**，不能去读正在
//     被并发写的 Report，因此对账器自己持有一份同样截断的实时副本，由
//     Reconciler 的锁保护（见 Reconciler.errs）。两处内容同源、上限相同。
func (rep *Report) noteErrorDir(dir, code string) {
	e := ReconcileError{Dir: dir, Code: code}
	rep.errMu.Lock()
	if len(rep.ErrorDirs) < progressErrorLimit {
		rep.ErrorDirs = append(rep.ErrorDirs, e)
	}
	rep.errMu.Unlock()
	if rep.errSink != nil {
		rep.errSink(e)
	}
}

// onlyLocalSampleSize 是 OnlyLocalSample 的条数上限（与 openapi
// ConfirmChallenge.impact.sample 的呈现上限一致，不宜随对账规模增长）。
const onlyLocalSampleSize = 5

// noteOnlyLocal 采样一条"仅本地"条目（超限即丢弃，不报错、不计数）。
func (rep *Report) noteOnlyLocal(rel string) {
	if len(rep.OnlyLocalSample) >= onlyLocalSampleSize {
		return
	}
	rep.OnlyLocalSample = append(rep.OnlyLocalSample, rel)
}

// cloudMeta 是云端条目的比对元数据（紧凑布局：9.4 万条 ≈ 8MB）。
type cloudMeta struct {
	NodeID int64
	IsDir  bool
	Size   int64
	Mtime  int64
	Hash   string
}

// ReconcilerOptions 是对账器构造参数。
type ReconcilerOptions struct {
	// Store 是索引库。
	Store store.Store
	// Lister 是云端元数据源（必填）。
	Lister CloudLister
	// Transfers 是传输任务提交口；nil = 只算状态不提交（测试 dry-run）。
	Transfers TransferSubmitter
	// Now 可注入假时钟（Unix ms）；nil 用 time.Now。
	Now func() int64
	// PollIntervalSec 是增量对账周期（秒）；0 = model.DefaultPollIntervalSec。
	// 仅作为发现延迟的口径依据；周期调度由上层（app/API）驱动 PollOnce。
	PollIntervalSec int
	// ListConcurrency 是云端目录列举并发；0 = 4（SDD §9.3 预算表）。
	ListConcurrency int
	// MtimeToleranceMs 是 mtime 容差（毫秒）；0 = 2000（SDD §9.4：max(2s, cap 精度)）。
	MtimeToleranceMs int64
	// LocalConcurrency 是本地遍历 worker 数；0 = 4。
	LocalConcurrency int
	// Logger 可注入日志；nil 用 slog.Default()。
	Logger *slog.Logger
	// Progress 可选进度回调（phase ∈ {scan_cloud, scan_local, diff,
	// placeholders, done, failed}；done = 该相位已处理的条目数）。
	//
	// 保留给既有调用方（旧口径：只有相位名 + 计数），新代码请用 ProgressFn。
	Progress func(phase string, done int64)
	// ProgressFn 上报结构化进度（openapi ReconcileProgress）；与 Progress 并存，
	// 后者保留给既有调用方，两条 hook 内容同源、互不影响。
	//
	// 回调可能来自多个并发 worker，实现方需自行保证线程安全。
	ProgressFn func(ReconcileProgress)
	// Conflicts 是冲突服务（T-15，P0 十二轮）：对账检出的冲突在此建 conflict
	// 记录行（含策略执行）。此前对账完全没接它 → sync_state 标 conflict 但
	// conflicts 表无行，用户无法裁决（悬空冲突）。
	Conflicts *ConflictService
	// InlineDownloadMaxBytes 是 L1 阈值预下载上限（P0 十三轮）：
	// cloud_only 文件 size ≤ 本值时**直接排队下载**（不建占位，双击即可打开）；
	// 超过则保持稀疏占位。0 = 关闭（旧行为：一律占位）。默认由设置项注入 20MB。
	InlineDownloadMaxBytes int64
	// PlaceholderCreator 为仅云端条目建本地占位（T-19）：
	// l1.Creator（降级 L1 稀疏）或 cfapi.Creator（原生）；nil = M2 形态（本地不出现）。
	PlaceholderCreator PlaceholderCreator
}

// Reconciler 实现首次与增量对账。
type Reconciler struct {
	opts ReconcilerOptions
	// 活动任务判活缓存（P0 十轮陈旧活动态自愈；单账号键集 2s TTL）。
	actMu    stdsync.Mutex
	actCache map[string]activeKeyEntry

	// ---- 进度快照状态（openapi ReconcileProgress）----
	//
	// startedAt/total/errs 会被 scanCloud 的多个 worker 并发读写，统一由
	// progMu 保护；snapshot 在锁内拷贝、锁外回调（用户 hook 可能重入对账器，
	// 持锁调用等于给自己埋死锁）。
	progMu    stdsync.Mutex
	startedAt time.Time        // 本轮起始时刻（ETA 基准）
	total     int64            // 本轮待处理条目总数；-1 = 未知
	errs      []ReconcileError // 本轮失败目录明细（实时副本，上限 progressErrorLimit）
}

// NewReconciler 构造对账器。
func NewReconciler(opts ReconcilerOptions) (*Reconciler, error) {
	if opts.Store == nil || opts.Lister == nil {
		return nil, model.E(model.CodeParamInvalid, "reconciler: 需要 Store 与 Lister")
	}
	if opts.Now == nil {
		opts.Now = func() int64 { return time.Now().UnixMilli() }
	}
	if opts.PollIntervalSec <= 0 {
		opts.PollIntervalSec = model.DefaultPollIntervalSec
	}
	if opts.ListConcurrency <= 0 {
		opts.ListConcurrency = 4
	}
	if opts.MtimeToleranceMs <= 0 {
		opts.MtimeToleranceMs = 2000
	}
	if opts.LocalConcurrency <= 0 {
		opts.LocalConcurrency = 4
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Reconciler{opts: opts, total: -1}, nil
}

// beginProgress 重置本轮进度基线（Run / PollOnce 开头调用）。
//
// total 先置 -1（未知）：云端扫描阶段没人知道总条目数，谎报 0 会让 UI 的
// 进度条看起来"已满"（openapi 明确 -1 表示未知）。
func (r *Reconciler) beginProgress() {
	r.progMu.Lock()
	r.startedAt = time.Now()
	r.total = -1
	r.errs = nil
	r.progMu.Unlock()
}

// setTotal 设置本轮待处理条目总数（未知用 -1）。
func (r *Reconciler) setTotal(total int64) {
	r.progMu.Lock()
	r.total = total
	r.progMu.Unlock()
}

// noteErr 记录一条失败目录明细到实时副本（进度快照的数据源）。
func (r *Reconciler) noteErr(e ReconcileError) {
	r.progMu.Lock()
	if len(r.errs) < progressErrorLimit {
		r.errs = append(r.errs, e)
	}
	r.progMu.Unlock()
}

// snapshot 按当前状态生成一条结构化进度快照。
//
// ETA 是线性外推：elapsed × (total-done) / done。三项任一非正一律给 nil
// （未知不足以外推：done=0 除零、total 未知无从外推、elapsed 为 0 也无意义）。
func (r *Reconciler) snapshot(phase string, done int64) ReconcileProgress {
	r.progMu.Lock()
	total := r.total
	started := r.startedAt
	errs := make([]ReconcileError, len(r.errs))
	copy(errs, r.errs)
	r.progMu.Unlock()

	if phase == "done" {
		total = done // 收尾：总数 = 已扫数（进度条走满）
	}
	p := ReconcileProgress{Phase: phase, Scanned: done, Total: total, Errors: errs}
	if total > 0 && done > 0 {
		if elapsed := time.Since(started); elapsed > 0 {
			eta := elapsed.Milliseconds() * (total - done) / done
			if eta < 0 {
				eta = 0 // 本地条目数超过云端下界时 total-done 为负
			}
			p.ETAms = &eta
		}
	}
	return p
}

// progress 触发进度回调（nil 安全）。两条 hook 同源：旧的 Progress 保相位/
// 计数口径不变，新的 ProgressFn 收结构化快照。
func (r *Reconciler) progress(phase string, done int64) {
	if r.opts.Progress != nil {
		r.opts.Progress(phase, done)
	}
	if r.opts.ProgressFn != nil {
		r.opts.ProgressFn(r.snapshot(phase, done))
	}
}

// reportFailure 上报 failed 相位——**仅当 ctx 未被取消**。
//
// ctx 取消既可能是"用户暂停对账"也可能是"进程退出"，对账器无权断言这是失败；
// paused / failed 的判定留给 API 层（它才知道会话是被暂停还是被中止）。
func (r *Reconciler) reportFailure(ctx context.Context, done int64) {
	if ctx.Err() != nil {
		return
	}
	r.progress("failed", done)
}

// ---- 断点续跑的轮次游标（settings KV） ----

func roundKey(rootID string) string { return "reconcile_round:" + rootID }

// loadRound 读取未完成的轮次时间戳；不存在返回 0。
func (r *Reconciler) loadRound(ctx context.Context, rootID string) int64 {
	v, err := r.opts.Store.Settings().Get(ctx, roundKey(rootID), rootID)
	if err != nil || v == "" {
		return 0
	}
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

// saveRound 持久化轮次时间戳（断点续跑的锚点）。
func (r *Reconciler) saveRound(ctx context.Context, rootID string, round int64) error {
	return r.opts.Store.Settings().Set(ctx, roundKey(rootID), rootID,
		strconv.FormatInt(round, 10))
}

// clearRound 轮次完成后清除断点（下次全量从零开始）。
func (r *Reconciler) clearRound(ctx context.Context, rootID string) {
	_ = r.opts.Store.Settings().Delete(ctx, roundKey(rootID), rootID)
}

// Run 执行一次对账。可取消；中断后再次调用自动续跑（验收③）。
func (r *Reconciler) Run(ctx context.Context, rootID string, mode Mode) (*Report, error) {
	root, err := r.opts.Store.SyncRoots().Get(ctx, rootID)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreNotFound, err, "同步盘不存在: %s", rootID)
	}

	rep := &Report{errSink: r.noteErr}
	r.beginProgress()
	r.progress("scan_cloud", 0)
	// 排除规则匹配器（FR-38）：一次解析，云端剪枝与本地比对共用同一口径。
	ex := NewExcludeMatcher(root.ExcludeRules)
	round := r.loadRound(ctx, rootID)
	if round == 0 {
		round = r.opts.Now()
		if err := r.saveRound(ctx, rootID, round); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "保存对账轮次失败")
		}
	}

	if mode == ModeRepair {
		// 重建：清本同步盘状态行（nodes 由 upsert 覆盖）。
		if _, err := r.opts.Store.SyncStates().DeleteByRoot(ctx, rootID); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "清理同步状态失败")
		}
	}

	// ---- 阶段 1：云端目录树（BFS + 断点续跑）----
	cloudIdx, err := r.scanCloud(ctx, root, round, rep, ex)
	if err != nil {
		// ctx 取消：断点已落，直接返回（续跑接手）；非取消的真实错误才报 failed。
		r.reportFailure(ctx, 0)
		return rep, err
	}

	// ---- 阶段 2+3：本地快照 + 差异计算 + 批量落库 ----
	//
	// total 取**云端索引条目数**：本地条目数是流式遍历出来的，事前未知，这是
	// 目前唯一已知的下界（允许后续被本地条目数超过，ETA 只是粗估，不做保证）。
	r.setTotal(int64(len(cloudIdx)))
	r.progress("scan_local", 0)
	if err := r.diffAndApply(ctx, root, cloudIdx, rep, false, ex); err != nil {
		r.reportFailure(ctx, rep.BothSame+rep.OnlyLocal+rep.OnlyCloud+rep.BothDiffer)
		return rep, err
	}

	// ---- 收尾：清断点 ----
	r.clearRound(ctx, rootID)
	r.progress("done", rep.BothSame+rep.OnlyLocal+rep.OnlyCloud+rep.BothDiffer)
	r.opts.Logger.Info("sync.reconcile.done",
		"root", rootID, "mode", mode,
		"only_local", rep.OnlyLocal, "only_cloud", rep.OnlyCloud,
		"both_differ", rep.BothDiffer, "both_same", rep.BothSame,
		"pending_delete", rep.PendingDelete, "conflict", rep.Conflict,
		"list_requests", rep.ListRequests, "tasks", rep.TasksSubmitted)
	return rep, nil
}

// bfsItem 是云端 BFS 队列项。
type bfsItem struct {
	rel      string // 同步盘根相对路径（"" = 根）
	dirMtime int64  // 父目录列举时看到的该目录 mtime（PollOnce 跳过判定用）
}

// markerFlushEvery 是目录摘要标记的增量落库节奏：每攒够这么多目录刷一次
// （nodes 批先刷）。中断/崩溃最多重扫这么多目录——这是断点续跑的粒度下限，
// 也保证验收③的"请求数差异 ≤5%"在中途取消场景下成立。
const markerFlushEvery = 100

// dirBFS 是云端 BFS 的工作队列（active 计数终止模式，同 local 包的 dirQueue）。
type dirBFS struct {
	mu     stdsync.Mutex
	cond   *stdsync.Cond
	queue  []bfsItem
	active int
	done   bool
}

func newDirBFS() *dirBFS {
	b := &dirBFS{}
	b.cond = stdsync.NewCond(&b.mu)
	return b
}

func (b *dirBFS) push(it bfsItem) {
	b.mu.Lock()
	b.queue = append(b.queue, it)
	b.cond.Broadcast()
	b.mu.Unlock()
}

func (b *dirBFS) pop() (bfsItem, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for {
		if len(b.queue) > 0 {
			it := b.queue[0]
			b.queue = b.queue[1:]
			b.active++
			return it, true
		}
		if b.active == 0 {
			b.done = true
			b.cond.Broadcast()
			return bfsItem{}, false
		}
		b.cond.Wait()
	}
}

func (b *dirBFS) finish() {
	b.mu.Lock()
	b.active--
	if b.active == 0 && len(b.queue) == 0 {
		b.done = true
		b.cond.Broadcast()
	}
	b.mu.Unlock()
}

// abort 强制终止（ctx 取消时唤醒等待中的 worker）。
func (b *dirBFS) abort() {
	b.mu.Lock()
	b.done = true
	b.cond.Broadcast()
	b.mu.Unlock()
}

// scanCloud 扫描云端目录树：
//   - 已完成目录（dir_loaded_at == round）从 DB 读子树（续跑不重复 List）；
//   - 未完成目录走 Lister.List 分页列举，条目 500/事务落 nodes；
//   - 返回 rel → cloudMeta 索引（比对用；本地遍历阶段逐步 delete 标记已见）；
//   - 排除规则命中（FR-38）与 .cloudsync-trash 一样剪枝，不进索引不落 nodes。
func (r *Reconciler) scanCloud(ctx context.Context, root *model.SyncRoot, round int64,
	rep *Report, ex *ExcludeMatcher) (map[string]cloudMeta, error) {

	cloudIdx := make(map[string]cloudMeta, 1024)
	// cloudIdx 由 BFS worker 并发写（processDir / loadChildrenFromDB），
	// 单独互斥保护（读侧 diffAndApply 在 scanCloud 完成后才开始，无竞争）。
	var cloudMu stdsync.Mutex
	idxPut := func(rel string, m cloudMeta) {
		cloudMu.Lock()
		cloudIdx[rel] = m
		cloudMu.Unlock()
	}
	nodeStore := r.opts.Store.Nodes()

	// 扫描期计数（多 worker 并发累加，收尾合并进 rep）。
	var cntMu stdsync.Mutex
	var listReqs, skipped, errs int64

	// 云端进度（scan_cloud 相位的 scanned）：原口径是"本目录列举条目数"，
	// 逐目录上报会让 scanned 在目录间忽大忽小（进度条倒退）。改为**累计**口径，
	// 并把"累加 + 回调"一起串行化——多个 worker 各自算出累计值后脱离锁上报，
	// 观测侧仍会看到乱序。契约：进度回调不得回调对账器本身。
	var cloudProgMu stdsync.Mutex
	var cloudScanned int64
	reportCloud := func(listed int64) {
		cloudProgMu.Lock()
		cloudScanned += listed
		r.progress("scan_cloud", cloudScanned)
		cloudProgMu.Unlock()
	}

	// 根行必须先落库：目录标记与子项挂父都按 rel_path 定位到它
	//（子项挂父的父行查找 = 根行/父目录行；行缺失会让挂父子查询返回 NULL）。
	if _, err := r.ensureRootNode(ctx, root); err != nil {
		return nil, err
	}

	// 共享批缓冲（worker 间互斥；500/事务）。
	var batchMu stdsync.Mutex
	var batch []model.Node
	flush := func(c context.Context) error {
		batchMu.Lock()
		defer batchMu.Unlock()
		if len(batch) == 0 {
			return nil
		}
		if err := nodeStore.UpsertBatch(c, batch); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}
	appendNode := func(n model.Node) error {
		batchMu.Lock()
		batch = append(batch, n)
		over := len(batch) >= 500
		batchMu.Unlock()
		if over {
			return flush(ctx)
		}
		return nil
	}

	// 目录摘要标记（断点续跑的跳过依据）+ 子项挂父（延迟回填）。
	//
	// 延迟挂父：子行落库时父行可能尚未提交（拿不到父 ID），故扫描期
	// parent_id 留空，随目录标记经 UpdateChildCountByPath 统一回填——
	// 这把每目录两次独立写事务（ensure 占位 + UpdateChildCount）降为
	// 每 100 目录一次批量事务。没有这一步，唯一写者攒批窗口下
	// 1.2 万目录就是 40 分钟量级（T-14 heavy 实测踩坑）。
	var markerMu stdsync.Mutex
	var markers []store.DirMarker
	flushMarkers := func(c context.Context) error {
		markerMu.Lock()
		if len(markers) == 0 {
			markerMu.Unlock()
			return nil
		}
		pending := markers
		markers = make([]store.DirMarker, 0, markerFlushEvery)
		markerMu.Unlock()
		if err := nodeStore.UpdateChildCountByPath(c, root.AccountID, pending); err != nil {
			// 刷失败把批次放回队首：标记略旧只影响续跑起点，不影响正确性。
			markerMu.Lock()
			markers = append(pending, markers...)
			markerMu.Unlock()
			return err
		}
		return nil
	}
	addMarker := func(dirCloudRel string, listed int64, childRels []string) {
		m := store.DirMarker{
			RelPath: dirCloudRel, ChildCount: listed, LoadedAt: round,
			Etag: "reconcile", ChildRelPaths: childRels,
		}
		markerMu.Lock()
		markers = append(markers, m)
		over := len(markers) >= markerFlushEvery
		markerMu.Unlock()
		if !over {
			return
		}
		// 不变式：标记落库前必须先刷 nodes 批——否则"标记 ⇒ 子树已落库"
		// 被破坏，中断续跑会按标记跳过尚未落库的子树（索引丢条目）。
		if err := flush(ctx); err != nil {
			return // nodes 刷失败则标记也不落（下轮重扫，无数据损失）
		}
		_ = flushMarkers(ctx) // 标记刷失败由收尾兜底
	}

	bfs := newDirBFS()

	// processDir 处理一个目录：续跑读 DB，否则列举落库。
	// 目录自身的 nodes 行由其父目录的列举统一落库（本函数只读不写目录行）；
	// 根行例外，由 ensureRootNode 在扫描开始时确保存在。
	processDir := func(it bfsItem) error {
		cloudRel := joinCloudPath(root.CloudRelPath, it.rel)

		// 续跑跳过判定：本轮已完成 → 从 DB 读子树（0 网络请求）。只读判定。
		if it.rel != "" {
			n, nerr := nodeStore.GetByPath(ctx, root.AccountID, cloudRel)
			if nerr == nil {
				if n.DirLoadedAt == round {
					return r.loadChildrenFromDB(ctx, root, n, round, idxPut, bfs.push)
				}
			} else if model.CodeOf(nerr) != model.CodeStoreNotFound {
				return model.Wrap(model.CodeStoreIO, nerr, "读目录节点失败: %s", cloudRel)
			}
		}

		// 分页列举。
		var listed int64
		var childRels []string
		page := model.Page{Limit: model.PageDefaultLimit}
		for {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			res, lerr := r.opts.Lister.List(ctx, model.CloudPath{
				Drive:   "", // 生产由 driver 适配层补全；fake 按 RelPath 匹配
				Account: root.AccountID, RelPath: cloudRel,
			}, page)
			if lerr != nil {
				// 单目录失败 → 计数继续（SRS：单目录失败不中断整树）。
				// 不写标记：该目录下轮重扫（子项行已落库的走"无变化不重写"）。
				cntMu.Lock()
				errs++
				cntMu.Unlock()
				// 失败目录明细（进度面）：此处只递增聚合计数（errs 是 worker
				// 局部计数器，收尾才合并进 rep.Errors），故在计数点同点登记明细。
				rep.noteErrorDir(cloudRel, errCode(lerr))
				r.opts.Logger.Warn("sync.reconcile.list_failed", "dir", cloudRel, "err", lerr)
				return nil
			}
			cntMu.Lock()
			listReqs++
			cntMu.Unlock()

			for i := range res.Entries {
				e := &res.Entries[i]
				childRel := it.rel + "/" + e.Name
				if it.rel == "" {
					childRel = e.Name
				}
				if local.SkipTrash(childRel) {
					cntMu.Lock()
					skipped++
					cntMu.Unlock()
					continue
				}
				if ex != nil && ex.Match(childRel) != "" {
					// 排除规则命中（FR-38）：不进索引、不落 nodes、不入 BFS
					//（整棵子树剪枝），计数进 Skipped。
					cntMu.Lock()
					skipped++
					cntMu.Unlock()
					continue
				}
				idxPut(childRel, cloudMeta{
					IsDir: e.IsDir, Size: e.Size, Mtime: e.Mtime, Hash: e.Hash,
				})
				if e.IsDir {
					bfs.push(bfsItem{rel: childRel, dirMtime: e.Mtime})
				}
				childCloudRel := joinCloudPath(root.CloudRelPath, childRel)
				childRels = append(childRels, childCloudRel)
				// 无变化条目不重写行：重写会把 dir_loaded_at 扫描标记清零
				//（续跑时父目录 re-list 会抹掉已完成子目录的断点），
				// 同时把全量对账的写量从 O(全树) 降为 O(差异)。
				// rel_path 本身编码层级（父变则 rel 变），故无需比对 parent_id。
				if existing, gerr := nodeStore.GetByPath(ctx, root.AccountID, childCloudRel); gerr == nil &&
					existing.IsDir == e.IsDir && existing.Size == e.Size &&
					existing.MtimeCloud == e.Mtime && existing.HashCloud == e.Hash &&
					existing.IsTrashed == e.IsTrashed {
					listed++
					continue
				}
				// 延迟挂父：parentID 传 0（留空），由目录摘要标记统一回填。
				if err := appendNode(entryToNode(root, e, childRel, 0, r.opts.Now())); err != nil {
					return model.Wrap(model.CodeStoreIO, err, "批量落 nodes 失败")
				}
				listed++
			}
			if !res.HasMore {
				break
			}
			page.Cursor = res.NextCursor
		}

		// 标记"本轮已扫"（断点续跑的跳过依据）+ 回填本目录子项的 parent_id，
		// 并把本目录元数据补全进索引。
		addMarker(cloudRel, listed, childRels)
		if it.rel != "" {
			idxPut(it.rel, cloudMeta{IsDir: true, Mtime: it.dirMtime})
		}
		reportCloud(listed)
		return nil
	}

	// 种子先于 worker 启动入队（否则首个 pop() 会因"空队列 + active=0"
	// 误判遍历完成，scanCloud 静默返回空索引——已实测踩坑）。
	bfs.push(bfsItem{})

	// worker 池。
	var wg stdsync.WaitGroup
	for i := 0; i < r.opts.ListConcurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				it, ok := bfs.pop()
				if !ok {
					return
				}
				if ctx.Err() != nil {
					// 取消发生在"已领到任务"之后：pop 已把 active++（租约），
					// 不归还的话 active 永远不减 → 队列空 + active>0 的其它
					// worker 会在 pop 里 Cond.Wait 到进程结束（wg.Wait 死锁，
					// 实测：云端扫描中途暂停必现）。故先 finish 再退出。
					bfs.finish()
					return
				}
				if err := processDir(it); err != nil {
					cntMu.Lock()
					errs++
					cntMu.Unlock()
					// 失败目录明细（进度面）：dir 用账号级云端路径，
					// 与 openapi errors[].dir 口径一致（上层直接展示）。
					rep.noteErrorDir(joinCloudPath(root.CloudRelPath, it.rel), errCode(err))
					r.opts.Logger.Warn("sync.reconcile.dir_failed", "dir", it.rel, "err", err)
				}
				bfs.finish()
			}
		}()
	}
	doneCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
	}()
	// ctx 取消 → 唤醒全部 worker。
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			bfs.abort()
		case <-stop:
		}
	}()

	<-doneCh
	close(stop)

	// 收尾（含取消路径）：finCtx 保证 ctx 取消后仍能把已扫内容落库。
	// 顺序不可变：先刷 nodes 批、再刷目录标记——"标记 ⇒ 子树已落库"若被
	// 破坏，续跑会按标记跳过尚未落库的子树（索引丢条目，且会误判为本地多出）。
	finCtx := context.WithoutCancel(ctx)
	if err := flush(finCtx); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "批量落 nodes 失败")
	}
	if err := flushMarkers(finCtx); err != nil {
		// 标记刷失败不中止：断点略旧 → 续跑多扫部分目录，正确性不受影响。
		r.opts.Logger.Warn("sync.reconcile.marker_flush_failed", "err", err.Error())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cntMu.Lock()
	rep.ListRequests, rep.Skipped, rep.Errors = listReqs, skipped, errs
	cntMu.Unlock()
	return cloudIdx, nil
}

// ensureDirNode 确保目录的 nodes 行存在（不存在则建行）。现仅用于同步盘根
// 行（普通目录行由其父目录的列举统一落库，摘要由目录标记批量补齐）。
func (r *Reconciler) ensureDirNode(ctx context.Context, root *model.SyncRoot,
	cloudRel string) (*model.Node, error) {

	nodeStore := r.opts.Store.Nodes()
	if n, err := nodeStore.GetByPath(ctx, root.AccountID, cloudRel); err == nil {
		return n, nil
	} else if model.CodeOf(err) != model.CodeStoreNotFound {
		return nil, model.Wrap(model.CodeStoreIO, err, "读目录节点失败: %s", cloudRel)
	}
	name := path.Base("/" + cloudRel)
	n := model.Node{
		AccountID: root.AccountID,
		RelPath:   cloudRel,
		Name:      name,
		IsDir:     true,
		Origin:    model.OriginCloudScan,
		CreatedAt: r.opts.Now(),
		UpdatedAt: r.opts.Now(),
	}
	if _, err := nodeStore.Upsert(ctx, &n); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "建目录节点失败: %s", cloudRel)
	}
	return nodeStore.GetByPath(ctx, root.AccountID, cloudRel)
}

// ensureRootNode 确保同步盘根的 nodes 行存在，返回该行。
func (r *Reconciler) ensureRootNode(ctx context.Context, root *model.SyncRoot) (*model.Node, error) {
	if root.CloudRelPath == "" {
		// 根前缀为空（整账号绑定）：rel_path = "" 的行。
		return r.ensureDirNode(ctx, root, "")
	}
	return r.ensureDirNode(ctx, root, root.CloudRelPath)
}

// loadChildrenFromDB 续跑路径：目录本轮已扫完，从 nodes 读回子树。
// 子目录继续入队（它们各自再判断是否已扫）。
func (r *Reconciler) loadChildrenFromDB(ctx context.Context, root *model.SyncRoot,
	dirNode *model.Node, round int64, put func(string, cloudMeta),
	push func(bfsItem)) error {

	q := store.ListQuery{AccountID: root.AccountID, ParentID: &dirNode.ID, Limit: 1000}
	for {
		page, err := r.opts.Store.Nodes().List(ctx, q)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "读回子树失败")
		}
		for i := range page.Items {
			n := &page.Items[i]
			rel := trimCloudPrefix(root.CloudRelPath, n.RelPath)
			put(rel, cloudMeta{NodeID: n.ID, IsDir: n.IsDir,
				Size: n.Size, Mtime: n.MtimeCloud, Hash: n.HashCloud})
			if n.IsDir {
				push(bfsItem{rel: rel, dirMtime: n.MtimeCloud})
			}
		}
		if !page.HasMore {
			return nil
		}
		q.Cursor = page.NextCursor
	}
}

// entryToNode 把云端条目转为 nodes 行（parentID <= 0 时置 NULL——外键约束）。
func entryToNode(root *model.SyncRoot, e *model.CloudEntry, cloudRel string,
	parentID int64, now int64) model.Node {

	var parent *int64
	if parentID > 0 {
		parent = &parentID
	}
	return model.Node{
		AccountID:  root.AccountID,
		ParentID:   parent,
		RelPath:    cloudRel,
		Name:       e.Name,
		IsDir:      e.IsDir,
		Size:       e.Size,
		SizeKnown:  e.SizeKnown,
		MtimeCloud: e.Mtime,
		CtimeCloud: e.CreatedAt,
		CloudID:    e.CloudID,
		HashCloud:  e.Hash,
		HashAlgo:   e.HashAlgo,
		IsTrashed:  e.IsTrashed,
		Origin:     model.OriginCloudScan,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
}

// ---- 阶段 2+3：本地快照 + 差异 + 落库 ----

// diffAndApply 流式遍历本地树，逐条与 cloudIdx 比对：
// 本地遍历命中即 delete(cloudIdx, rel)（遍历结束后剩余 = 仅云端），
// 差异经 AssembleStateInput + Compute（复用 T-13）产出状态行，500/事务落库。
//
// dry=true 为只读预估模式（T-16 Estimate）：跳过 sync_state 落库与任务
// 提交，其余判定路径（分类计数 / TasksSubmitted）与实际完全一致。
//
// ex 是排除规则匹配器（FR-38，可为 nil）：命中的条目不进 11 态机、
// 不产生任务，落 ignored 状态行并计入 Skipped。
func (r *Reconciler) diffAndApply(ctx context.Context, root *model.SyncRoot,
	cloudIdx map[string]cloudMeta, rep *Report, dry bool, ex *ExcludeMatcher) error {

	stateStore := r.opts.Store.SyncStates()
	now := r.opts.Now()

	// 进度计数（scan_local 相位的 scanned）：本地遍历 worker 并发回调，
	// 故自备互斥；每 progressReportEvery 条上报一次（不逐条刷 UI）。
	//
	// 回调在锁内调用：多个 worker 若各自算出计数再脱离锁上报，观测侧会看到
	// "400 → 200"这种倒退（进度条回跳）。契约：进度回调不得回调对账器本身。
	var doneMu stdsync.Mutex
	var doneN int64
	bumpDone := func() {
		doneMu.Lock()
		defer doneMu.Unlock()
		doneN++
		if doneN%progressReportEvery == 0 {
			r.progress("scan_local", doneN)
		}
	}
	doneCount := func() int64 {
		doneMu.Lock()
		defer doneMu.Unlock()
		return doneN
	}

	var rows []model.SyncStateRow
	var pendings []pendingTask
	// 占位创建收集（T-19）：flush 后统一创建，避免对账中途的半成品树。
	type phFile struct {
		root  model.SyncRoot
		rel   string
		size  int64
		mtime int64
		hash  string
	}
	type phDir struct {
		root model.SyncRoot
		rel  string
	}
	var phFiles []phFile
	var phDirs []phDir
	flush := func() error {
		if len(rows) == 0 || dry {
			rows = rows[:0]
			return nil
		}
		if err := stateStore.UpsertBatch(ctx, rows); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "批量落 sync_state 失败")
		}
		rows = rows[:0]
		return nil
	}

	// applyOne 对单条目做比对与状态产出；le == nil 表示本地不存在（仅云端剩余项）。
	applyOne := func(rel string, le *local.Entry) error {
		if rel == "" {
			return nil
		}
		// 排除规则命中（FR-38）：先于一切判定——不进状态机、不产生任务，
		// 落 ignored 行（UI 观测"已忽略"），同时从 cloudIdx 标记已见
		//（仅云端的排除项同样短路，绝不产生下载）。
		if ex != nil {
			if hit := ex.Match(rel); hit != "" {
				rep.Skipped++
				var isDir bool
				if le != nil {
					isDir = le.IsDir
				} else if m, ok := cloudIdx[rel]; ok {
					isDir = m.IsDir // 仅云端剩余项：类型取云端元数据
				}
				delete(cloudIdx, rel)
				if IsBuiltinTempRel(rel) {
					return nil // 内置临时项：连状态行都不产生（P0 十四轮）
				}
				existing, gerr := r.getStateRow(ctx, root.ID, rel)
				if gerr != nil {
					return gerr
				}
				row := buildStateRow(root.ID, rel, isDir,
					StateResult{State: model.StateIgnored, Reason: reasonExcluded},
					model.SubIdle, existing, 0, now)
				rows = append(rows, *row)
				if len(rows) >= 500 {
					return flush()
				}
				return nil
			}
		}
		meta, cloudKnown := cloudIdx[rel]
		delete(cloudIdx, rel) // 标记"本地已见"（剩余 = 仅云端）
		var cm *cloudMeta
		if cloudKnown {
			m := meta
			cm = &m
		}

		// 目录不进 11 态机（面向文件内容），按存在性落固定状态。
		// 行走与文件相同的批量通道（500/事务）——逐目录一次独立写事务在
		// 唯一写者攒批窗口下是 O(目录数) × 200ms 的量级（T-14 heavy 踩坑）。
		isDir := (le != nil && le.IsDir) || (le == nil && cloudKnown && meta.IsDir)
		if isDir {
			existing, err := r.getStateRow(ctx, root.ID, rel)
			if err != nil {
				return err
			}
			st := model.StateSynced
			mtimeLocal := int64(0)
			if le != nil {
				mtimeLocal = le.MtimeMs
			} else if existing != nil {
				mtimeLocal = existing.MtimeLocal // 仅云端：保留旧行的本地 mtime
			}
			transfer := model.SubIdle
			switch {
			case cm == nil:
				rep.OnlyLocal++
				rep.noteOnlyLocal(rel)
				st = model.StateLocalOnly
				// 本地独有目录 → 建目录任务（P0 十六轮）：双向同步的基础能力，
				// 此前只计数不产任务，用户建的文件夹永远传不到云端。
				// 已在队列中的不重复入队（与 taskFor 的判活口径一致）。
				if root.Direction.AllowsUpload() && !r.dirTaskInFlight(ctx, root, rel, existing) {
					cloudRel := joinCloudPath(root.CloudRelPath, rel)
					pendings = append(pendings, pendingTask{
						task: NewSyncTask(model.TransferMkdir, root, rel, cloudRel, nil,
							localAbs(root.LocalPath, rel), cloudRel, 0),
						rel: rel,
					})
					st = model.StatePendingUpload
					transfer = model.SubQueued
					rep.TasksSubmitted++
				}
			case le == nil:
				rep.OnlyCloud++
				st = model.StateCloudOnly
				// 仅云端目录：建本地目录树（树形与云端一致；下一轮按双端存在判 synced）。
				if r.opts.PlaceholderCreator != nil {
					phDirs = append(phDirs, phDir{root: *root, rel: rel})
				}
			default:
				rep.BothSame++
			}
			row := buildStateRow(root.ID, rel, true, StateResult{State: st},
				transfer, existing, mtimeLocal, now)
			if transfer == model.SubQueued {
				// 刚入队 → 清掉上一轮的错误面（陈旧 CLOUD_NOT_FOUND 会误导 UI）。
				row.ErrorCode, row.ErrorDetail = "", ""
			} else {
				row.ErrorCode = existingError(existing)
				row.ErrorDetail = existingDetail(existing)
			}
			rows = append(rows, *row)
			if len(rows) >= 500 {
				return flush()
			}
			return nil
		}

		existing, err := r.getStateRow(ctx, root.ID, rel)
		if err != nil {
			return err
		}

		// L1/原生占位文件（FILE_ATTRIBUTE_OFFLINE）≠ 真实本地内容：
		// 按"本地不存在"参与对账（SDD §9.4 LocalExists 语义），状态保持 cloud_only。
		localExists := le != nil && !le.Offline
		var size, mtime int64
		if le != nil {
			size, mtime = le.Size, le.MtimeMs
		}

		in := AssembleStateInput(existing, root.Direction, root.DeletePolicy,
			localExists, size, mtime, "", cloudMetaToNode(cm))
		// 占位引擎启用（T-19）：首同步仅云端文件建占位而非排队整文件下载。
		in.PlaceholderFirstSync = r.opts.PlaceholderCreator != nil
		res := Compute(in)
		// failed(CLOUD_NOT_FOUND) 自愈重排（P0 十六轮）：父目录缺失是可修复的
		// 环境问题（上传前会逐级 Mkdir 兜底）；PERM_DENIED 等永久错误保持终态。
		requeued := false
		if res.State == model.StateFailed && existing != nil &&
			existing.ErrorCode == string(model.CodeCloudNotFound) &&
			localExists && cm == nil && root.Direction.AllowsUpload() {
			res = StateResult{State: model.StatePendingUpload}
			in.Task = model.SubIdle
			requeued = true
		}

		// 永久性失败终态（P0 十四轮）：云端永久拒绝（PERM_DENIED 如天翼版权限制、
		// 2026-12-10 拆出的 PERM_COPYRIGHT_LIMITED、只读空间）→ 转 failed 终态
		// （UI 显示明确原因），不再留在下载队列反复重试。
		permFailed := existing != nil && model.IsPermanentCloudReject(model.Code(existing.ErrorCode))
		// 不可达说明：Compute(statecalc.go:107) 对 LastError!="" 一律判 failed，故本分支当前恒假；
		// 保留为口径防御，前置假设由 TestQA_V37_LastErrorDominatesCompute 锁定。
		if permFailed && (res.State == model.StateCloudOnly || res.State == model.StatePendingDownload) {
			res = StateResult{State: model.StateFailed}
		}

		// 内容等价自愈（P0 十四轮）：双端同尺寸时比较内容——hash 优先（按云端
		// hash 串长选算法），无云端 hash 则按尺寸判定（WARN 审计）。相同 → synced
		// 并重写基线；不同 → 保持真冲突。避免"下载后 mtime 变化"引发满屏假冲突
		//（实测 14 条全为此类）。
		conflictHealed := false
		if res.State == model.StateConflict && localExists && cm != nil && size == cm.Size {
			if r.conflictContentEqual(ctx, root, rel, cm) {
				res = StateResult{State: model.StateSynced}
				conflictHealed = true
				rep.ConflictHealed++
			}
		}

		// L1 阈值预下载（P0 十三轮）：小文件不做占位、直接下载（双击可开）。
		// 仅作用于"纯云端"条目；已有占位文件重扫时同样命中（转为补下载）。
		if res.State == model.StateCloudOnly && cm != nil && !permFailed &&
			r.opts.InlineDownloadMaxBytes > 0 && cm.Size <= r.opts.InlineDownloadMaxBytes &&
			root.Direction.AllowsDownload() {
			res = StateResult{State: model.StatePendingDownload}
			in.Task = model.SubIdle
			rep.InlineDownloads++
		}
		r.classify(rep, res.State)
		// 采样与计数同点同值（classify 的 OnlyLocal 口径 = local_only + pending_upload），
		// 保证"样本条数 ≤ OnlyLocal"这条不变量在文件分支也成立。
		if res.State == model.StateLocalOnly || res.State == model.StatePendingUpload {
			rep.noteOnlyLocal(rel)
		}

		// 悬空冲突自愈（P0 十二轮）：**既有状态行已是 conflict** 但 conflicts 表
		// 无 open 行（历史遗留：对账当时未接冲突服务）→ 用户无法裁决、状态永卡。
		// 处理：双端同尺寸 → 判 synced（同内容高置信）；否则补建档（Detect），
		// 让裁决端点可用。新检出的冲突（无既有行）保持原语义（引擎侧建档）。
		if res.State == model.StateConflict && r.opts.Conflicts != nil &&
			!r.opts.Conflicts.IsOpen(ctx, root.ID, rel) {
			switch {
			case localExists && cm == nil:
				// 悬空且云端已消失：本地即为唯一副本（同内容上传历史所致）。
				res = StateResult{State: model.StateLocalOnly}
			case !localExists && cm != nil:
				res = StateResult{State: model.StateCloudOnly}
			case existing != nil && existing.SyncState == model.StateConflict &&
				localExists && cm != nil && size == cm.Size:
				// 悬空且双端同尺寸：同内容高置信（上传成功的自指冲突）→ synced。
				res = StateResult{State: model.StateSynced}
			default:
				// 真冲突：只建档不执行策略（对账无副作用，保证"预估=实际"），
				// 用户经 resolve 端点裁决。dry（Estimate）**不得写库**。
				if !dry {
					if _, derr := r.opts.Conflicts.EnsureRecord(ctx, root, rel, in); derr != nil {
						r.opts.Logger.Warn("sync.reconcile.conflict_detect_failed",
							"path", rel, "err", derr.Error())
					}
				}
			}
		}

		// 占位创建收集：仅云端文件（含已有占位的重扫）按云端大小/mtime 建占位。
		// 阈值内的文件已被升级为 pending_download，不会走到这里。
		if r.opts.PlaceholderCreator != nil && res.State == model.StateCloudOnly && cm != nil {
			phFiles = append(phFiles, phFile{root: *root, rel: rel, size: cm.Size,
				mtime: cm.Mtime, hash: cm.Hash})
		}

		// pending 任务预提交（行内直接标记 queued，避免万级单条回写）。
		transfer := in.Task
		if task := r.taskFor(ctx, root, rel, res, existing, in, cm); task != nil {
			pendings = append(pendings, pendingTask{task: task, rel: rel})
			transfer = model.SubQueued
			rep.TasksSubmitted++
		}

		row := buildStateRow(root.ID, rel, false, res, transfer, existing, mtime, now)
		if conflictHealed {
			// 内容等价 → 双端即一致：基线取本次观测（本地 mtime + 云端 mtime/hash）。
			row.Base = model.BaseVersion{MtimeLocal: mtime, MtimeCloud: cm.Mtime, Hash: cm.Hash}
			row.ErrorCode, row.ErrorDetail = "", ""
		}
		if res.State == model.StateFailed && row.ErrorCode == "" {
			// failed 终态必须携带原因（P0 十四轮：PERM_DENIED 需在 UI 可见）。
			row.ErrorCode = existingError(existing)
			row.ErrorDetail = existingDetail(existing)
		}
		if requeued {
			// 重排为待上传 → 清掉上一轮的 CLOUD_NOT_FOUND（陈旧错误面会误导 UI，
			// 也会让"永久失败不重排"的判断在下一轮误命中）。
			row.ErrorCode, row.ErrorDetail = "", ""
		}
		if localExists {
			// 本地有真实内容 → 缓存态为 cached（删除场景判定依赖此语义：
			// uncached = 占位（云端文件、内容未落地），cached = 内容在本盘）。
			row.CacheState = model.CacheCached
		}
		rows = append(rows, *row)
		if len(rows) >= 500 {
			return flush()
		}
		return nil
	}

	// 本地流式遍历（并发受控、symlink/权限错误不中断）。
	var walkMu stdsync.Mutex
	var walkErrs int64
	werr := local.Walk(ctx, root.LocalPath, local.WalkOptions{
		Concurrency:   r.opts.LocalConcurrency,
		Exclude:       local.SkipTrash,
		OfflineDetect: r.opts.PlaceholderCreator != nil, // 占位引擎启用时识别 OFFLINE 文件
		OnError: func(relPath string, err error) {
			walkMu.Lock()
			walkErrs++
			walkMu.Unlock()
			// 失败明细（进度面）：本地条目级失败（权限/symlink 等）。
			// 这里的错误只有单条路径，故 Report.Errors 的计数在下面统一合并，
			// 明细逐条登记——两者语义不同（计数含聚合项，明细必须有目录名）。
			rep.noteErrorDir(relPath, errCode(err))
			r.opts.Logger.Debug("sync.reconcile.walk_skip", "path", relPath, "err", err)
		},
	}, func(e local.Entry) error {
		bumpDone()
		return applyOne(e.RelPath, &e)
	})
	if werr != nil {
		return werr
	}
	rep.Errors += walkErrs

	// 仅云端（cloudIdx 剩余项）。
	for rel := range cloudIdx {
		if err := ctx.Err(); err != nil {
			return err
		}
		bumpDone()
		if err := applyOne(rel, nil); err != nil {
			return err
		}
	}
	// 比对全部完成、开始批量落库：相位进 diff（此后只剩写库与提交）。
	r.progress("diff", doneCount())
	if err := flush(); err != nil {
		return err
	}
	// 状态行落库完成 → 相位进 placeholders（占位创建/任务提交阶段）。
	r.progress("placeholders", doneCount())

	// 内置临时项陈旧行清理（P0 十四轮）：历史版本曾把 *.part 等当普通文件写入
	// sync_state；本轮起不再产生，但旧行需删除，否则 UI 永远残留"待上传"。
	r.purgeBuiltinRows(ctx, root)

	// 提交顺序（P0 十六轮）：按路径深度升序——父目录（mkdir 任务）先于子项，
	// 同深度内 mkdir 优先于 upload，避免"父不存在 → CLOUD_NOT_FOUND"。
	sort.SliceStable(pendings, func(i, j int) bool {
		di, dj := strings.Count(pendings[i].rel, "/"), strings.Count(pendings[j].rel, "/")
		if di != dj {
			return di < dj
		}
		mi := pendings[i].task.Kind == model.TransferMkdir
		mj := pendings[j].task.Kind == model.TransferMkdir
		if mi != mj {
			return mi
		}
		return pendings[i].rel < pendings[j].rel
	})

	// 批量落库完成后统一提交任务（Submit 失败只计数，不回滚状态）。
	for i := range pendings {
		if dry {
			break // 只读预估：任务已计入 TasksSubmitted，不提交
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		p := &pendings[i]
		if r.opts.Transfers == nil {
			continue // dry-run：不提交，行内 queued 标记无副作用（测试口径）
		}
		if err := r.opts.Transfers.Submit(ctx, p.task); err != nil {
			rep.Errors++
			// 失败明细（进度面）：条目级提交失败，dir 取同步盘相对路径
			//（此处无"目录"概念，路径本身即定位信息）。
			rep.noteErrorDir(p.rel, errCode(err))
			r.opts.Logger.Warn("sync.reconcile.submit_failed", "path", p.rel, "err", err)
		}
	}
	if dry {
		return nil // 只读预估：占位创建与任务同口径跳过（不产生本地副作用）
	}

	// 占位创建（T-19）：先目录后文件（文件占位依赖父目录树已就位）。
	// 单条失败只计数不中断（与 walk/submit 同口径）；已存在的目标由实现幂等跳过。
	if r.opts.PlaceholderCreator != nil {
		// 失败聚合（P0 十轮改进 3）：同一根因（如 CfAPI 被系统拒绝）不得每个
		// 文件刷一条 WARN——逐条降到 DEBUG，轮末汇总一条 WARN + 示例路径。
		var phFail int
		var phFirstErr, phFirstPath string
		for _, d := range phDirs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := r.opts.PlaceholderCreator.CreateDirPlaceholder(d.root, d.rel); err != nil {
				rep.PlaceholderFailed++
				phFail++
				if phFirstErr == "" {
					phFirstErr, phFirstPath = err.Error(), d.rel
				}
				r.opts.Logger.Debug("sync.reconcile.ph_dir_failed", "path", d.rel, "err", err.Error())
				continue
			}
			rep.PlaceholdersCreated++
		}
		for _, f := range phFiles {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := r.opts.PlaceholderCreator.CreateFilePlaceholder(f.root, f.rel, f.size, f.mtime); err != nil {
				rep.PlaceholderFailed++
				phFail++
				if phFirstErr == "" {
					phFirstErr, phFirstPath = err.Error(), f.rel
				}
				r.opts.Logger.Debug("sync.reconcile.ph_file_failed", "path", f.rel, "err", err.Error())
				continue
			}
			rep.PlaceholdersCreated++
			// 占位 = 云端内容的本地物化（逐字节一致）：基线即云端版本。
			// 否则用户覆盖占位后无基线可判，会误入 Q11 冲突（应按本地修改上传）。
			if row, gerr := stateStore.Get(ctx, f.root.ID, f.rel); gerr == nil && row != nil {
				row.Base = model.BaseVersion{MtimeLocal: f.mtime, MtimeCloud: f.mtime, Hash: f.hash}
				if uerr := stateStore.Upsert(ctx, row); uerr != nil {
					r.opts.Logger.Warn("sync.reconcile.ph_base_failed", "path", f.rel, "err", uerr.Error())
				}
			}
		}
		if phFail > 0 {
			r.opts.Logger.Warn("sync.reconcile.placeholder_failed_summary",
				"failed", phFail, "created", rep.PlaceholdersCreated,
				"first_path", phFirstPath, "first_err", phFirstErr)
		}
	}
	return nil
}

// pendingTask 是待提交的传输任务。
type pendingTask struct {
	task *model.TransferTask
	rel  string
}

// dirTaskInFlight 判断该目录是否已有在途的建目录任务（避免每轮对账重复入队）。
//
// 目录轮不落 activity 语义的任务类型区分：只要行处于活动态且队列里确有该
// FileKey，就认为在途——与 taskFor 的判活口径完全一致。
func (r *Reconciler) dirTaskInFlight(ctx context.Context, root *model.SyncRoot, rel string,
	existing *model.SyncStateRow) bool {

	if existing == nil || !existing.TransferState.IsActivity() {
		return false
	}
	return r.hasActiveTransfer(ctx, root, rel)
}

// taskFor 按状态生成传输任务（pending_upload / pending_download）。
func (r *Reconciler) taskFor(ctx context.Context, root *model.SyncRoot, rel string, res StateResult,
	existing *model.SyncStateRow, in StateInput, cm *cloudMeta) *model.TransferTask {

	if existing != nil && existing.TransferState.IsActivity() {
		if r.hasActiveTransfer(ctx, root, rel) {
			return nil // 任务确在队列中：不重复入队（与 engine 幂等口径一致）
		}
		// 陈旧活动态自愈（P0 十轮）：行标 queued/running 但队列无任务（典型：
		// 一次提交/执行失败后终态未回写）→ 视为可重提交，否则该文件永远不再传。
	}
	cloudRel := joinCloudPath(root.CloudRelPath, rel)
	var node *model.Node
	if cm != nil && cm.NodeID > 0 {
		node = &model.Node{ID: cm.NodeID}
	}
	switch res.State {
	case model.StatePendingUpload:
		if !root.Direction.AllowsUpload() {
			return nil
		}
		return NewSyncTask(model.TransferUpload, root, rel, cloudRel, node,
			localAbs(root.LocalPath, rel), cloudRel, in.SizeLocal)
	case model.StatePendingDownload:
		if !root.Direction.AllowsDownload() {
			return nil
		}
		return NewSyncTask(model.TransferDownload, root, rel, cloudRel, node,
			cloudRel, localAbs(root.LocalPath, rel), in.SizeCloud)
	}
	return nil
}

// hasActiveTransfer 判断该文件是否有真正活跃的传输任务。
// 提交器未实现 ActiveKeySource（测试 fake）→ 保守 true（旧语义：活动态跳过）。
// 单账号结果缓存 2s：一轮对账成百上千条目只查一次队列。
func (r *Reconciler) hasActiveTransfer(ctx context.Context, root *model.SyncRoot, rel string) bool {
	src, ok := r.opts.Transfers.(ActiveKeySource)
	if !ok {
		return true
	}
	now := r.opts.Now()
	r.actMu.Lock()
	defer r.actMu.Unlock()
	if ent, hit := r.actCache[root.AccountID]; hit && now-ent.atMs < 2000 {
		return ent.keys[root.ID+":"+rel]
	}
	keys, err := src.ActiveFileKeys(ctx, root.AccountID)
	if err != nil || keys == nil {
		return true
	}
	if r.actCache == nil {
		r.actCache = make(map[string]activeKeyEntry, 2)
	}
	r.actCache[root.AccountID] = activeKeyEntry{keys: keys, atMs: now}
	return keys[root.ID+":"+rel]
}

// activeKeyEntry 是单账号活动任务键缓存项。
type activeKeyEntry struct {
	keys map[string]bool
	atMs int64
}

// classify 按状态累加四类差异计数。
func (r *Reconciler) classify(rep *Report, st model.SyncState) {
	switch st {
	case model.StateSynced:
		rep.BothSame++
	case model.StateLocalOnly, model.StatePendingUpload:
		rep.OnlyLocal++
	case model.StateCloudOnly, model.StatePendingDownload:
		rep.OnlyCloud++
	case model.StatePendingDelete:
		rep.PendingDelete++
	case model.StateConflict:
		rep.Conflict++
	}
}

// ---- 增量对账（FR-34 路径 B） ----

// PollOnce 执行一轮增量对账：目录级 mtime 比对——只有 mtime 变化或从未
// 扫描过的目录才发起 List；目录内做 (新增/修改/删除) 元数据 diff。
// 每条差异走 T-13 状态机（与全量对账同一 Compute 口径）。
func (r *Reconciler) PollOnce(ctx context.Context, rootID string) (*Report, error) {
	root, err := r.opts.Store.SyncRoots().Get(ctx, rootID)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreNotFound, err, "同步盘不存在: %s", rootID)
	}
	rep := &Report{errSink: r.noteErr}
	r.beginProgress()
	round := r.opts.Now()
	ex := NewExcludeMatcher(root.ExcludeRules)

	rootNode, err := r.ensureRootNode(ctx, root)
	if err != nil {
		return nil, err
	}

	// BFS（串行：跳过机制使每轮实际 List 数远小于目录总数）。
	queue := []bfsItem{{}}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		it := queue[0]
		queue = queue[1:]

		cloudRel := joinCloudPath(root.CloudRelPath, it.rel)
		var dirNode *model.Node
		if it.rel == "" {
			dirNode = rootNode
		} else {
			n, nerr := r.opts.Store.Nodes().GetByPath(ctx, root.AccountID, cloudRel)
			if nerr != nil {
				if model.CodeOf(nerr) == model.CodeStoreNotFound {
					continue // 目录已不存在
				}
				rep.Errors++
				rep.noteErrorDir(cloudRel, errCode(nerr))
				continue
			}
			dirNode = n
			// 跳过判定：已扫描过 且 目录 mtime 未变 → 整目录跳过。
			if n.DirLoadedAt > 0 && it.dirMtime != 0 &&
				mtimeEqual(n.MtimeCloud, it.dirMtime, r.opts.MtimeToleranceMs) {
				continue
			}
		}

		// 列举 + 逐条 diff。
		seen := make(map[string]struct{}, 64)
		page := model.Page{Limit: model.PageDefaultLimit}
		for {
			res, lerr := r.opts.Lister.List(ctx, model.CloudPath{
				Drive: "", Account: root.AccountID, RelPath: cloudRel,
			}, page)
			if lerr != nil {
				rep.Errors++
				rep.noteErrorDir(cloudRel, errCode(lerr))
				r.opts.Logger.Warn("sync.reconcile.poll_list_failed", "dir", cloudRel, "err", lerr)
				break
			}
			rep.ListRequests++
			for i := range res.Entries {
				e := &res.Entries[i]
				childRel := it.rel + "/" + e.Name
				if it.rel == "" {
					childRel = e.Name
				}
				if local.SkipTrash(childRel) {
					rep.Skipped++
					continue
				}
				if ex != nil && ex.Match(childRel) != "" {
					rep.Skipped++ // 排除规则命中（FR-38）：不进 diff、不入删除检测
					continue
				}
				seen[e.Name] = struct{}{}
				if e.IsDir {
					queue = append(queue, bfsItem{rel: childRel, dirMtime: e.Mtime})
					if err := r.pollDirEntry(ctx, root, childRel, e); err != nil {
						rep.Errors++
						rep.noteErrorDir(childRel, errCode(err))
					}
					continue
				}
				if err := r.pollFileEntry(ctx, root, childRel, e, rep); err != nil {
					rep.Errors++
					rep.noteErrorDir(childRel, errCode(err))
				}
			}
			if !res.HasMore {
				break
			}
			page.Cursor = res.NextCursor
		}

		// 删除检测：DB 子项中不在本次列举里的 → 云端已删。
		if err := r.pollDetectDeletes(ctx, root, dirNode, seen, rep); err != nil {
			rep.Errors++
			rep.noteErrorDir(cloudRel, errCode(err))
		}
		// 标记扫描时刻（下轮跳过判定的 DirLoadedAt 依据）。
		if err := r.opts.Store.Nodes().UpdateChildCount(ctx, dirNode.ID,
			int64(len(seen)), round, "poll"); err != nil {
			rep.Errors++
			rep.noteErrorDir(cloudRel, errCode(err))
		}
	}
	r.progress("done", rep.OnlyCloud+rep.OnlyLocal)
	return rep, nil
}

// pollDirEntry 处理列举到的子目录：确保 nodes 行存在（新目录建行/刷新 mtime）。
func (r *Reconciler) pollDirEntry(ctx context.Context, root *model.SyncRoot,
	rel string, e *model.CloudEntry) error {

	cloudRel := joinCloudPath(root.CloudRelPath, rel)
	n, err := r.opts.Store.Nodes().GetByPath(ctx, root.AccountID, cloudRel)
	if err == nil {
		if n.MtimeCloud == e.Mtime {
			return nil
		}
		n.MtimeCloud = e.Mtime
		n.UpdatedAt = r.opts.Now()
		_, err = r.opts.Store.Nodes().Upsert(ctx, n)
		return err
	}
	if model.CodeOf(err) != model.CodeStoreNotFound {
		return model.Wrap(model.CodeStoreIO, err, "读目录节点失败")
	}
	node := entryToNode(root, e, cloudRel, 0, r.opts.Now())
	_, err = r.opts.Store.Nodes().Upsert(ctx, &node)
	return err
}

// pollFileEntry 处理列举到的文件：新增/修改 → 状态机；无变化 → 跳过。
func (r *Reconciler) pollFileEntry(ctx context.Context, root *model.SyncRoot,
	rel string, e *model.CloudEntry, rep *Report) error {

	cloudRel := joinCloudPath(root.CloudRelPath, rel)
	node, err := r.opts.Store.Nodes().GetByPath(ctx, root.AccountID, cloudRel)
	if err != nil {
		if model.CodeOf(err) != model.CodeStoreNotFound {
			return model.Wrap(model.CodeStoreIO, err, "读文件节点失败")
		}
		node = nil
	} else if node.Size == e.Size && node.MtimeCloud == e.Mtime && node.HashCloud == e.Hash {
		return nil // 无变化快速路径：size/mtime/hash 三元组全等
	}

	// 云端有变（或新文件）→ 刷新 nodes → 状态机。
	if node != nil {
		node.Size = e.Size
		node.SizeKnown = e.SizeKnown
		node.MtimeCloud = e.Mtime
		node.HashCloud = e.Hash
		node.IsTrashed = e.IsTrashed
		node.UpdatedAt = r.opts.Now()
		if _, err := r.opts.Store.Nodes().Upsert(ctx, node); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "刷新文件节点失败")
		}
	} else {
		n := entryToNode(root, e, cloudRel, 0, r.opts.Now())
		id, uerr := r.opts.Store.Nodes().Upsert(ctx, &n)
		if uerr != nil {
			return model.Wrap(model.CodeStoreIO, uerr, "建文件节点失败")
		}
		node = &n
		node.ID = id
	}

	existing, err := r.getStateRow(ctx, root.ID, rel)
	if err != nil {
		return err
	}
	le, leOK := statLocal(root, rel)
	in := AssembleStateInput(existing, root.Direction, root.DeletePolicy,
		leOK, le.Size, le.MtimeMs, "", node)
	res := Compute(in)
	r.classify(rep, res.State)

	if err := r.opts.Store.SyncStates().UpdateState(ctx, root.ID, rel,
		res.State, in.Task, existingError(existing), existingDetail(existing),
		r.opts.Now()); err != nil {
		return err
	}
	if task := r.taskFor(ctx, root, rel, res, existing, in, cloudNodeMeta(node)); task != nil &&
		r.opts.Transfers != nil {
		if err := r.opts.Transfers.Submit(ctx, task); err != nil {
			return model.Wrap(model.CodeSysInternal, err, "提交任务失败: %s", rel)
		}
		rep.TasksSubmitted++
		return r.opts.Store.SyncStates().UpdateState(ctx, root.ID, rel,
			res.State, model.SubQueued, "", "", r.opts.Now())
	}
	return nil
}

// pollDetectDeletes 对比 DB 子项与本次列举：消失者走状态机（删除传播判定）。
func (r *Reconciler) pollDetectDeletes(ctx context.Context, root *model.SyncRoot,
	dirNode *model.Node, seen map[string]struct{}, rep *Report) error {

	q := store.ListQuery{AccountID: root.AccountID, ParentID: &dirNode.ID, Limit: 1000}
	for {
		page, err := r.opts.Store.Nodes().List(ctx, q)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "读子项失败")
		}
		for i := range page.Items {
			n := &page.Items[i]
			if _, ok := seen[n.Name]; ok {
				continue
			}
			rel := trimCloudPrefix(root.CloudRelPath, n.RelPath)
			existing, err := r.getStateRow(ctx, root.ID, rel)
			if err != nil {
				return err
			}
			var cm *cloudMeta
			if n.IsDir {
				m := cloudMeta{NodeID: n.ID, IsDir: true, Size: n.Size, Mtime: n.MtimeCloud}
				cm = &m
			}
			// 云端视角：条目已不在列举里 → CloudExists=false；本地存在性按磁盘实况。
			le, leOK := statLocal(root, rel)
			in := AssembleStateInput(existing, root.Direction, root.DeletePolicy,
				leOK, le.Size, le.MtimeMs, "", cloudMetaToNode(cm))
			// cloudMetaToNode(cm) 对文件返回 nil（cm 为 nil）→ CloudExists=false 正确；
			// 对目录保留 DB 元数据仅供展示（CloudExists 由 Compute 的删除场景解释）。
			if n.IsDir {
				in.CloudExists = false // 删除场景以"列举中不存在"为准
			}
			res := Compute(in)
			r.classify(rep, res.State)
			if err := r.opts.Store.SyncStates().UpdateState(ctx, root.ID, rel,
				res.State, in.Task, existingError(existing), existingDetail(existing),
				r.opts.Now()); err != nil {
				return err
			}
		}
		if !page.HasMore {
			return nil
		}
		q.Cursor = page.NextCursor
	}
}

// ---- 小工具 ----

// getStateRow 读状态行；不存在返回 nil。
func (r *Reconciler) getStateRow(ctx context.Context, rootID, rel string) (*model.SyncStateRow, error) {
	row, err := r.opts.Store.SyncStates().Get(ctx, rootID, rel)
	if err == nil {
		return row, nil
	}
	if model.CodeOf(err) == model.CodeStoreNotFound {
		return nil, nil
	}
	return nil, model.Wrap(model.CodeStoreIO, err, "读状态行失败")
}

// buildStateRow 组装 sync_state 行（批量落库用）。
func buildStateRow(rootID, rel string, isDir bool, res StateResult, transfer model.TransferSubState,
	existing *model.SyncStateRow, mtimeLocal int64, now int64) *model.SyncStateRow {

	row := &model.SyncStateRow{
		SyncRootID:    rootID,
		RelPath:       rel,
		IsDir:         isDir,
		SyncState:     res.State,
		TransferState: transfer,
		MtimeLocal:    mtimeLocal,
		UpdatedAt:     now,
	}
	if existing != nil {
		row.Base = existing.Base
		row.CacheState = existing.CacheState
		row.CachedBytes = existing.CachedBytes
		row.VersionSeq = existing.VersionSeq
		row.ConflictGroup = existing.ConflictGroup
		row.ConflictCount24h = existing.ConflictCount24h
		row.RetryCount = existing.RetryCount
	} else {
		row.CacheState = model.CacheUncached
	}
	return row
}

// cloudMetaToNode 把比对元数据还原为 StateInput 所需的最小 Node 视图。
func cloudMetaToNode(cm *cloudMeta) *model.Node {
	if cm == nil {
		return nil
	}
	return &model.Node{ID: cm.NodeID, IsDir: cm.IsDir, Size: cm.Size,
		SizeKnown: true, MtimeCloud: cm.Mtime, HashCloud: cm.Hash}
}

// cloudNodeMeta 反向打包（poll 路径任务构造用）。
func cloudNodeMeta(n *model.Node) *cloudMeta {
	if n == nil {
		return nil
	}
	return &cloudMeta{NodeID: n.ID, IsDir: n.IsDir, Size: n.Size, Mtime: n.MtimeCloud, Hash: n.HashCloud}
}

// trimCloudPrefix 把账号级云端路径还原为同步盘相对路径。
func trimCloudPrefix(prefix, cloudRel string) string {
	if prefix == "" || prefix == "/" {
		return cloudRel
	}
	return strings.TrimPrefix(cloudRel, prefix+"/")
}

// mtimeEqual 按 mtime 容差比较（SDD §9.4）。
func mtimeEqual(a, b, tolMs int64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= tolMs
}

// statLocal 取本地条目元数据；不存在返回 ok=false。
func statLocal(root *model.SyncRoot, rel string) (local.Entry, bool) {
	st, err := os.Stat(localAbs(root.LocalPath, rel))
	if err != nil {
		return local.Entry{}, false
	}
	return local.Entry{IsDir: st.IsDir(), Size: st.Size(),
		MtimeMs: st.ModTime().UnixMilli()}, true
}

// existingError/Detail 取旧行的错误面（保持 failed 语义不丢）。
func existingError(existing *model.SyncStateRow) string {
	if existing == nil {
		return ""
	}
	return existing.ErrorCode
}

func existingDetail(existing *model.SyncStateRow) string {
	if existing == nil {
		return ""
	}
	return existing.ErrorDetail
}

// conflictContentEqual 判定"双端内容是否等价"（冲突自愈用，P0 十四轮）。
//
// 云端 hash 存在时按串长选算法（32=md5/40=sha1/64=sha256）流式计算本地比对；
// 云端无 hash（部分驱动 List 不返回摘要）时退化为"尺寸相同即等价"并打 WARN
// 供审计——仅作用于 size 已相等的冲突，且实际场景绝大多数是"下载后本地 mtime
// 变化、内容一致"。
func (r *Reconciler) conflictContentEqual(_ context.Context, root *model.SyncRoot,
	rel string, cm *cloudMeta) bool {

	want := strings.ToLower(strings.TrimSpace(cm.Hash))
	if want == "" {
		r.opts.Logger.Warn("sync.conflict.heal_size_only", "path", rel,
			"size", cm.Size, "msg", "云端无 hash，按尺寸判等价")
		return true
	}
	var h hash.Hash
	switch len(want) {
	case 32:
		h = md5.New()
	case 40:
		h = sha1.New()
	case 64:
		h = sha256.New()
	default:
		r.opts.Logger.Warn("sync.conflict.heal_size_only", "path", rel,
			"hash_len", len(want), "msg", "云端 hash 算法未知，按尺寸判等价")
		return true
	}
	f, err := os.Open(localAbs(root.LocalPath, rel))
	if err != nil {
		return false // 读不到本地内容 → 保守按冲突处理
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got == want {
		return true
	}
	r.opts.Logger.Info("sync.conflict.content_differs", "path", rel, "local", got, "cloud", want)
	return false
}

// purgeBuiltinRows 删除内置临时项（*.part/*.tmp/~$*/.cloudsync-trash）的历史状态行。
// 单次对账一遍全表扫描；失败只告警（下轮重试）。
func (r *Reconciler) purgeBuiltinRows(ctx context.Context, root *model.SyncRoot) {
	rows, _, err := r.opts.Store.SyncStates().ListPage(ctx, root.ID, "", "", 1000)
	if err != nil {
		return
	}
	for i := range rows {
		if !IsBuiltinTempRel(rows[i].RelPath) {
			continue
		}
		if derr := r.opts.Store.SyncStates().Delete(ctx, root.ID, rows[i].RelPath); derr != nil {
			r.opts.Logger.Warn("sync.reconcile.purge_builtin_failed",
				"path", rows[i].RelPath, "err", derr.Error())
		}
	}
}
