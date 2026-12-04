// SPDX-License-Identifier: AGPL-3.0-or-later
// verifyjob.go —— FR-47 缓存完整性校验作业的持久化行（migration v9 verify_jobs 表）。
//
// 为什么需要它（M5「落表 + 断点续传」）：校验作业此前只有进程内状态，进程一重启
// 作业就消失、GET 404、进度清零。落表后作业进度成为**唯一事实源**，重启可查、
// 可从 cursor 续传，而不是把整库重扫一遍。
//
// 时间口径统一 Unix 毫秒，0 = 未知/未结束（禁止秒）。
package model

// VerifyJob 是 verify_jobs 表的行结构。
//
// 字段与表列一一对应；Cursor 是键集分页游标（上一页最大 cache_entries.id），
// 是断点续传所需的全部进度状态——checked/inconsistent 只是展示计数，
// 真正的续传位置只看 Cursor。
type VerifyJob struct {
	JobID        string
	Mode         string
	Phase        string
	Cursor       int64 // 键集分页游标：已处理页的最大 id
	Checked      int64 // 已核对条数（含不一致的）
	Inconsistent int64 // 其中判定为损坏的条数
	Total        int64 // 首轮 COUNT 得到的待校验总数（0 = 尚未取到）
	StartedAt    int64 // Unix 毫秒
	FinishedAt   int64 // Unix 毫秒（0 = 未结束）
}
