package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// errWriterClosed 表示写队列已关闭（进程正在退出）。
var errWriterClosed = model.E(model.CodeStoreUnavailable, "索引写队列已关闭")

// writeReq 是一个待执行的写请求。
type writeReq struct {
	// fn 在事务内执行；返回错误则该请求回滚（同批其他请求不受影响）。
	fn func(ctx context.Context, tx *sql.Tx) error
	// done 回传执行结果（容量 1，防止调用方 ctx 取消后写者阻塞）。
	done chan error
}

// writer 是唯一写者：串行执行所有写事务，并把短时间内的多个请求攒成一批。
//
// 攒批的收益（NFR-1B ≤200 IOPS）：解压 1 万小文件时，逐条写会产生 1 万次事务；
// 攒批后每 500 条一次事务，事务数降到 20 次。
type writer struct {
	db  *sql.DB
	log *slog.Logger
	// baseCtx 是写者的生命周期 ctx（不随单个请求取消，避免一个调用方超时毁掉整批）。
	baseCtx context.Context
	ch      chan *writeReq
	quit    chan struct{}
	done    chan struct{}
	once    sync.Once
}

// newWriter 启动写者 goroutine。
func newWriter(db *sql.DB, log *slog.Logger) *writer {
	return startWriter(context.Background(), db, log)
}

