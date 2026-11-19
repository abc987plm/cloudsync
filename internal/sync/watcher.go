// watcher.go：USN 增量消费循环 + journal 溢出自愈（T-14 验收⑤，SDD §4.2.6）。
//
// 职责：驱动 T-11 的 usn.Reader 游标循环 → 喂 T-12 的 Intake；
// 当游标失效（journal 被环形覆盖/人为删除 → JournalEntryDeletedError）时：
//
//	① 暂停增量消费（本轮 ReadBatch 停止，事件不丢——丢了也找不回）；
//	② 触发一次全量对账（Reconcile 回调，恢复期间的元数据真相）；
//	③ 重新拉起 journal（NOT_ACTIVE 时按 SDD 默认参数 CreateJournal），
//	   游标重置为新一轮 NextUsn；
//	④ 恢复增量消费。
//
// "唯一正确的兜底是全量 stat 对账"（SDD §4.2.6 原文）——本类型是对账与
// 增量管线的接线点，T-11 的 JournalEntryDeletedError 在此被消费。
package sync

import (
	"context"
	"errors"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/cloudsync/drive/internal/winapi"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// RecordSource 是 USN 卷读取能力（*usn.Reader 满足；测试注入 fake，P0 十一轮）。
type RecordSource interface {
	// Ensure 确保 journal 就绪并返回其状态（JournalID/NextUsn）。
	Ensure() (winapi.JournalInfo, error)
	// ReadBatch 读取游标之后的一批记录。
	ReadBatch(startUsn int64) (usn.Batch, error)
}

// WatcherOptions 是消费循环的构造参数。
type WatcherOptions struct {
	// Reader 是 USN 游标读取器（必填）。
	Reader RecordSource
	// Intake 是 T-12 管线入口（Feed 原始记录）；可为 nil（仅测试溢出路径）。
	Intake *Intake
	// Reconcile 是全量对账触发回调（必填；生产 = Reconciler.Run(ctx, rootID, ModeFull)）。
	Reconcile func(ctx context.Context) error
	// OnCursor 游标持久化回调（可 nil；生产 = SyncRootStore.UpdateUSNCursor）。
	OnCursor func(usn int64) error
	// IdleSleep 是空批轮询间隔；0 = 200ms。
	IdleSleep time.Duration
	// ErrorBackoff 是非溢出错误的退避；0 = 1s。
	ErrorBackoff time.Duration
	// Logger 可注入日志；nil 用 slog.Default()。
	Logger *slog.Logger
}

// Watcher 是 USN 消费循环（含 journal 溢出自愈）。
type Watcher struct {
	opts WatcherOptions

	mu         stdsync.Mutex
	paused     bool  // 增量消费暂停中（溢出自愈期间）
	reconciles int64 // 溢出触发的全量对账次数
	cursor     int64 // 当前游标
	records    int64 // 已消费记录数
	errRetries int   // 连续非溢出错误计数（有界退避）
}

// NewWatcher 构造消费循环。
func NewWatcher(opts WatcherOptions) (*Watcher, error) {
	if opts.Reader == nil {
		return nil, errors.New("sync: Watcher 需要 Reader")
	}
	if opts.Reconcile == nil {
		return nil, errors.New("sync: Watcher 需要 Reconcile 回调")
	}
	if opts.IdleSleep <= 0 {
		opts.IdleSleep = 200 * time.Millisecond
	}
	if opts.ErrorBackoff <= 0 {
		opts.ErrorBackoff = time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Watcher{opts: opts}, nil
}

// Paused 返回增量消费是否暂停中（观测/测试断言）。
func (w *Watcher) Paused() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.paused
}

// Stats 返回计数快照。
func (w *Watcher) Stats() map[string]int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return map[string]int64{
		"overflow_reconciles": w.reconciles,
		"records_consumed":    w.records,
	}
}

