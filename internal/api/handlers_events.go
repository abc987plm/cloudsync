// handlers_events.go：传输事件的 SSE 实时推送（任务 3）。
//
// 协议形态：
//
//	GET /api/v1/events
//	Content-Type: text/event-stream
//	data: {"kind":"progress","taskId":"...","bytes":1024,"total":4096}
//	（每 15s 一行 ": ping" 心跳，防中间层断开空闲连接）
//
// 为什么不用 WebSocket：SSE 是单向推送（服务端 → UI），传输进度恰好只需要这个方向；
// EventSource 浏览器原生支持、断线自动重连，代码量是 WS 的 1/5。
//
// 鉴权：本端点**免 X-CSD-Token**（EventSource 无法自定义请求头，见 server.go 的豁免），
// 改由 query 参数 `streamToken` 承载一次性令牌（M4，SDD §12.3.1）：
// 访问令牌**启用时**缺失/过期/已用/绑定不符一律 401 且连接不建立；未启用时
// 完全跳过（保留开发期便利——那种形态下本端点本来就是开放的）。

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/transport"
)

// eventHeartbeat 是 SSE 心跳间隔。
const eventHeartbeat = 15 * time.Second

// streamTokenResp 是 `POST /events/token` 的响应体（openapi `StreamToken`）。
//
// 未启用访问令牌时返回 `{streamToken:"", expiresAt:0, ipBound:false}`：
// 契约写明"未启用时仍可调用并直接返回空令牌"，前端据此走无令牌建连分支。
type streamTokenResp struct {
	StreamToken string `json:"streamToken"`
	ExpiresAt   int64  `json:"expiresAt"`
	IPBound     bool   `json:"ipBound"`
}

// handleIssueEventToken POST /api/v1/events/token（M4）。
//
// 该端点走**正常鉴权**（X-CSD-Token + CSRF 头），刻意不加入 `/events` 的豁免：
// 否则本机任意进程都能自己签一张票，豁免就白做了。
func (s *Server) handleIssueEventToken(w http.ResponseWriter, r *http.Request) {
	if s.opt.AccessToken == "" {
		// 未启用访问令牌：不签发、不存储（否则表里会攒一堆永不被消费的令牌）。
		WriteOK(w, r, streamTokenResp{StreamToken: "", ExpiresAt: 0, IPBound: false})
		return
	}
	token, expiresAt := s.sseTokenStore().issue(clientIP(r), r.UserAgent())
	if token == "" {
		WriteError(w, r, model.E(model.CodeSysInternal, "签发 SSE 令牌失败"))
		return
	}
	WriteOK(w, r, streamTokenResp{StreamToken: token, ExpiresAt: expiresAt, IPBound: true})
}

// handleEvents GET /api/v1/events（SSE）。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	// 令牌校验必须发生在**建立流之前**：一旦写出 200 + SSE 头，就无法再改回 401。
	// 未启用访问令牌的模式维持原状（忽略该参数），否则开发期每次连事件流都得先签票。
	if s.opt.AccessToken != "" {
		if err := s.sseTokenStore().consume(
			r.URL.Query().Get("streamToken"), clientIP(r), r.UserAgent()); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		WriteError(w, r, model.E(model.CodeSysNotBuilt, "当前连接不支持流式响应"))
		return
	}

	// 客户端请求 ctx 是父：连接数上限挤掉旧连接时只取消派生 ctx，
	// 不触碰请求本身（写反了会把"新连接"自己取消掉）。
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	id, ch, takeResync := s.svc.SubscribeEvents()
	defer s.svc.UnsubscribeEvents(id)
	// 登记活跃连接（SDD §12.3：最多 4 个，超出的**旧连接**被关闭）。
	// 登记必须在写 SSE 头之前：否则被挤掉的新连接已经回了 200，无法再改。
	connID := s.registerSSEConn(cancel)
	defer s.unregisterSSEConn(connID)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // 反向代理下禁用缓冲
	w.WriteHeader(http.StatusOK)
	// 立即 flush 一次：让浏览器 EventSource 进入 open 状态。
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(eventHeartbeat)
	defer heartbeat.Stop()

	for {
		// 每轮 select 之前先看"是否曾丢过状态类事件"：丢了就下发 resync，
		// 前端据此全量重拉一次（它无从得知丢的是哪一条）。
		// 注意 `data: {}` 不能省：只有 event: 没有 data: 的帧浏览器不会派发给监听器。
		if takeResync() {
			fmt.Fprint(w, "event: resync\ndata: {}\n\n")
			flusher.Flush()
		}
		select {
		case <-ctx.Done():
			// 派生 ctx 只在我们被新连接挤掉时取消（父 ctx 取消走下面的 case）。
			// 必须显式告知前端"这不是网络故障"：否则它会以为断流、500ms 后重连，
			// 再挤掉别人 —— 5 个以上页签常开时会形成每 500ms 一次的互踢循环，永不终止。
			// 同时这帧也是"你可能错过了事件"的信号，前端据此降级轮询做全量对账。
			//
			// `r.Context().Err() == nil` 不能省：父 ctx 取消时两个 case 都可能就绪，
			// select 随机选，会往一条已经断开的连接写帧（写失败无害，但语义错——
			// 而且前端此时根本收不到，等于白写）。
			if r.Context().Err() == nil {
				fmt.Fprint(w, "event: evicted\ndata: {}\n\n")
				flusher.Flush()
			}
			return // 立刻收尾（defer 会注销登记与订阅）
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return // 订阅被注销（服务停止）
			}
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeSSEEvent 写一条 data: 帧。
func writeSSEEvent(w http.ResponseWriter, ev transport.Event) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", raw)
	return err
}
