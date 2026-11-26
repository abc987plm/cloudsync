// SPDX-License-Identifier: AGPL-3.0-or-later
// guard.go —— 后台 goroutine 的 panic 兜底（P1 十七轮）。
//
// 背景：`go func(){ ... }()` 里未捕获的 panic 会**终止整个进程**（Go 运行时
// 语义：任一 goroutine panic 且无人 recover = 进程退出）。客户端是常驻桌面
// 进程，后台循环（探测循环/事件循环）里一个 nil 解引用就会让用户看到"客户端
// 莫名消失"，且没有任何日志线索。
//
// 因此所有**长期运行**的后台 goroutine 必须经 guardGoroutine 启动：
// panic 被记录成 ERROR（带 goroutine 名、panic 值、栈前 2KB）后**吞掉**——
// 该循环自身退出（可由下一条命令/下一轮启动重新拉起），但进程与其他功能
// 存活。请求路径的 panic 由 api.recoverMiddleware 兜（HTTP 语义），二者互补。
package service

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// goroutinePanicStackLimit 是写入日志的栈长度上限（2KB）。
//
// 截断是刻意的：完整栈可达数十 KB，桌面客户端的日志文件要能长期留存；
// 2KB 足够看清"哪个循环、哪一行"。
const goroutinePanicStackLimit = 2048

// guardGoroutine 执行后台 goroutine 的主体 fn，并兜住任何 panic。
//
// 用法（必须跟在 go 关键字后，别在调用方自己 defer）：
//
//	go guardGoroutine("probe_loop", logger, func() { loop.Run(ctx) })
//
// logger 为 nil 时用 slog.Default()。返回值无（panic 不会被重新抛出：
// 重新抛出等于进程退出，正是本函数要防的事）。
func guardGoroutine(name string, logger *slog.Logger, fn func()) {
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("service.goroutine_panic",
			"goroutine", name,
			"panic", fmt.Sprint(rec),
			"stack", panicStack())
	}()
	fn()
}

// panicStack 取当前 goroutine 栈并截断到 goroutinePanicStackLimit。
//
// 必须在 recover() 之后**同一条 defer 调用链内**调用，否则栈已展开。
func panicStack() string {
	stack := debug.Stack()
	if len(stack) > goroutinePanicStackLimit {
		return string(stack[:goroutinePanicStackLimit])
	}
	return string(stack)
}
