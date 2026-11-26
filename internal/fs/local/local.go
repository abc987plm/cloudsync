// Package local 实现本地文件系统的受控枚举（T-14，SDD §9.3 阶段 2）。
//
// 首次对账的本地侧数据源：一次深度遍历，只取元数据不读内容。
// 硬性约束（SDD）：
//   - 并发受控（worker 池，默认 4）；
//   - symlink 不跟随（防环 + 防越出同步盘）；
//   - 单个目录/文件枚举失败（权限、句柄竞争）不中断整棵树，计数上报；
//   - 流式回调：调用方在 fn 里做批量落库，枚举器不缓存全树（内存预算 ≤150MB）；
//   - ctx 贯穿，可随时取消。
package local

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Entry 是本地枚举产出的最小元数据。
type Entry struct {
	// RelPath 是相对同步盘根的路径，'/' 分隔；根自身不会产出。
	RelPath string
	// Name 是末段名。
	Name string
	// IsDir 目录标志。
	IsDir bool
	// Size 字节数（目录恒 0）。
	Size int64
	// MtimeMs 最后写入时间（Unix 毫秒，全项目统一口径）。
	MtimeMs int64
	// FRN 是 NTFS FileReferenceNumber（Windows 且 WithFRN 开启时非 0；
	// 其它平台/关闭时为 0 = 未知。对账比对主用 (size, mtime, 类型) 三元组）。
	FRN uint64
	// Offline 报告文件带 FILE_ATTRIBUTE_OFFLINE（L1 稀疏占位/脱水文件）。
	// 仅 WalkOptions.OfflineDetect 开启时探测；其它情况恒 false。
	// 占位文件 ≠ 真实本地内容：状态机按 localExists=false 处理（SDD §9.4）。
	Offline bool
}

// WalkOptions 是遍历参数。
type WalkOptions struct {
	// Concurrency 是目录枚举 worker 数；0 = 4（SDD §9.3 预算表口径）。
	Concurrency int
	// Exclude 返回 true 时剪枝（目录不入队、文件不产出）。
	// 生产实现必须剪掉 `<根>/.cloudsync-trash`（SDD §9.5 唯一定义点）。
	Exclude func(relPath string) bool
	// OnError 收集非致命错误（权限不足、句柄竞争、symlink 跳过等）；
	// nil = 静默跳过。错误只计数，绝不中断遍历。
	OnError func(relPath string, err error)
	// WithFRN 为 true 时逐条目打开句柄取 FRN（仅 Windows；代价约每条目 +100µs，
	// 仅重建索引场景需要，常规对账关闭）。
	WithFRN bool
	// OfflineDetect 为 true 时逐文件探测 FILE_ATTRIBUTE_OFFLINE（仅 Windows；
	// L1 占位识别必需——占位文件按"非本地内容"参与对账）。代价约每文件 +2µs。
	OfflineDetect bool
}

// dirQueue 是带终止判定的目录工作队列：
// queue 空 && active == 0 ⇒ 全树遍历完成（close 收尾由 closeOnce 保证一次）。
type dirQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []string
	active int // 正在处理中的目录数
	done   bool
	closed bool
}

func (q *dirQueue) push(rel string) {
	q.mu.Lock()
	q.queue = append(q.queue, rel)
	q.cond.Broadcast()
	q.mu.Unlock()
}

// pop 取一个待处理目录；无工作且全部完成（或遍历已被取消）时返回 ok=false。
//
// done 检查必须在 len(queue) 之前：ctx 取消时唤醒 goroutine 只置 done 并
// Broadcast（不会再 push），若这里仍只看 queue/active，被唤醒的 worker 会
// 因条件不满足而回到 cond.Wait，此后**再无 Broadcast** → 永久挂起，results
// 永不 close，调用方 `for e := range results` 卡死（P1 十七轮回归：每次解绑
// 泄漏一个 goroutine）。
func (q *dirQueue) pop() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.done {
			return "", false
		}
		if len(q.queue) > 0 {
			rel := q.queue[0]
			q.queue = q.queue[1:]
			q.active++
			return rel, true
		}
		if q.active == 0 {
			q.done = true
			q.cond.Broadcast()
			return "", false
		}
		q.cond.Wait()
	}
}

