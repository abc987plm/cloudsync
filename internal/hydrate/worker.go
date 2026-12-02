// SPDX-License-Identifier: AGPL-3.0-or-later
// worker.go —— 回源 worker 池（M3 T-20）。
//
// 两个硬约束：
//  1. HTTP 请求 ctx 取消不能中断后台落盘（用 context.WithoutCancel 的服务级 ctx）；
//  2. 每个 worker 外层必须 logx.Guard——回源在常驻 goroutine 里跑，panic 不能带走进程。
package hydrate

import (
	"context"
	"log/slog"
	"time"

	"github.com/cloudsync/drive/internal/logx"
)

// workerPool 是有界并发池；nil 接收者表示不启用（测试直接同步调用）。
type workerPool struct {
	sem     chan struct{}
	log     *slog.Logger
	nowFn   func() int64
	timeout time.Duration
}

// newWorkerPool 构造池；n<=0 用 4，timeout<=0 用 15s。
func newWorkerPool(n int, log *slog.Logger, nowFn func() int64) *workerPool {
	if n <= 0 {
		n = 4
	}
	return &workerPool{
		sem: make(chan struct{}, n), log: log, nowFn: nowFn, timeout: 15 * time.Second,
	}
}

// Go 在池内启动一个受 guard 保护的后台任务，继承服务级 ctx 并施加超时。
func (p *workerPool) Go(parent context.Context, name string, fn func(context.Context)) {
	if p == nil {
		fn(parent)
		return
	}
	go logx.Guard(name, p.log, func() {
		select {
		case p.sem <- struct{}{}:
			defer func() { <-p.sem }()
		case <-parent.Done():
			return
		}
		ctx := context.WithoutCancel(parent)
		if p.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, p.timeout)
			defer cancel()
		}
		fn(ctx)
	})
}

// now 返回 Unix 毫秒（注入优先）。
func (p *workerPool) now() int64 {
	if p != nil && p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now().UnixMilli()
}
