package delta

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// ProviderStubSource 是 Provider 型 delta 的契约测试桩（增量设计 §6.6.2，MVP 豁免的
// 代码级验证载体）。它只存在于 _test.go——**不入生产构建**；生产内 Provider 型实现
// 等 OneDrive 回到 P1（T-43）时再落地，届时与 SnapshotSource 做跨实现差分对比。
//
// 桩模型：游标是一条 deltaLink 链 link-0 → link-1 → ... → link-n；
// 第 i 次 Next（游标 = link-i）返回 batches[i] 与游标 link-(i+1)。
// expireLink 非空时，游标等于它即返回 ErrCursorExpired（模拟云端游标失效）。
type ProviderStubSource struct {
	mu         sync.Mutex
	batches    []Batch
	expireLink string
	committed  []string
	started    bool
}

func newProviderStub(batches []Batch) *ProviderStubSource {
	return &ProviderStubSource{batches: batches}
}

// Kind 实现 Source。
func (p *ProviderStubSource) Kind() Kind { return KindProvider }

// Start 实现 Source：发首个 deltaLink。
func (p *ProviderStubSource) Start(_ context.Context, root SyncRootRef) (Cursor, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started = true
	return Cursor{Kind: KindProvider, Value: "link-0", AccountID: root.AccountID}, nil
}

// Next 实现 Source：按游标序号分发批次；终态游标（越界）返回空批次。
func (p *ProviderStubSource) Next(_ context.Context, cur Cursor, _ model.DeltaBudget) (Batch, Cursor, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur.Kind != KindProvider {
		return Batch{}, cur, ErrCursorExpired
	}
	if p.expireLink != "" && cur.Value == p.expireLink {
		// 一次性失效：真实云端在客户端重开 Start 后会签发新一代有效游标。
		p.expireLink = ""
		return Batch{}, cur, ErrCursorExpired
	}
	idx := linkIndex(cur.Value)
	if idx < 0 || idx >= len(p.batches) {
		// 终态：无更多变更（真实 Provider 的 deltaLink 也会如此回报空批次）。
		return Batch{}, Cursor{Kind: KindProvider, Value: cur.Value, AccountID: cur.AccountID}, nil
	}
	next := fmt.Sprintf("link-%d", idx+1)
	return p.batches[idx], Cursor{Kind: KindProvider, Value: next, AccountID: cur.AccountID}, nil
}

// Commit 实现 Source：记录已提交的游标（真实 Provider 会持久化 deltaLink）。
func (p *ProviderStubSource) Commit(_ context.Context, cur Cursor) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.committed = append(p.committed, cur.Value)
	return nil
}

// linkIndex 解析 "link-N" 的 N；非法值返回 -1（视作失效/未知游标）。
func linkIndex(v string) int {
	var n int
	if _, err := fmt.Sscanf(v, "link-%d", &n); err != nil {
		return -1
	}
	return n
}

// entryOf 构造测试条目。
func entryOf(name string, size int64) model.CloudEntry {
	return model.CloudEntry{Name: name, Size: size, SizeKnown: true, Mtime: 1700000000000}
}

// chg 构造带相对路径的变更项（Rel=rel，Entry.Name 取最后一段）。
func chg(rel string, size int64) Change {
	return Change{Rel: rel, Entry: entryOf(baseOf(rel), size)}
}

// TestProviderStubCursorAdvance 分支①语义第 ①条：游标推进。
// Next 返回 Truncated → 续拉 → Commit 后再次 Next 从新游标起，已处理项不重复。
func TestProviderStubCursorAdvance(t *testing.T) {
	ctx := context.Background()
	stub := newProviderStub([]Batch{
		{Added: []Change{chg("f1", 1)}, Truncated: true},
		{Added: []Change{chg("f2", 2)}, Truncated: true},
		{Added: []Change{chg("f3", 3)}, Truncated: false},
	})

	cur, err := stub.Start(ctx, SyncRootRef{AccountID: "acc-1"})
	if err != nil {
		t.Fatalf("Start 失败: %v", err)
	}
	if cur.Value != "link-0" {
		t.Fatalf("初始游标应为 link-0，实际 %s", cur.Value)
	}

	seen := map[string]int{}
	rounds := 0
	for {
		if rounds > 10 {
			t.Fatal("游标推进不收敛")
		}
		b, next, err := stub.Next(ctx, cur, model.DeltaBudget{})
		if err != nil {
			t.Fatalf("Next 失败: %v", err)
		}
		for _, c := range b.Added {
			seen[c.Entry.Name]++
		}
		rounds++
		cur = next
		if err := stub.Commit(ctx, cur); err != nil {
			t.Fatalf("Commit 失败: %v", err)
		}
		if !b.Truncated && len(b.Added) == 0 {
			break // 终态空批次
		}
		if !b.Truncated {
			// 最后一个非截断批次之后也应有一次终态确认（真实 Provider 语义）。
			b2, cur2, err := stub.Next(ctx, cur, model.DeltaBudget{})
			if err != nil || !b2.IsEmpty() {
				t.Fatalf("终态确认失败: batch=%+v err=%v", b2, err)
			}
			cur = cur2
			break
		}
	}

	// 游标推进断言：三个条目各处理恰好 1 次，顺序 f1→f2→f3。
	if len(seen) != 3 || seen["f1"] != 1 || seen["f2"] != 1 || seen["f3"] != 1 {
		t.Fatalf("游标推进后条目重复或丢失: %v", seen)
	}
	// Commit 链应覆盖 link-1..link-3（每次续拉后提交新游标）。
	if len(stub.committed) < 3 || stub.committed[0] != "link-1" {
		t.Fatalf("Commit 序列异常: %v", stub.committed)
	}
}

