// broadcaster.go：传输事件的扇出器（SSE 订阅的后端，任务 3）。
//
// 为什么需要它：transport.Engine.Events() 是**单消费者** channel，
// service.EventLoop 已经独占了它（做暂存盘清理）。UI 要实时进度就必须扇出：
// EventLoop 消费一份，然后分发给所有订阅者（HTTP SSE 连接）。
//
// 慢消费者策略：每订阅者 64 槽缓冲，满了就**丢新事件**（与 engine.emit 一致）。
// 理由：进度事件本来就允许丢（500ms 节流意味着丢一两个不影响体感），
// 而状态真相始终在 transfer_tasks 表里，UI 丢了就等下一次轮询兜底；
// 反过来"阻塞扇出器"会拖死所有订阅者——绝不可取。

package service

import (
	"sync"

	"github.com/cloudsync/drive/internal/transport"
)

// subBuffer 是每个订阅者的缓冲槽数。
const subBuffer = 64

// Broadcaster 是事件扇出器（并发安全）。
type Broadcaster struct {
	mu   sync.Mutex
	next int64
	subs map[int64]chan transport.Event
}

// NewBroadcaster 构造空扇出器。
func NewBroadcaster() *Broadcaster {
	return &Broadcaster{subs: make(map[int64]chan transport.Event, 4)}
}

// Subscribe 注册订阅者，返回（订阅 ID，只读事件流）。
//
// 订阅者必须调用 Unsubscribe，否则 channel 永远不被回收（goroutine 泄漏）。
func (b *Broadcaster) Subscribe() (int64, <-chan transport.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := b.next
	ch := make(chan transport.Event, subBuffer)
	b.subs[id] = ch
	return id, ch
}

// Unsubscribe 注销订阅者并关闭其 channel。
func (b *Broadcaster) Unsubscribe(id int64) {
	b.mu.Lock()
	ch, ok := b.subs[id]
	delete(b.subs, id)
	b.mu.Unlock()
	if ok {
		close(ch)
	}
}

// Publish 扇出一个事件；返回实际送达的订阅者数（诊断/单测用）。
//
// 单订阅者慢了就丢弃该订阅者的这一条事件，不影响其他人。
func (b *Broadcaster) Publish(ev transport.Event) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	delivered := 0
	for _, ch := range b.subs {
		select {
		case ch <- ev:
			delivered++
		default:
		}
	}
	return delivered
}

// Count 返回当前订阅者数（诊断用）。
func (b *Broadcaster) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// fanout 是 Service 持有的扇出器（惰性创建，避免无 UI 场景白占内存）。
func (s *Service) fanout() *Broadcaster {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fan == nil {
		s.fan = NewBroadcaster()
	}
	return s.fan
}

// SubscribeEvents 订阅传输事件流（SSE handler 用）。
//
// 返回的 id 必须在连接结束时传给 UnsubscribeEvents。
func (s *Service) SubscribeEvents() (int64, <-chan transport.Event) {
	return s.fanout().Subscribe()
}

// UnsubscribeEvents 注销订阅。
func (s *Service) UnsubscribeEvents(id int64) {
	s.mu.Lock()
	fan := s.fan
	s.mu.Unlock()
	if fan != nil {
		fan.Unsubscribe(id)
	}
}

// PublishEvent 把一条事件扇出给订阅者（EventLoop 调用；测试也可直接用）。
func (s *Service) PublishEvent(ev transport.Event) {
	s.mu.Lock()
	fan := s.fan
	s.mu.Unlock()
	if fan != nil {
		fan.Publish(ev)
	}
}