func (q *dirQueue) finish() {
	q.mu.Lock()
	q.active--
	if q.active == 0 && len(q.queue) == 0 {
		q.done = true
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func (q *dirQueue) isDone() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.done
}

// Walk 深度遍历 root，对每个文件与目录（不含 root 自身）调用 fn。
//
// fn 在单一消费 goroutine 内串行调用（调用方无需加锁）；
// 目录枚举在 worker 池内并发。返回第一个 fn 错误或 ctx 错误。
func Walk(ctx context.Context, root string, opts WalkOptions, fn func(Entry) error) error {
	if opts.Concurrency <= 0 {
		opts.Concurrency = 4
	}
	if opts.Exclude == nil {
		opts.Exclude = func(string) bool { return false }
	}
	if opts.OnError == nil {
		opts.OnError = func(string, error) {}
	}

	q := &dirQueue{}
	q.cond = sync.NewCond(&q.mu)
	results := make(chan Entry, 1024)

	// 种子先于 worker 启动入队（否则首个 pop() 会因"空队列 + active=0"
	// 误判遍历完成，返回空结果——竞态踩坑）。
	q.push("")

	// worker 池：并发枚举目录，产出 Entry 流。
	var wg sync.WaitGroup
	workers := opts.Concurrency
	if workers > 16 {
		workers = 16 // 上限保护：SDD 预算按 4 并发测算，防配置失误拖垮 IO
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				rel, ok := q.pop()
				if !ok {
					return // 队列空且无在途工作（或已被取消）
				}
				// pop 成功已 active++：提前退出必须 finish()，否则 active 永久 >0，
				// 其它 worker 等不到 active==0 → wg.Wait 不返回 → results 不 close
				// → 消费端卡死（P1 十七轮：ctx 取消路径的计数泄漏）。
				if ctx.Err() != nil {
					q.finish()
					return
				}
				abs := filepath.Join(root, filepath.FromSlash(rel))
				dirEntries, err := os.ReadDir(abs)
				if err != nil {
					opts.OnError(rel, err) // 单目录失败不中断（SDD 硬性约束）
					q.finish()
					continue
				}
				for _, de := range dirEntries {
					if ctx.Err() != nil {
						break
					}
					childRel := de.Name()
					if rel != "" {
						childRel = rel + "/" + de.Name()
					}
					if opts.Exclude(childRel) {
						continue
					}
					// symlink 不跟随：防环 + 防越出同步盘。
					if de.Type()&fs.ModeSymlink != 0 {
						opts.OnError(childRel, errors.New("local: 跳过符号链接（不跟随）"))
						continue
					}
					info, err := de.Info()
					if err != nil {
						// 竞态删除（枚举间隙被删）：跳过并计数。
						opts.OnError(childRel, err)
						continue
					}
					e := Entry{
						RelPath: childRel,
						Name:    de.Name(),
						IsDir:   info.IsDir(),
						Size:    info.Size(),
						MtimeMs: info.ModTime().UnixMilli(),
					}
					if e.IsDir {
						q.push(childRel)
					}
					if opts.WithFRN {
						e.FRN = frnOf(abs + string(os.PathSeparator) + de.Name())
					}
					if opts.OfflineDetect && !e.IsDir {
						e.Offline = offlineAttr(abs + string(os.PathSeparator) + de.Name())
					}
					select {
					case results <- e:
					case <-ctx.Done():
					}
				}
				q.finish()
			}
		}()
	}

	// 收尾：done 后关闭 results（closeOnce 语义由 isDone+单次发送保证）。
	go func() {
		wg.Wait()
		close(results)
	}()

	// ctx 取消时唤醒所有等待中的 worker（防止 cond.Wait 永久挂起）。
	cancelWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			q.mu.Lock()
			q.done = true
			q.cond.Broadcast()
			q.mu.Unlock()
		case <-cancelWatch:
		}
	}()

	// 消费端：串行调用 fn。
	consumeErr := error(nil)
	for e := range results {
		if consumeErr == nil {
			if err := fn(e); err != nil {
				consumeErr = err
			}
		}
	}

	// 正常收尾：停掉 cancelWatch，并强制置 done 唤醒残余 worker。
	close(cancelWatch)
	q.mu.Lock()
	q.done = true
	q.cond.Broadcast()
	q.mu.Unlock()

	if consumeErr != nil {
		return consumeErr
	}
	return ctx.Err()
}

// SkipTrash 是生产环境的默认排除规则：同步盘内的回收站目录不参与对账
// （SDD §9.5：回收站目录是唯一保留点，绝不被扫描/传播）。
func SkipTrash(relPath string) bool {
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".cloudsync-trash" {
			return true
		}
	}
	return false
}
