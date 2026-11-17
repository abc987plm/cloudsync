// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载 alist 日志治理（loghook）。
//
// alist 驱动与公共库（pkg/*）通过 logrus 标准输出打点，Info/Debug 量级
// 在同步场景下会刷爆日志（每个文件 2~3 条 Debug）。宿主进程的日志预算
// 由本项目自己的 logger 管理，因此：
//   - 默认把 logrus 标准日志级别钳制到 Error（alist 的 Warn 起才透出）；
//   - 上层需要排障时可以放宽（InstallLogHook 返回恢复函数）；
//   - 不注册自定义 Hook / 不替换输出目标 —— 最小侵入，避免与宿主
//     日志管道的双写竞争。
package alistadapter

import (
	log "github.com/sirupsen/logrus"
)

// InstallLogHook 钳制 logrus 标准日志级别，返回恢复函数。
//
// level 传 log.ErrorLevel（默认建议）或 log.WarnLevel（排障）。
// 幂等性说明：logrus 全局级别是进程级状态，本函数是"最后的调用者获胜"；
// 恢复函数恢复的是调用前的级别。
func InstallLogHook(level log.Level) (restore func()) {
	prev := log.GetLevel()
	log.SetLevel(level)
	return func() { log.SetLevel(prev) }
}
