// SPDX-License-Identifier: AGPL-3.0-or-later
// guard.go —— 后台 goroutine 的 panic 兜底（公共版，P1 十八轮）。
//
// 背景（Go 运行时语义）：任一 goroutine panic 且无人 recover = **整个进程退出**。
// 本客户端是常驻桌面进程（cloudsync.exe），USN 解析、云端响应解码这些最容易
// 炸的地方都在后台循环里；它们一炸，用户看到的是"客户端莫名消失"，日志里
// 没有任何线索。本函数把这类崩溃降级为"一条带栈的 ERROR 日志 + 该循环自身
// 退出"，进程与其他功能存活。
//
// 与其它兜底的分工：
//   - 后台 goroutine：本函数（Guard），panic 记录后**吞掉**，不重抛；
//   - HTTP 请求：api.recoverMiddleware（HTTP 语义：返回 500 而非杀进程）；
//   - sqlite 单写者：**刻意不接**（见 internal/store/sqlite/writer.go 的注释）——
//     唯一写者死亡等于整个 DB 不可用，安全失败形态是"显式崩溃"而非静默丢写。
//
// 日志键名：`app.goroutine_panic`（P1 十七轮时叫 `service.goroutine_panic`；
// 提到公共包后不再属于 service，键名必须跟着走）。运维按后缀
// `goroutine_panic` grep 仍能命中。字段 `goroutine`/`panic`/`stack` 保持不变。
package logx

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// guardStackLimit 是写入日志的栈长度上限（2KB）。
//
// 截断是刻意的：完整栈可达数十 KB，桌面客户端的日志文件要能长期留存；
// 2KB 足够看清"哪个循环、哪一行"。
const guardStackLimit = 2048

// Guard 执行后台 goroutine 的主体 fn，并兜住任何 panic。
//
// 用法（必须跟在 go 关键字后，别在调用方自己 defer）：
//
//	go logx.Guard("watch_manager", logger, func() { mgr.Start(ctx) })
//
// logger 为 nil 时回落 slog.Default()（生产上 logx 装配的日志器即全局默认）。
// 无返回值：panic **不会被重新抛出**——重抛等于进程退出，正是本函数要防的事。
//
// name 是 goroutine 的可读标识（稳定、可 grep，如 "usn_reader" / "scheduler"），
// 排障时用它定位"是哪条循环倒了"。
func Guard(name string, logger *slog.Logger, fn func()) {
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("app.goroutine_panic",
			"goroutine", name,
			"panic", fmt.Sprint(rec),
			"stack", guardStack())
	}()
	fn()
}

// guardStack 取当前 goroutine 栈并截断到 guardStackLimit。
//
// 必须在 recover() 之后**同一条 defer 调用链内**调用，否则栈已展开。
func guardStack() string {
	stack := debug.Stack()
	if len(stack) > guardStackLimit {
		return string(stack[:guardStackLimit])
	}
	return string(stack)
}