// startWriter 用给定生命周期 ctx 启动写者（便于测试控制）。
func startWriter(baseCtx context.Context, db *sql.DB, log *slog.Logger) *writer {
	w := &writer{
		db:      db,
		log:     log,
		baseCtx: baseCtx,
		ch:      make(chan *writeReq, writeQueueSize),
		quit:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	// 【刻意不接 logx.Guard（P1 十八轮，勿"顺手统一"）】
	// 本 loop 是**唯一的库写者**：所有 INSERT/UPDATE/DELETE 都经 ch 串行提交。
	// 若在这里 recover 掉 panic，后果是：写者 goroutine 死亡但进程存活 →
	// ch 里的请求永远等不到 done（每个写入方都在 select 里被 ctx 超时兜成
	// "结果未知"）、后续写入全部堆积，DB 事实上不可用而**没有任何崩溃信号**，
	// 上层把"数据库已死"当成"业务暂时忙"，迟早演成静默数据丢失。
	// 安全失败形态是相反的：panic 即进程退出（故障显式暴露 + 崩溃日志/转储），
	// 由常驻进程的看护方重启恢复。因此这里保持裸 `go w.loop()`。
	go w.loop()
	return w
}

// do 提交一个写请求并等待结果。
func (w *writer) do(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	req := &writeReq{fn: fn, done: make(chan error, 1)}
	select {
	case w.ch <- req:
	case <-w.quit:
		return errWriterClosed
	case <-ctx.Done():
		return model.Wrap(model.CodeStoreBusy, ctx.Err(), "写请求入队被取消")
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		// 请求可能已经在执行；不能假设它没生效，因此返回"结果未知"的可重试错误。
		return model.Wrap(model.CodeStoreBusy, ctx.Err(), "等待写结果超时（请求可能已提交）")
	}
}

// Close 停止写者：排干队列后返回。
func (w *writer) Close() error {
	w.once.Do(func() { close(w.quit) })
	<-w.done
	return nil
}

// loop 是写者主循环。
func (w *writer) loop() {
	defer close(w.done)
	for {
		select {
		case <-w.quit:
			w.drain()
			return
		case first := <-w.ch:
			batch := w.collect(first)
			w.runBatch(batch)
		}
	}
}

// collect 从 first 开始收拢一批请求。
//
// 攒批的收益来自**并发提交**：请求背靠背到达时，批次持续增长到 writeBatchMax
// 或到达 writeFlushInterval 总窗口。对**串行调用方**（队列里只有当前这一笔），
// 若仍等满 200ms 总窗口，每次独立写事务就固定延迟 200ms——对账逐目录写摘要是
// 1.2 万次独立写，正好是 40 分钟（T-14 heavy 实测踩坑）。因此引入空闲即刷：
// writeIdleFlush 内等不到新请求就立刻提交本批，串行写延迟从 200ms 降到 ~10ms，
// 而并发突发下批次仍能攒满（新请求不断重置空闲窗口），NFR-1B 的批合并不受影响。
func (w *writer) collect(first *writeReq) []*writeReq {
	batch := make([]*writeReq, 0, writeBatchMax)
	batch = append(batch, first)
	deadline := time.Now().Add(writeFlushInterval)
	for len(batch) < writeBatchMax {
		wait := writeIdleFlush
		if d := time.Until(deadline); d < wait {
			wait = d
		}
		if wait <= 0 {
			return batch
		}
		timer := time.NewTimer(wait)
		select {
		case r := <-w.ch:
			timer.Stop()
			batch = append(batch, r)
		case <-timer.C:
			return batch
		case <-w.quit:
			timer.Stop()
			return batch
		}
	}
	return batch
}

// drain 把队列里剩余请求全部以 errWriterClosed 结束，避免调用方永久阻塞。
func (w *writer) drain() {
	for {
		select {
		case r := <-w.ch:
			r.done <- errWriterClosed
		default:
			return
		}
	}
}

// runBatch 在一个事务内执行一批请求。
//
// 每个请求外面套一层 SAVEPOINT：这样"某一条写失败"只回滚它自己，
// 不会把同批 499 条无关的写一起打回（否则一次脏数据会放大成一次同步事故）。
func (w *writer) runBatch(batch []*writeReq) {
	if len(batch) == 0 {
		return
	}
	errs := make([]error, len(batch))
	tx, err := w.db.BeginTx(w.baseCtx, nil)
	if err != nil {
		w.failAll(batch, model.Wrap(model.CodeStoreBusy, err, "开启写事务失败"))
		return
	}
	for i, r := range batch {
		sp := fmt.Sprintf("csd_sp_%d", i)
		if _, spErr := tx.ExecContext(w.baseCtx, "SAVEPOINT "+sp); spErr != nil {
			errs[i] = model.Wrap(model.CodeStoreIO, spErr, "创建保存点失败")
			continue
		}
		if runErr := invokeSafely(w.baseCtx, r.fn, tx); runErr != nil {
			if _, rbErr := tx.ExecContext(w.baseCtx, "ROLLBACK TO "+sp); rbErr != nil {
				// 回滚失败说明事务已不可用，立刻中止整批。
				_ = tx.Rollback()
				w.failAll(batch, model.Wrap(model.CodeStoreIO, rbErr, "保存点回滚失败"))
				return
			}
			_, _ = tx.ExecContext(w.baseCtx, "RELEASE "+sp)
			errs[i] = runErr
			continue
		}
		if _, relErr := tx.ExecContext(w.baseCtx, "RELEASE "+sp); relErr != nil {
			errs[i] = model.Wrap(model.CodeStoreIO, relErr, "释放保存点失败")
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		w.failAll(batch, model.Wrap(model.CodeStoreIO, commitErr, "提交写事务失败"))
		return
	}
	for i, r := range batch {
		r.done <- errs[i]
	}
}

// invokeSafely 执行请求函数并兜住 panic（写者 goroutine 绝不能被业务代码搞崩）。
func invokeSafely(ctx context.Context, fn func(context.Context, *sql.Tx) error, tx *sql.Tx) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = model.E(model.CodeSysInternal, "写请求 panic: %v", rec)
		}
	}()
	return fn(ctx, tx)
}

// failAll 把同一批请求全部以 err 结束。
func (w *writer) failAll(batch []*writeReq, err error) {
	for _, r := range batch {
		r.done <- err
	}
}

// isBusy 判断错误是否为 SQLITE_BUSY（单测与重试用）。
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "SQLITE_BUSY")
}
