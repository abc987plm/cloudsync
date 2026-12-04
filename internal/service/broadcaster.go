// broadcaster.go：传输事件的扇出器（SSE 订阅的后端，任务 3）。
//
// 为什么需要它：transport.Engine.Events() 是**单消费者** channel，
// service.EventLoop 已经独占了它（做暂存盘清理）。UI 要实时进度就必须扇出：
// EventLoop 消费一份，然后分发给所有订阅者（HTTP SSE 连接）。
//
// 慢消费者策略（SDD §12.3 对齐）：每订阅者 256 槽缓冲，**按事件种类分流**：
//   - `*.progress` 满了就丢当前这条，且不打扰前端（进度本来就允许丢：≥500ms 节流
//     意味着丢一两个不影响体感，真相在 transfer_tasks 表里，下一条进度会盖掉）；
//   - 状态类事件（queued/started/retry/done/failed/canceled/paused）**不能被静默丢弃**：
//     丢了 done/failed，UI 会永远停在"传输中"直到轮询兜底。所以满了先腾一个位置
//     （丢掉队列里最早的一条，最可能是积压的进度），再投递；无论腾成功与否都置
//     `resync` 标记，让 SSE handler 下发 `event: resync` 要求前端全量重拉一次
//     （前端无从得知丢的是哪一条）。
//
// 无论哪种分流，**绝不阻塞扇出器**：阻塞会拖死所有订阅者——那是更坏的结果。

package service

import (
	"sync"
	"sync/atomic"

	"github.com/cloudsync/drive/internal/transport"
)

// subBuffer 是每个订阅者的缓冲槽数（SDD §12.3：256）。
//
// 从 64 提到 256 的代价：每连接多占约 20KB（256×~80B 的结构体+指针），
// 相对一个桌面客户端的常驻内存可忽略；换来的是状态事件在 UI 忙时不易被顶掉。
const subBuffer = 256

// subscriber 是一个订阅者：事件流 + "曾丢弃状态类事件"标记。
//
// resync 用 atomic.Bool 而不是普通 bool：标记由 Publish（扇出方）写、
// 由 SSE handler（消费方）取并清，两者不同 goroutine，且 Publish 在持有
// Broadcaster.mu 时写——用 Swap(false) 读取才不需要再抢同一把锁。
type subscriber struct {
	ch     chan transport.Event
	resync atomic.Bool
}

// Broadcaster 是事件扇出器（并发安全）。
type Broadcaster struct {
	mu   sync.Mutex
	next int64
	subs map[int64]*subscriber
}

// NewBroadcaster 构造空扇出器。
func NewBroadcaster() *Broadcaster {
	return &Broadcaster{subs: make(map[int64]*subscriber, 4)}
}

// Subscribe 返回（订阅 ID，只读事件流，取并清 resync 标记的函数）。
//
// 订阅者必须调用 Unsubscribe，否则 channel 永远不被回收（goroutine 泄漏）。
// 第三个返回值 true = 曾丢弃过状态类事件，调用方必须要求前端全量重拉一次。
func (b *Broadcaster) Subscribe() (int64, <-chan transport.Event, func() bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := b.next
	sub := &subscriber{ch: make(chan transport.Event, subBuffer)}
	b.subs[id] = sub
	// swap 语义：取一次就清一次，避免前端被同一个标记反复触发全量拉取。
	return id, sub.ch, func() bool { return sub.resync.Swap(false) }
}

// Unsubscribe 注销订阅者并关闭其 channel。
func (b *Broadcaster) Unsubscribe(id int64) {
	b.mu.Lock()
	sub, ok := b.subs[id]
	delete(b.subs, id)
	b.mu.Unlock()
	if ok {
		close(sub.ch)
	}
}

// Publish 扇出一个事件；返回实际送达的订阅者数（诊断/单测用）。
//
// 单订阅者慢了只影响它自己的缓冲：进度满了丢当前这条；状态事件满了先腾位置
// 再投递，并置 resync 标记（见文件头）。
func (b *Broadcaster) Publish(ev transport.Event) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	delivered := 0
	isProgress := ev.Kind == transport.EventProgress
	for _, sub := range b.subs {
		if isProgress {
			// 进度满则丢：进度事件本来就允许丢（≥500ms 节流），丢一条不影响体感，
			// 也不需要 resync（真相在 transfer_tasks 表里，下一次进度就会盖掉）。
			select {
			case sub.ch <- ev:
				delivered++
			default:
			}
			continue
		}
		// 状态类事件（queued/started/retry/done/failed/canceled/paused）不能被静默丢弃：
		// 丢了 done/failed，UI 会永远停在"传输中"直到轮询兜底。
		select {
		case sub.ch <- ev:
			delivered++
		default:
			// 腾一个位置：丢掉队列里最早的一条（最可能是积压的进度事件）。
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- ev:
				delivered++
			default:
			}
			// 无论是否腾成功，都确实丢过条目，且前端无法得知丢了哪一条 → 要求全量重拉。
			sub.resync.Store(true)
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
// 返回的 id 必须在连接结束时传给 UnsubscribeEvents；第三个返回值取出并清除
// 「需要 resync」标记（true = 曾丢弃状态类事件，前端必须全量重拉一次）。
func (s *Service) SubscribeEvents() (int64, <-chan transport.Event, func() bool) {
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
