// broadcaster_test.go：事件扇出器单测（任务 3 验收项）。
//
// 覆盖三个关键行为：
//  1. 两个订阅者都能收到同一条事件（扇出正确性）；
//  2. Unsubscribe 后不再收到事件（无泄漏、无 panic）；
//  3. 慢消费者（缓冲满 64）丢新事件且不阻塞其他订阅者。

package service

import (
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/transport"
)

// waitForEvent 在超时内等待一条事件，超时则让测试失败。
func waitForEvent(t *testing.T, ch <-chan transport.Event, msg string) transport.Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatalf("%s: channel 已关闭", msg)
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: 等待事件超时", msg)
		return transport.Event{}
	}
}

func TestBroadcaster_FanOut(t *testing.T) {
	b := NewBroadcaster()
	id1, ch1 := b.Subscribe()
	id2, ch2 := b.Subscribe()
	if id1 == id2 {
		t.Fatalf("订阅 ID 不应重复: %d", id1)
	}
	if b.Count() != 2 {
		t.Fatalf("订阅者数 = %d, 期望 2", b.Count())
	}

	ev := transport.Event{Kind: "progress", TaskID: "task-1", Attempt: 1, Bytes: 1024, Total: 2048}
	if n := b.Publish(ev); n != 2 {
		t.Fatalf("Publish 送达数 = %d, 期望 2", n)
	}

	got1 := waitForEvent(t, ch1, "订阅者1")
	got2 := waitForEvent(t, ch2, "订阅者2")
	if got1.TaskID != "task-1" || got1.Kind != "progress" {
		t.Fatalf("订阅者1 收到错误事件: %+v", got1)
	}
	if got2.TaskID != "task-1" || got2.Bytes != 1024 {
		t.Fatalf("订阅者2 收到错误事件: %+v", got2)
	}
}

func TestBroadcaster_UnsubscribeStopsDelivery(t *testing.T) {
	b := NewBroadcaster()
	id, ch := b.Subscribe()
	if b.Count() != 1 {
		t.Fatalf("订阅者数 = %d, 期望 1", b.Count())
	}
	b.Unsubscribe(id)
	if b.Count() != 0 {
		t.Fatalf("Unsubscribe 后订阅者数 = %d, 期望 0", b.Count())
	}

	// channel 应已关闭：读出 ok=false 而不是阻塞。
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("Unsubscribe 后 channel 不应可读出事件")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Unsubscribe 后 channel 未关闭")
	}

	// 注销后再 Publish 不应 panic，且送达数为 0。
	if n := b.Publish(transport.Event{Kind: "done", TaskID: "x"}); n != 0 {
		t.Fatalf("对无订阅者 Publish 送达数 = %d, 期望 0", n)
	}
	// 重复 Unsubscribe 同一 id 必须安全（no-op）。
	b.Unsubscribe(id)
}

func TestBroadcaster_SlowConsumerDrops(t *testing.T) {
	b := NewBroadcaster()
	slowID, slowCh := b.Subscribe()
	fastID, fastCh := b.Subscribe()

	// 第一部分：两个订阅者都不消费，灌满并超出缓冲——Publish 必须立即返回（不阻塞扇出器）。
	total := subBuffer + 32
	for i := 0; i < total; i++ {
		done := make(chan int, 1)
		go func(ev transport.Event) { done <- b.Publish(ev) }(transport.Event{Kind: "progress", TaskID: "t", Attempt: i})
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("第 %d 条 Publish 阻塞了：慢消费者不应阻塞扇出器", i)
		}
	}

	// 慢订阅者：恰好收满缓冲 64 条，且是最早的 64 条（序号 0..63，丢弃的是新事件）。
	for i := 0; i < subBuffer; i++ {
		ev := waitForEvent(t, slowCh, "慢订阅者")
		if ev.Attempt != i {
			t.Fatalf("慢订阅者第 %d 条事件 Attempt = %d, 期望 %d", i, ev.Attempt, i)
		}
	}
	// 缓冲外的 32 条应全部被丢弃（丢新事件策略）。
	select {
	case ev := <-slowCh:
		t.Fatalf("慢订阅者不应收到缓冲外事件: Attempt=%d", ev.Attempt)
	default:
	}

	// 第二部分：注销慢订阅者，排干快订阅者在第一部分积压的缓冲，再按 32 条一批发布、同步排干。
	b.Unsubscribe(slowID)
	drain := 0
	for {
		select {
		case <-fastCh:
			drain++
			continue
		default:
		}
		break
	}
	if drain != subBuffer {
		t.Fatalf("快订阅者第一部分积压 = %d, 期望 %d", drain, subBuffer)
	}
	for i := 0; i < total; i++ {
		if n := b.Publish(transport.Event{Kind: "progress", TaskID: "t", Attempt: 1000 + i}); n != 1 {
			t.Fatalf("第 %d 条 Publish 送达数 = %d, 期望 1", i, n)
		}
		if (i+1)%32 == 0 { // 缓冲 64 足够容纳一批 32 条，同步排干避免溢出
			for j := i + 1 - 32; j <= i; j++ {
				ev := waitForEvent(t, fastCh, "快订阅者")
				if ev.Attempt != 1000+j {
					t.Fatalf("快订阅者第 %d 条事件 Attempt = %d, 期望 %d", j, ev.Attempt, 1000+j)
				}
			}
		}
	}

	b.Unsubscribe(fastID)
}

func TestService_SubscribeEventsFan(t *testing.T) {
	// Service 层便捷封装：无订阅者时 Publish 是 no-op；有订阅者时送达。
	s := &Service{}
	s.PublishEvent(transport.Event{Kind: "done", TaskID: "x"}) // fan 为 nil，不 panic

	id, ch := s.SubscribeEvents()
	go func() {
		time.Sleep(10 * time.Millisecond)
		s.PublishEvent(transport.Event{Kind: "started", TaskID: "t2"})
	}()
	ev := waitForEvent(t, ch, "Service 订阅者")
	if ev.Kind != "started" || ev.TaskID != "t2" {
		t.Fatalf("收到错误事件: %+v", ev)
	}
	s.UnsubscribeEvents(id)
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("UnsubscribeEvents 后 channel 不应可读出事件")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("UnsubscribeEvents 后 channel 未关闭")
	}
}
