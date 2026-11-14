// 本文件是引擎的内存 FIFO 队列。
//
// 为什么不用 channel：需要"从中间删除一个 ID"（取消排队中的任务）与
// "关闭后唤醒所有等待者"两件事，channel 做前者只能靠旁路标记，越写越脏。
// sync.Cond + 切片是最短的正确实现，且长度可 O(1) 读出来给 UI 展示。

package transport

import (
	"context"
	"sync"

	"github.com/google/uuid"

	"github.com/cloudsync/drive/internal/model"
)

// queue 是单消费者 FIFO 队列（并发安全）。
type queue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []string
	closed bool
}

// newQueue 创建空队列。
func newQueue() *queue {
	q := &queue{items: make([]string, 0, 16)}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push 入队（关闭后静默丢弃）。
func (q *queue) push(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.items = append(q.items, id)
	q.cond.Signal()
}

// pop 阻塞取出队首；ctx 结束或队列关闭时返回 ok=false。
//
// sync.Cond 没有 WaitContext，所以起一个短命 goroutine 把 ctx 的结束
// 转成 Broadcast —— 否则 Stop 时 worker 会永久卡在 Wait 上。
func (q *queue) pop(ctx context.Context) (string, bool) {
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			q.mu.Lock()
			q.cond.Broadcast()
			q.mu.Unlock()
		case <-stop:
		}
	}()
	defer close(stop)

	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		if ctx.Err() != nil {
			return "", false
		}
		q.cond.Wait()
	}
	if ctx.Err() != nil || len(q.items) == 0 {
		return "", false
	}
	id := q.items[0]
	q.items = q.items[1:]
	return id, true
}

// remove 从队列中摘除指定 ID（用于取消排队中的任务）。
func (q *queue) remove(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, v := range q.items {
		if v == id {
			q.items = append(q.items[:i], q.items[i+1:]...)
			return true
		}
	}
	return false
}

// close 关闭队列并唤醒等待者。
func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

// len 返回当前排队长度。
func (q *queue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// newID 生成任务 ID（UUID v4 字符串）。
func newID() (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", model.Wrap(model.CodeSysInternal, err, "生成任务 ID 失败")
	}
	return id.String(), nil
}