// Run 启动消费循环，阻塞直到 ctx 取消或发生不可恢复错误。
//
// journal 溢出不是错误而是自愈流程：暂停 → 全量对账 → 重建游标 → 恢复。
func (w *Watcher) Run(ctx context.Context) error {
	// 初始游标：journal 就绪（NOT_ACTIVE 时创建），游标从 NextUsn 起步
	// （启动前的历史变更由首次对账兜底，不重放）。
	if err := w.recoverJournal(ctx); err != nil {
		return err
	}

	idle := w.opts.IdleSleep
	for {
		if err := ctx.Err(); err != nil {
			return nil // 正常退出（取消不算错误）
		}

		// 暂停中：不消费（全量对账期间 USN 事件没有意义，全部会被对账覆盖）。
		if w.Paused() {
			sleep(ctx, idle)
			continue
		}

		batch, err := w.opts.Reader.ReadBatch(w.cursor)
		if err != nil {
			if errors.Is(err, usn.ErrJournalEntryDeleted) {
				// ---- 溢出自愈（验收⑤的核心路径）----
				if err := w.handleOverflow(ctx); err != nil {
					return err
				}
				continue
			}
			// 其它错误：有界退避重试（1784 缓冲抖动等瞬时故障）。
			w.mu.Lock()
			w.errRetries++
			retries := w.errRetries
			w.mu.Unlock()
			if retries > 10 {
				return err
			}
			w.opts.Logger.Warn("sync.watcher.read_failed", "err", err, "retries", retries)
			sleep(ctx, w.opts.ErrorBackoff)
			continue
		}
		w.mu.Lock()
		w.errRetries = 0
		w.mu.Unlock()

		if len(batch.Records) > 0 {
			w.mu.Lock()
			first := w.records == 0
			w.mu.Unlock()
			if first {
				// 一次性诊断（P0 十一轮）：证明 USN 读取真的在工作。
				w.opts.Logger.Info("sync.watcher.first_batch",
					"records", len(batch.Records), "cursor", w.cursor, "next", batch.NextUsn)
			}
			if w.opts.Intake != nil {
				if err := w.opts.Intake.Feed(batch.Records); err != nil {
					w.opts.Logger.Warn("sync.watcher.feed_failed", "err", err)
				}
			}
			w.mu.Lock()
			w.records += int64(len(batch.Records))
			w.cursor = batch.NextUsn
			cur := w.cursor
			w.mu.Unlock()
			if w.opts.OnCursor != nil {
				if err := w.opts.OnCursor(cur); err != nil {
					w.opts.Logger.Warn("sync.watcher.cursor_persist_failed", "err", err)
				}
			}
			continue
		}
		sleep(ctx, idle)
	}
}

// handleOverflow 溢出自愈：暂停 → 全量对账 → 重建 journal/游标 → 恢复。
func (w *Watcher) handleOverflow(ctx context.Context) error {
	w.mu.Lock()
	w.paused = true
	w.reconciles++
	n := w.reconciles
	w.mu.Unlock()
	w.opts.Logger.Warn("sync.watcher.journal_overflow",
		"msg", "USN journal 游标失效，暂停增量消费，触发全量对账", "round", n)

	// ② 全量对账（失败不恢复消费——此时游标已失效，继续消费只会更乱；
	// 返回错误让上层告警重启）。
	if err := w.opts.Reconcile(ctx); err != nil {
		w.opts.Logger.Error("sync.watcher.overflow_reconcile_failed", "err", err)
		return err
	}

	// ③ 重建 journal 游标。
	if err := w.recoverJournal(ctx); err != nil {
		return err
	}

	// ④ 恢复增量消费。
	w.mu.Lock()
	w.paused = false
	w.mu.Unlock()
	w.opts.Logger.Info("sync.watcher.recovered", "round", n)
	return nil
}

// recoverJournal 确保 journal 可用并把游标重置为 NextUsn。
//
// 稳定化语义：FSCTL_DELETE_USN_JOURNAL 的删除是**异步**的——溢出自愈时
// 旧 journal 可能仍短暂存活。因此连续两次 Ensure（间隔 500ms）返回同一
// JournalID 才视为恢复：自然溢出（同一 journal、游标被覆盖）首轮即稳定；
// 真删场景在删除完成 + 新 journal 建立后稳定。
func (w *Watcher) recoverJournal(ctx context.Context) error {
	var lastID uint64
	var lastOK bool
	for attempt := 0; attempt < 120; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := w.opts.Reader.Ensure()
		if err == nil && lastOK && info.JournalID == lastID {
			w.mu.Lock()
			w.cursor = info.NextUsn
			w.mu.Unlock()
			if w.opts.OnCursor != nil {
				return w.opts.OnCursor(info.NextUsn)
			}
			return nil
		}
		if err == nil {
			lastOK, lastID = true, info.JournalID
		} else {
			lastOK = false
			w.opts.Logger.Debug("sync.watcher.ensure_retry", "attempt", attempt, "err", err)
		}
		sleep(ctx, 500*time.Millisecond)
	}
	return errors.New("sync: journal 在稳定窗口内未收敛")
}

// sleep ctx 感知的休眠。
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
