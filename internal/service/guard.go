// SPDX-License-Identifier: AGPL-3.0-or-later
// guard.go —— 后台 goroutine 的 panic 兜底（service 侧薄封装）。
//
// 背景：`go func(){ ... }()` 里未捕获的 panic 会**终止整个进程**（Go 运行时
// 语义：任一 goroutine panic 且无人 recover = 进程退出）。客户端是常驻桌面
// 进程，后台循环（探测循环/事件循环/USN 读取/传输 worker）里一个 nil 解引用
// 就会让用户看到"客户端莫名消失"，且没有任何日志线索。
//
// 实现已提到公共包 internal/logx（P1 十八轮）：panic 兜底不再只服务 service
// 包，api/sync/cache/transport/authprobe/winfs.rdcw 都要用，放在 service 里会
// 逼着别人 import service（层次倒挂）。
//
// 本文件只保留**函数名与签名**的兼容封装，理由：
//   - probe.go / events.go 两个既有调用点不用动；
//   - service 包内的读者仍能在本包看到"后台 goroutine 必须兜 panic"的约定。
//
// 日志键名随实现迁到 `app.goroutine_panic`（原 `service.goroutine_panic`）：
// 实现已不属于 service 包，键名必须跟着走；运维按后缀 `goroutine_panic`
// grep 仍能命中。不要在这里复制一份兜底逻辑——两份实现各自演化，迟早一份
// 漏掉栈截断。请求路径的 panic 由 api.recoverMiddleware 兜（HTTP 语义），
// 与后台 goroutine 的兜底互补。
package service

import (
	"log/slog"

	"github.com/cloudsync/drive/internal/logx"
)

// guardGoroutine 执行后台 goroutine 的主体 fn，并兜住任何 panic。
//
// 用法（必须跟在 go 关键字后，别在调用方自己 defer）：
//
//	go guardGoroutine("probe_loop", logger, func() { loop.Run(ctx) })
//
// 语义见 logx.Guard：panic 记 ERROR（goroutine 名 + panic 值 + 栈前 2KB）后
// 被吞掉，该循环自身退出，进程与其他功能存活。logger 为 nil 回落默认日志器。
// 无返回值（panic 不重抛：重抛等于进程退出，正是本函数要防的事）。
func guardGoroutine(name string, logger *slog.Logger, fn func()) {
	logx.Guard(name, logger, fn)
}
