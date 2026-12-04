// broadcaster_test.go：事件扇出器单测（任务 3 验收项）。
//
// 覆盖三个关键行为：
//  1. 两个订阅者都能收到同一条事件（扇出正确性）；
//  2. Unsubscribe 后不再收到事件（无泄漏、无 panic）；
//  3. 慢消费者（缓冲满 256）丢新事件且不阻塞其他订阅者。
//
// 追加的 §12.3 覆盖见文件末尾：progress 溢出只丢不 resync、state 溢出置 resync
// （Swap 语义）、state 不被饿死、多订阅者互不影响。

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
	id1, ch1, _ := b.Subscribe()
	id2, ch2, _ := b.Subscribe()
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
	id, ch, _ := b.Subscribe()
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
	slowID, slowCh, _ := b.Subscribe()
	fastID, fastCh, _ := b.Subscribe()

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

	// 慢订阅者：恰好收满缓冲 subBuffer 条，且是最早的 subBuffer 条（序号 0..subBuffer-1，
	// 进度事件丢弃的是新事件，且不置 resync）。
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
		if (i+1)%32 == 0 { // 缓冲 256 足够容纳一批 32 条，同步排干避免溢出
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

	id, ch, _ := s.SubscribeEvents()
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

// ---- SDD §12.3 缓冲 256 / 溢出保 state + resync ----

// TestBroadcaster_ProgressOverflowNoResync 覆盖：progress 溢出只丢当前这条，
// **不**置 resync（进度本来就允许丢，真相在 transfer_tasks 表里）。
func TestBroadcaster_ProgressOverflowNoResync(t *testing.T) {
	b := NewBroadcaster()
	id, ch, takeResync := b.Subscribe()
	defer b.Unsubscribe(id)

	for i := 0; i < subBuffer; i++ {
		if n := b.Publish(transport.Event{Kind: transport.EventProgress, TaskID: "t", Attempt: i}); n != 1 {
			t.Fatalf("第 %d 条 progress 送达数 = %d, 期望 1", i, n)
		}
	}
	if n := b.Publish(transport.Event{Kind: transport.EventProgress, TaskID: "t", Attempt: subBuffer}); n != 0 {
		t.Fatalf("缓冲已满时 progress 送达数 = %d, 期望 0", n)
	}
	if takeResync() {
		t.Fatal("progress 溢出不得要求 resync（进度允许丢）")
	}
	if got := len(ch); got != subBuffer {
		t.Fatalf("缓冲长度 = %d, 期望 %d", got, subBuffer)
	}
}

// TestBroadcaster_StateOverflowSetsResyncOnce 覆盖：state 溢出置 resync，
// 且 takeResync 是 Swap 语义（取一次清一次，不能一直 true 把前端刷爆）。
func TestBroadcaster_StateOverflowSetsResyncOnce(t *testing.T) {
	b := NewBroadcaster()
	id, ch, takeResync := b.Subscribe()
	defer b.Unsubscribe(id)

	for i := 0; i < subBuffer; i++ {
		b.Publish(transport.Event{Kind: transport.EventProgress, TaskID: "t", Attempt: i})
	}
	if n := b.Publish(transport.Event{Kind: transport.EventDone, TaskID: "t"}); n != 1 {
		t.Fatalf("state 溢出时送达数 = %d, 期望 1（腾位置后必须投递成功）", n)
	}
	if !takeResync() {
		t.Fatal("state 溢出必须置 resync 标记")
	}
	if takeResync() {
		t.Fatal("resync 标记必须取一次就清（Swap 语义）")
	}

	// 被腾位置后写入的 done 必须真的在流里（不是只置了个标记就算）。
	var last transport.Event
	for i := 0; i < subBuffer; i++ {
		last = waitForEvent(t, ch, "state 溢出后")
	}
	if last.Kind != transport.EventDone {
		t.Fatalf("缓冲末尾应是 done 事件, 实际 kind=%s", last.Kind)
	}
}

// TestBroadcaster_StateNotStarvedByProgress 覆盖「保 state」的核心：
// 缓冲里全是 progress 时 Publish 一条 failed，订阅者必须**真的能读到**这条 failed。
func TestBroadcaster_StateNotStarvedByProgress(t *testing.T) {
	b := NewBroadcaster()
	id, ch, _ := b.Subscribe()
	defer b.Unsubscribe(id)

	for i := 0; i < subBuffer; i++ {
		b.Publish(transport.Event{Kind: transport.EventProgress, TaskID: "t", Attempt: i})
	}
	if n := b.Publish(transport.Event{Kind: transport.EventFailed, TaskID: "t", Code: "X"}); n != 1 {
		t.Fatalf("failed 送达数 = %d, 期望 1", n)
	}

	var found bool
	for i := 0; i < subBuffer; i++ {
		ev := waitForEvent(t, ch, "progress 灌满后的 failed")
		if ev.Kind == transport.EventFailed {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("failed 被 progress 饿死：前端会永远停在「传输中」")
	}
}

// TestBroadcaster_SlowSubscriberDoesNotAffectFast 覆盖多订阅者互不影响：
// 一个不消费的订阅者溢出（置 resync），另一个随发随收的订阅者必须全收。
func TestBroadcaster_SlowSubscriberDoesNotAffectFast(t *testing.T) {
	b := NewBroadcaster()
	slowID, slowCh, slowResync := b.Subscribe()
	defer b.Unsubscribe(slowID)
	fastID, fastCh, _ := b.Subscribe()
	defer b.Unsubscribe(fastID)

	total := subBuffer + 10
	for i := 0; i < total; i++ {
		ev := transport.Event{Kind: transport.EventStarted, TaskID: "t", Attempt: i + 1}
		if n := b.Publish(ev); n != 2 {
			t.Fatalf("第 %d 条送达数 = %d, 期望 2（慢订阅者溢出也不该丢投递）", i, n)
		}
		// 快订阅者随发随收：它一条都不该丢。
		got := waitForEvent(t, fastCh, "快订阅者")
		if got.Attempt != i+1 {
			t.Fatalf("快订阅者第 %d 条 Attempt = %d, 期望 %d", i, got.Attempt, i+1)
		}
	}

	if !slowResync() {
		t.Fatal("慢订阅者溢出后必须置 resync")
	}
	// 慢订阅者的缓冲被「丢最旧 + 补最新」维持在上限，末尾是最新那条。
	if got := len(slowCh); got != subBuffer {
		t.Fatalf("慢订阅者缓冲长度 = %d, 期望 %d", got, subBuffer)
	}
	last := transport.Event{}
	for i := 0; i < subBuffer; i++ {
		last = waitForEvent(t, slowCh, "慢订阅者")
	}
	if last.Attempt != total {
		t.Fatalf("慢订阅者最后一条 Attempt = %d, 期望 %d", last.Attempt, total)
	}
}
