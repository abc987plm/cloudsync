// SPDX-License-Identifier: AGPL-3.0-or-later
// sse_conns.go —— SSE 活跃连接登记（SDD §12.3「并发与资源」）。
//
// 契约原文：「最多 4 个 SSE 连接（超出的旧连接被关闭）」。口径是**新优先**：
// 用户新开一个页签/刷新页面时一定能连上，被牺牲的是最旧的那个连接。
// 反过来"拒绝第 5 个连接"会让刷新后的事件流静默失效（旧连接还挂在某个
// 后台页签里，用户眼前这个反而拿不到推送）——所以这里永远是关旧留新。
//
// 关闭手段是 context.WithCancel 而不是 CloseNotifier：handler 主循环 select
// 这个派生 ctx，收到取消立刻走 defer 收尾（注销登记 + 注销订阅）。
package api

import "context"

// sseMaxConns 是最多同时存活的 SSE 连接数（SDD §12.3）。
const sseMaxConns = 4

// sseConn 是一条已登记的 SSE 连接。
type sseConn struct {
	// id 是登记序号（单调递增，仅用于精确摘除）。
	id int64
	// cancel 取消该连接 handler 的派生 ctx（挤掉旧连接时调用）。
	cancel context.CancelFunc
}

// registerSSEConn 登记一条新连接，返回其登记 ID。
//
// 已满 sseMaxConns 时把**最旧**的一条挤出登记并取消它；**新连接照常登记**。
// 取消动作放在锁外执行：cancel 会唤醒另一个 goroutine（其收尾路径要抢同一把锁），
// 持锁调用外部函数是典型的自锁陷阱。
func (s *Server) registerSSEConn(cancel context.CancelFunc) (id int64) {
	var evicted context.CancelFunc
	s.sseConnMu.Lock()
	s.sseConnNext++
	id = s.sseConnNext
	if len(s.sseConns) >= sseMaxConns {
		evicted = s.sseConns[0].cancel
		s.sseConns = s.sseConns[1:]
	}
	s.sseConns = append(s.sseConns, &sseConn{id: id, cancel: cancel})
	s.sseConnMu.Unlock()

	if evicted != nil {
		evicted()
	}
	return id
}

// unregisterSSEConn 按 id 摘下一条连接（重复调用安全）。
//
// 必须按 id 查找而不是"删尾部"：被挤掉的旧连接是**异步**退出的——
// 它可能比后登记的新连接晚收尾，尾部元素未必就是它。按 id 摘除才能保证
// 不误删别人的登记（误删会让连接数上限提前失效）。
func (s *Server) unregisterSSEConn(id int64) {
	s.sseConnMu.Lock()
	for i, c := range s.sseConns {
		if c.id == id {
			s.sseConns = append(s.sseConns[:i], s.sseConns[i+1:]...)
			break
		}
	}
	s.sseConnMu.Unlock()
}

// sseConnCount 返回当前登记数（诊断/单测用）。
func (s *Server) sseConnCount() int {
	s.sseConnMu.Lock()
	defer s.sseConnMu.Unlock()
	return len(s.sseConns)
}