// TestProviderStubCursorExpiredFallback 分支①语义第 ②条：游标失效 → 全量降级。
// Next 返回 ErrCursorExpired 后调用方 Start 重开 + 全量拉取；
// 已处理项不重复处理（降级批次先去重再消费）。
func TestProviderStubCursorExpiredFallback(t *testing.T) {
	ctx := context.Background()
	stub := newProviderStub([]Batch{
		{Added: []Change{chg("f1", 1), chg("f2", 2)}},
		{Added: []Change{chg("f3", 3)}},
		{Added: []Change{chg("f4", 4)}}, // 携带 link-2 游标的批次}
	})
	// link-2 起失效（模拟服务端轮换 deltaLink）。
	stub.expireLink = "link-2"

	// 正常消费前两批。
	cur, _ := stub.Start(ctx, SyncRootRef{AccountID: "acc-1"})
	processed := map[string]int{}
	for i := 0; i < 2; i++ {
		b, next, err := stub.Next(ctx, cur, model.DeltaBudget{})
		if err != nil {
			t.Fatalf("第 %d 批不应失败: %v", i, err)
		}
		for _, c := range b.Added {
			processed[c.Entry.Name]++
		}
		cur = next
		_ = stub.Commit(ctx, cur)
	}

	// 第三批：游标已失效。
	_, _, err := stub.Next(ctx, cur, model.DeltaBudget{})
	if !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("应返回 ErrCursorExpired，实际 %v", err)
	}

	// 全量降级：Start 重开 + 重新拉全量；已处理项去重后不重复消费。
	cur2, err := stub.Start(ctx, SyncRootRef{AccountID: "acc-1"})
	if err != nil {
		t.Fatalf("降级 Start 失败: %v", err)
	}
	total := 0
	for round := 0; round < 10; round++ {
		b, next, err := stub.Next(ctx, cur2, model.DeltaBudget{})
		if err != nil {
			t.Fatalf("降级路径不应再遇到游标失效: %v", err)
		}
		for _, c := range b.Added {
			if processed[c.Entry.Name] > 0 {
				// 已处理项跳过（引擎按节点幂等 upsert 亦可，这里断言计数不翻倍）。
				continue
			}
			processed[c.Entry.Name]++
			total++
		}
		cur2 = next
		if b.IsEmpty() {
			break
		}
	}
	// f4 是降级后唯一的新增处理项；f1~f3 不重复。
	for _, k := range []string{"f1", "f2", "f3"} {
		if processed[k] != 1 {
			t.Fatalf("条目 %s 应恰好处理 1 次，实际 %d", k, processed[k])
		}
	}
	if processed["f4"] != 1 || total != 1 {
		t.Fatalf("降级应只新增处理 f4: total=%d f4=%d", total, processed["f4"])
	}
}

// TestProviderStubTombstone 分支①语义第 ③条：tombstone。
// 服务端删除以 deleted 项上报 → 出现在 batch.Removed（按 FR-36 转回收站而非直删）。
func TestProviderStubTombstone(t *testing.T) {
	ctx := context.Background()
	stub := newProviderStub([]Batch{
		{
			Added:    []Change{chg("f1", 1)},
			Modified: []Change{chg("f2", 2)},
			Removed:  []string{"docs/old.txt", "docs/gone-dir"},
		},
	})

	cur, _ := stub.Start(ctx, SyncRootRef{AccountID: "acc-1"})
	b, next, err := stub.Next(ctx, cur, model.DeltaBudget{})
	if err != nil {
		t.Fatalf("Next 失败: %v", err)
	}
	_ = next

	if len(b.Removed) != 2 {
		t.Fatalf("tombstone 应出现在 Removed: %+v", b)
	}
	for _, rel := range b.Removed {
		// tombstone 是路径不是条目：不得混入 Added/Modified（否则会被当成新文件下载）。
		for _, c := range append(b.Added, b.Modified...) {
			if c.Entry.Name == rel || c.Entry.Name == baseOf(rel) {
				t.Fatalf("tombstone %s 不得同时出现在新增/修改流", rel)
			}
		}
	}
	if len(b.Added) != 1 || len(b.Modified) != 1 {
		t.Fatalf("批次其余流不应被 tombstone 污染: %+v", b)
	}
}
