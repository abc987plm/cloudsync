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
// 鉴权：本端点**免 X-CSD-Token**（EventSource 无法自定义请求头，见 server.go 的豁免）；
// 它只读事件流、无副作用，且服务只监听 127.0.0.1，风险可控。

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/transport"
)

// eventHeartbeat 是 SSE 心跳间隔。
const eventHeartbeat = 15 * time.Second

// handleEvents GET /api/v1/events（SSE）。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.svc == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "服务层未装配"))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		WriteError(w, r, model.E(model.CodeSysNotBuilt, "当前连接不支持流式响应"))
		return
	}

	id, ch := s.svc.SubscribeEvents()
	defer s.svc.UnsubscribeEvents(id)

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
		select {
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
