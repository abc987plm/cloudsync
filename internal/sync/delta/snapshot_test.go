package delta

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// fakeNodeIndex 是测试用的基线（nodes 表窄投影的内存版）。
type fakeNodeIndex struct {
	dirEtags map[string]string
	children map[string]map[string]Baseline
}

func newFakeIndex() *fakeNodeIndex {
	return &fakeNodeIndex{
		dirEtags: map[string]string{},
		children: map[string]map[string]Baseline{},
	}
}

func (f *fakeNodeIndex) DirEtag(_ context.Context, accountID, dirRel string) (string, bool) {
	et, ok := f.dirEtags[accountID+"/"+dirRel]
	return et, ok
}

func (f *fakeNodeIndex) Children(_ context.Context, accountID, dirRel string) (map[string]Baseline, error) {
	m, ok := f.children[accountID+"/"+dirRel]
	if !ok {
		return map[string]Baseline{}, nil
	}
	out := make(map[string]Baseline, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out, nil
}

// setDir 把一个目录的基线整体替换（模拟"上一轮已扫描入库"）。
func (f *fakeNodeIndex) setDir(accountID, dirRel, etag string, entries []model.CloudEntry) {
	key := accountID + "/" + dirRel
	f.dirEtags[key] = etag
	m := map[string]Baseline{}
	for _, e := range entries {
		m[e.Name] = Baseline{Size: e.Size, Mtime: e.Mtime, Hash: e.Hash, IsDir: e.IsDir}
	}
	f.children[key] = m
}

// fakeLister 是测试用的云端目录（Lister 的内存版），支持计数与故障注入。
type fakeLister struct {
	dirs map[string][]model.CloudEntry
	list atomic.Int64
	// failOn 第 failOn 次（全局计数）调用起返回错误（0 = 永不失败），模拟云端 500。
	failOn  int
	failErr error
}

func (f *fakeLister) List(_ context.Context, dir string, page model.Page) (*model.ListResult, error) {
	n := f.list.Add(1)
	if f.failOn > 0 && n >= int64(f.failOn) {
		if f.failErr != nil {
			return nil, f.failErr
		}
		return nil, errors.New("mock cloud 500")
	}
	entries := f.dirs[dir]
	sorted := append([]model.CloudEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	limit := page.Limit
	if limit <= 0 {
		limit = model.PageDefaultLimit
	}
	start := 0
	if page.Cursor != "" {
		_, _ = fmt.Sscanf(page.Cursor, "%d", &start)
	}
	if start > len(sorted) {
		start = len(sorted)
	}
	end := min(start+limit, len(sorted))
	hasMore := end < len(sorted)
	next := ""
	if hasMore {
		next = fmt.Sprintf("%d", end)
	}
	return &model.ListResult{
		Entries:    sorted[start:end],
		NextCursor: next,
		HasMore:    hasMore,
	}, nil
}

// cloudSpec 是测试的云端树：键为账号根相对路径（形如 "docs/sub/s1"）。
type cloudSpec map[string]model.CloudEntry

// file/dir 是条目构造器。
func file(name string, size int64) model.CloudEntry {
	return model.CloudEntry{Name: name, Size: size, SizeKnown: true, Mtime: 1700000000000}
}
func mkDir(name string) model.CloudEntry {
	return model.CloudEntry{Name: name, IsDir: true}
}

// stdTree 是标准测试树：7 条目 / 4 目录（含账号根）。
func stdTree() cloudSpec {
	return cloudSpec{
		"a.txt":       file("a.txt", 100),
		"b.txt":       file("b.txt", 200),
		"docs":        mkDir("docs"),
		"docs/d1.txt": file("d1.txt", 300),
		"docs/sub":    mkDir("sub"),
		"docs/sub/s1": file("s1", 400),
		"empty":       mkDir("empty"),
	}
}

// groupByDir 把树按直接父目录分组（fakeLister 的 dirs 形状）。
func groupByDir(c cloudSpec) map[string][]model.CloudEntry {
	out := map[string][]model.CloudEntry{}
	for path, e := range c {
		dir := parentOf(path)
		e.Name = baseOf(path)
		out[dir] = append(out[dir], e)
	}
	return out
}

func parentOf(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}

func baseOf(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[i+1:]
	}
	return path
}

// syncBaseline 模拟引擎应用批次后的基线落库（T-40 接线的行为模拟）：
// 每个目录的基线 = 当前云端子项；目录指纹统一换代为 rev-N。
func syncBaseline(idx *fakeNodeIndex, acc string, c cloudSpec, rev int) {
	for dir, entries := range groupByDir(c) {
		idx.setDir(acc, dir, fmt.Sprintf("rev-%d", rev), entries)
	}
	// 目录条目自身的 Etag 基线（短路判定依据）：与目录指纹同代。
	for path, e := range c {
		if e.IsDir {
			parent, name := parentOf(path), baseOf(path)
			if m, ok := idx.children[acc+"/"+parent]; ok {
				b := m[name]
				b.Etag = fmt.Sprintf("rev-%d", rev)
				idx.children[acc+"/"+parent][name] = b
			}
		}
	}
}

// probeIndex 是 DirProber 的测试实现：直接读期望指纹表（真实实现=驱动 Stat）。
type probeIndex map[string]string

func (p probeIndex) DirEtag(_ context.Context, dirRel string) (string, error) {
	et, ok := p[dirRel]
	if !ok {
		return "", fmt.Errorf("no such dir: %s", dirRel)
	}
	return et, nil
}

// consumeAll 循环 Next 直到完成，合并全部批次并返回**最终游标**
// （引擎把它持久化，下一轮增量从它继续——测试里必须同样串起来，
// 否则每轮 Start 都会触发"首次全量"分支）。
func consumeAll(ctx context.Context, t *testing.T, src *SnapshotSource, cur Cursor) (Batch, Cursor) {
	t.Helper()
	var total Batch
	for round := 0; ; round++ {
		if round > 1000 {
			t.Fatal("Next 不收敛：Truncated 超 1000 轮")
		}
		b, next, err := src.Next(ctx, cur, model.DeltaBudget{})
		if err != nil {
			t.Fatalf("Next 失败: %v", err)
		}
		total.Added = append(total.Added, b.Added...)
		total.Modified = append(total.Modified, b.Modified...)
		total.Removed = append(total.Removed, b.Removed...)
		cur = next
		if !b.Truncated {
			return total, cur
		}
	}
}

// batchKeySet 把批次序列化成可比较的键集（Added/Modified 用相对路径，
// Removed 用相对路径——三流统一以 rel 为键）。
func batchKeySet(b Batch) map[string]string {
	out := map[string]string{}
	for _, c := range b.Added {
		out[c.Rel] = "added"
	}
	for _, c := range b.Modified {
		out[c.Rel] = "modified"
	}
	for _, rel := range b.Removed {
		out[rel] = "removed"
	}
	return out
}

func eqSets(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// newEnv 构造一套标准夹具：基线为空的索引 + 装好 stdTree 的云端。
func newEnv(t *testing.T) (*fakeNodeIndex, *fakeLister, *SnapshotSource) {
	t.Helper()
	tree := stdTree()
	idx := newFakeIndex()
	lst := &fakeLister{dirs: groupByDir(tree)}
	src := NewSnapshotSource(idx, lst)
	src.SetFullScanPolicy(7*24*time.Hour, 1000) // 默认关闭次数兜底
	return idx, lst, src
}

// TestSnapshotFirstRunEverythingAdded §6.6 must-pass 第 1 条前半：
// 首次运行（无快照基线）返回全库（7 条目全部为 Added）。
func TestSnapshotFirstRunEverythingAdded(t *testing.T) {
	ctx := context.Background()
	const acc = "acc-1"
	_, _, src := newEnv(t)

	cur, err := src.Start(ctx, SyncRootRef{AccountID: acc})
	if err != nil {
		t.Fatalf("Start 失败: %v", err)
	}
	total, cur2 := consumeAll(ctx, t, src, cur)
	if len(total.Added) != 7 || len(total.Modified) != 0 || len(total.Removed) != 0 {
		t.Fatalf("首次应全量新增 7 条: added=%d modified=%d removed=%d",
			len(total.Added), len(total.Modified), len(total.Removed))
	}
	if total.Truncated {
		t.Fatal("默认预算不应截断小树")
	}
	// 完成后游标已推进：LastFullScanAt 落定、Seq 归零。
	if cur2.LastFullScanAt == 0 || cur2.Seq != 0 {
		t.Fatalf("全量完成后游标未正确落盘: %+v", cur2)
	}
}

// TestSnapshotIncrementalSingleChange §6.6 must-pass 第 1 条后半：
// 首次全量 → 改 1 个文件 → 二次增量只返回 1 条变化。
func TestSnapshotIncrementalSingleChange(t *testing.T) {
	ctx := context.Background()
	const acc = "acc-1"
	idx, lst, src := newEnv(t)
	tree := stdTree()

	// 第一轮：全量（游标串行——引擎的游标持久化语义）。
	cur1, _ := src.Start(ctx, SyncRootRef{AccountID: acc})
	_, curAfter := consumeAll(ctx, t, src, cur1)

	// 引擎侧：应用批次后基线落库（指纹 rev-2）。
	syncBaseline(idx, acc, tree, 2)

	// 云端变更：只改 docs/d1.txt 的大小。
	tree["docs/d1.txt"] = file("d1.txt", 999)
	lst.dirs = groupByDir(tree)

	total, _ := consumeAll(ctx, t, src, curAfter)

	if len(total.Added) != 0 || len(total.Removed) != 0 {
		t.Fatalf("只改 1 文件不应产生新增/删除: %+v", total)
	}
	if len(total.Modified) != 1 || total.Modified[0].Entry.Name != "d1.txt" ||
		total.Modified[0].Entry.Size != 999 || total.Modified[0].Rel != "docs/d1.txt" {
		t.Fatalf("二次增量应只含 1 条 modified(docs/d1.txt): %+v", total.Modified)
	}
}

// TestSnapshotEquivalenceWithFullDiff 语义等价核心断言（§6.6.1 等价性表）：
// 同一变更集下，增量分支合并批次 == 全量差分参照（DiffFull）== 测试手算期望。
func TestSnapshotEquivalenceWithFullDiff(t *testing.T) {
	ctx := context.Background()
	const acc = "acc-1"
	idx, lst, src := newEnv(t)
	tree := stdTree()

	cur1, _ := src.Start(ctx, SyncRootRef{AccountID: acc})
	_, curAfter := consumeAll(ctx, t, src, cur1)
	syncBaseline(idx, acc, tree, 2)

	// 云端变更集：+新增、+改、+删各若干，分布在多个目录。
	tree["new-root.txt"] = file("new-root.txt", 1)
	tree["docs/new-doc.txt"] = file("new-doc.txt", 2)
	tree["b.txt"] = file("b.txt", 500)
	tree["docs/sub/s1"] = file("s1", 800)
	delete(tree, "a.txt")
	delete(tree, "docs/d1.txt")
	lst.dirs = groupByDir(tree)

	want := map[string]string{
		"a.txt":            "removed",
		"docs/d1.txt":      "removed",
		"b.txt":            "modified",
		"docs/sub/s1":      "modified",
		"new-root.txt":     "added",
		"docs/new-doc.txt": "added",
	}

	// 增量分支（游标串行）。
	incremental, _ := consumeAll(ctx, t, src, curAfter)

	// 全量参照（无短路，DiffFull）。
	full, err := src.DiffFull(ctx, SyncRootRef{AccountID: acc}, model.DeltaBudget{})
	if err != nil {
		t.Fatalf("DiffFull 失败: %v", err)
	}

	if incSet := batchKeySet(incremental); !eqSets(incSet, want) {
		t.Fatalf("增量结果与手算期望不一致: got=%v want=%v", incSet, want)
	}
	if incSet, fullSet := batchKeySet(incremental), batchKeySet(full); !eqSets(incSet, fullSet) {
		t.Fatalf("增量分支与全量参照不一致: inc=%v full=%v", incSet, fullSet)
	}
}

// TestSnapshotTruncatedResume §6.6 退化路径第 2 条：DeltaBudget 保护。
// MaxItems=1 逐条续拉，最终合并批次必须与一次性全量等价，且无重复条目。
func TestSnapshotTruncatedResume(t *testing.T) {
	ctx := context.Background()
	const acc = "acc-1"
	_, _, src := newEnv(t)

	// 整批全量参照（默认预算）。
	reference, err := src.DiffFull(ctx, SyncRootRef{AccountID: acc}, model.DeltaBudget{})
	if err != nil {
		t.Fatalf("DiffFull 失败: %v", err)
	}

	// MaxItems=1 续拉。
	cur, _ := src.Start(ctx, SyncRootRef{AccountID: acc})
	var total Batch
	seen := map[string]int{}
	rounds := 0
	for {
		b, next, err := src.Next(ctx, cur, model.DeltaBudget{MaxItems: 1})
		if err != nil {
			t.Fatalf("Next 失败: %v", err)
		}
		for _, c := range b.Added {
			seen[c.Rel]++
			total.Added = append(total.Added, c)
		}
		for _, c := range b.Modified {
			seen[c.Rel]++
			total.Modified = append(total.Modified, c)
		}
		for _, rel := range b.Removed {
			seen[rel]++
			total.Removed = append(total.Removed, rel)
		}
		cur = next
		rounds++
		if !b.Truncated {
			break
		}
		if rounds > 100 {
			t.Fatal("续拉不收敛：Truncated 超 100 轮")
		}
	}
	for k, n := range seen {
		if n > 1 {
			t.Fatalf("条目 %s 被重复处理 %d 次（续拉不得重复）", k, n)
		}
	}
	if rounds < 7 {
		t.Fatalf("MaxItems=1 应至少续拉 7 轮，实际 %d（预算保护未生效）", rounds)
	}
	if !eqSets(batchKeySet(total), batchKeySet(reference)) {
		t.Fatalf("分批续拉与整批全量不等价: resume=%v ref=%v", batchKeySet(total), batchKeySet(reference))
	}
}

// TestSnapshotDirEtagShortCircuit §6.6 退化路径第 1 条：dir_etag 短路。
// 根目录指纹变更（子项被改的真实语义）、其余目录指纹不变 →
// 只有根目录发起列举请求（1 次 List），docs/sub/empty 全部短路。
func TestSnapshotDirEtagShortCircuit(t *testing.T) {
	ctx := context.Background()
	const acc = "acc-1"
	idx, lst, src := newEnv(t)
	tree := stdTree()

	cur1, _ := src.Start(ctx, SyncRootRef{AccountID: acc})
	_, curAfter := consumeAll(ctx, t, src, cur1)
	syncBaseline(idx, acc, tree, 2)

	// probe 读基线指纹表；子项变更 → 根指纹换代（rev-3），其余目录保持 rev-2。
	probe := probeIndex{
		"":         "rev-3",
		"docs":     "rev-2",
		"docs/sub": "rev-2",
		"empty":    "rev-2",
	}
	src.SetDirProber(probe)

	// 只改根下 a.txt。
	tree["a.txt"] = file("a.txt", 42)
	lst.dirs = groupByDir(tree)

	before := lst.list.Load()
	total, _ := consumeAll(ctx, t, src, curAfter)
	after := lst.list.Load()

	if len(total.Modified) != 1 || total.Modified[0].Entry.Name != "a.txt" {
		t.Fatalf("应只有 1 条 modified(a.txt): %+v", total)
	}
	if n := after - before; n != 1 {
		t.Fatalf("短路应只列举根目录 1 次，实际 %d 次", n)
	}
}

// TestSnapshotDriftFallback 漏判兜底：云端"目录指纹未变但子项被改"的静默漏判
// 由策略触发的全量校验修正，且 Drifts 计数 +1（sync.delta_snapshot_drift）。
func TestSnapshotDriftFallback(t *testing.T) {
	ctx := context.Background()
	const acc = "acc-1"
	idx, lst, src := newEnv(t)
	tree := stdTree()
	// 每 2 次增量强制一次全量（让兜底在本测试内触发）。
	src.SetFullScanPolicy(7*24*time.Hour, 2)

	cur1, _ := src.Start(ctx, SyncRootRef{AccountID: acc})
	_, curAfter := consumeAll(ctx, t, src, cur1) // 全量，Seq=0
	syncBaseline(idx, acc, tree, 2)

	// 注入探测：所有目录指纹均为基线值 rev-2（真实实现=驱动 Stat）。
	src.SetDirProber(probeIndex{
		"":         "rev-2",
		"docs":     "rev-2",
		"docs/sub": "rev-2",
		"empty":    "rev-2",
	})

	// 静默漏判：docs/sub/s1 内容变化，但 docs/sub 的目录指纹不变（rev-2 不动）。
	tree["docs/sub/s1"] = file("s1", 9999)
	lst.dirs = groupByDir(tree)

	// 增量第 1 轮：短路认为 docs/sub 未变 → 零变更（构造漏判成功）。
	b1, cur2 := consumeAll(ctx, t, src, curAfter)
	if !b1.IsEmpty() {
		t.Fatalf("指纹未变时应零变更（构造漏判场景失败）: %+v", b1)
	}
	// 增量第 2 轮（Seq=1，仍未达 N=2）：依然零变更。
	b2, cur3 := consumeAll(ctx, t, src, cur2)
	if !b2.IsEmpty() {
		t.Fatalf("第 2 轮增量仍应零变更: %+v", b2)
	}
	// 第 3 轮（Seq=2 达到 fullScanEveryN=2）→ 强制全量兜底：必须抓到 s1。
	b3, _ := consumeAll(ctx, t, src, cur3)
	if len(b3.Modified) != 1 || b3.Modified[0].Rel != "docs/sub/s1" || b3.Modified[0].Entry.Size != 9999 {
		t.Fatalf("全量兜底应抓到静默漏判: %+v", b3)
	}
	if src.Drifts() != 1 {
		t.Fatalf("漏判计数应为 1，实际 %d", src.Drifts())
	}
}

// TestSnapshotMidFailureFallsBackToFull §6.6 must-pass：中途失败（云端 500）→
// 调用方降级全量 List 比对，结果与增量一致（差分测试）。
func TestSnapshotMidFailureFallsBackToFull(t *testing.T) {
	ctx := context.Background()
	const acc = "acc-1"
	idx, lst, src := newEnv(t)
	tree := stdTree()

	cur1, _ := src.Start(ctx, SyncRootRef{AccountID: acc})
	_, curAfter := consumeAll(ctx, t, src, cur1)
	syncBaseline(idx, acc, tree, 2)

	// 变更集。
	tree["b.txt"] = file("b.txt", 777)
	delete(tree, "docs/d1.txt")
	tree["docs/new.txt"] = file("new.txt", 5)
	lst.dirs = groupByDir(tree)
	want := map[string]string{
		"b.txt":        "modified",
		"docs/d1.txt":  "removed",
		"docs/new.txt": "added",
	}

	// 增量中途失败：全局第 5 次 List 起报 500（第 1 轮已用掉 4 次）。
	lst.failOn = 5
	_, _, err := src.Next(ctx, curAfter, model.DeltaBudget{})
	if err == nil {
		t.Fatal("注入故障后增量必须报错（由调用方降级）")
	}
	lst.failOn = 0

	// 降级：全量差分。结果必须与期望一致。
	fallback, err := src.DiffFull(ctx, SyncRootRef{AccountID: acc}, model.DeltaBudget{})
	if err != nil {
		t.Fatalf("降级全量失败: %v", err)
	}
	if !eqSets(batchKeySet(fallback), want) {
		t.Fatalf("降级全量与期望不一致: got=%v want=%v", batchKeySet(fallback), want)
	}
}
