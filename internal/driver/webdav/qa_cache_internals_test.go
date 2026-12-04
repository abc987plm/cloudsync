// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_cache_internals_test.go —— QA 取证：目录枚举缓存（cache.go）的写后失效 / 容量 / 错误 / 并发。
//
// 覆盖工程师自测（cachelist_test.go）没覆盖或覆盖不足的点：
//  1. Move **源父目录与目标父目录都要失效**（只失效一个是缺陷，工程师原文特意点名）；
//  2. Copy / Mkdir 的失效；
//  3. 错误响应不得入缓存（否则 30s 内一直返回空目录）；
//  4. 容量上限真的封顶（listCacheMaxDirs=64 / listCacheMaxEntries=100000，不 OOM）；
//  5. reset() 不 Broadcast 时，cond.Wait() 的 goroutine 不会永久等待（主理人疑点二）。
//
// 本文件使用 cache.go 的新内部符号（dirListCache/cacheOff 等），
// 故「修前」取证时需临时移开（修前无这些符号，会编译不过）。
package webdav

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// failFlag 是一个可被测试开关的阀门（Init/Probe 期间的 Depth:1 不受影响，
// 测试在 newDriverFor 之后再 arm，只让被测的那次 List 失败）。
type failFlag struct {
	mu   sync.Mutex
	fail bool
}

func (c *failFlag) set(v bool) { c.mu.Lock(); c.fail = v; c.mu.Unlock() }
func (c *failFlag) should() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fail
}

// withPROPFINDFailDepth1 在 ctl 置位时让所有 Depth:1 PROPFIND 返回指定状态码。
// 用可开关而非「失败一次」：Init/Probe 自身会发 Depth:1（probe.go:64），
// 「第一次」会被探活吃掉，导致被测的 List 反而成功——关阀门才能精确只打被测那次。
func withPROPFINDFailDepth1(ctl *failFlag, code int) fixtureOption {
	return func(next http.Handler, _ *fixture) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PROPFIND" && strings.TrimSpace(r.Header.Get("Depth")) == "1" && ctl.should() {
				w.WriteHeader(code)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// TestQA_CacheMoveInvalidatesBothParents 锁 Move 的双父目录失效：
// 先分别缓存 src 与 dst 两个目录，再跨目录 Move，两个目录都必须立即反映变化。
func TestQA_CacheMoveInvalidatesBothParents(t *testing.T) {
	f := newFixture(t)
	if err := mkdirAllLocal(f.dir, "a"); err != nil {
		t.Fatal(err)
	}
	if err := mkdirAllLocal(f.dir, "b"); err != nil {
		t.Fatal(err)
	}
	f.seedFile(t, "a/f.txt", []byte("hello"))
	d := newDriverFor(t, f)
	ctx := context.Background()

	// 两个目录都先建立缓存（各一次 PROPFIND）。
	if r, err := d.List(ctx, pathOf("a"), model.Page{}); err != nil || len(r.Entries) != 1 {
		t.Fatalf("预缓存 a 失败: entries=%v err=%v", r, err)
	}
	if r, err := d.List(ctx, pathOf("b"), model.Page{}); err != nil || len(r.Entries) != 0 {
		t.Fatalf("预缓存 b 失败: entries=%v err=%v", r, err)
	}

	if err := d.Move(ctx, pathOf("a", "f.txt"), pathOf("b", "g.txt")); err != nil {
		t.Fatalf("Move 失败: %v", err)
	}

	// 源父目录：不得再看到 f.txt。
	ra, err := d.List(ctx, pathOf("a"), model.Page{})
	if err != nil {
		t.Fatalf("Move 后 List a 失败: %v", err)
	}
	if len(ra.Entries) != 0 {
		t.Fatalf("Move 后源目录 a 仍返回 %d 条（源父目录缓存未失效）: %+v", len(ra.Entries), ra.Entries)
	}
	// 目标父目录：必须立刻看到 g.txt。
	rb, err := d.List(ctx, pathOf("b"), model.Page{})
	if err != nil {
		t.Fatalf("Move 后 List b 失败: %v", err)
	}
	if len(rb.Entries) != 1 || rb.Entries[0].Name != "g.txt" {
		t.Fatalf("Move 后目标目录 b 应看到 g.txt，实际 %+v（目标父目录缓存未失效）", rb.Entries)
	}
}

// TestQA_CacheCopyAndMkdirInvalidate 锁 Copy 与 Mkdir 的写后失效。
func TestQA_CacheCopyAndMkdirInvalidate(t *testing.T) {
	f := newFixture(t)
	if err := mkdirAllLocal(f.dir, "src"); err != nil {
		t.Fatal(err)
	}
	if err := mkdirAllLocal(f.dir, "dst"); err != nil {
		t.Fatal(err)
	}
	f.seedFile(t, "src/f.txt", []byte("data"))
	f.seedFile(t, "rootonly.txt", []byte("r"))
	d := newDriverFor(t, f)
	ctx := context.Background()

	// 预缓存 root 与 dst。
	if _, err := d.List(ctx, pathOf(), model.Page{}); err != nil {
		t.Fatalf("预缓存 root: %v", err)
	}
	if _, err := d.List(ctx, pathOf("dst"), model.Page{}); err != nil {
		t.Fatalf("预缓存 dst: %v", err)
	}

	// Copy 目标目录必须立即看到新文件。
	if err := d.Copy(ctx, pathOf("src", "f.txt"), pathOf("dst", "copied.txt")); err != nil {
		t.Fatalf("Copy 失败: %v", err)
	}
	rd, err := d.List(ctx, pathOf("dst"), model.Page{})
	if err != nil {
		t.Fatalf("Copy 后 List dst: %v", err)
	}
	if len(rd.Entries) != 1 || rd.Entries[0].Name != "copied.txt" {
		t.Fatalf("Copy 后目标目录应看到 copied.txt，实际 %+v（Copy 目标缓存未失效）", rd.Entries)
	}

	// Mkdir 父目录必须立即看到新目录。
	if _, err := d.Mkdir(ctx, pathOf(), "newdir"); err != nil {
		t.Fatalf("Mkdir 失败: %v", err)
	}
	rr, err := d.List(ctx, pathOf(), model.Page{})
	if err != nil {
		t.Fatalf("Mkdir 后 List root: %v", err)
	}
	found := false
	for _, e := range rr.Entries {
		if e.Name == "newdir" && e.IsDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("Mkdir 后父目录 root 应看到 newdir，实际 %+v（Mkdir 父缓存未失效）", rr.Entries)
	}
}

// TestQA_CacheErrorNotCached 锁「错误响应不得入缓存」：
// 首次 PROPFIND 500 → List 报错；随后服务端恢复，List 必须重新抓取并看到真实内容，
// 而不是返回一个被缓存的空目录（否则 30s 内一直空）。
func TestQA_CacheErrorNotCached(t *testing.T) {
	ctl := &failFlag{}
	f := newFixture(t, withPROPFINDFailDepth1(ctl, http.StatusInternalServerError))
	f.seedFile(t, "appeared.txt", []byte("x"))
	d := newDriverFor(t, f)
	ctx := context.Background()

	ctl.set(true) // Init/Probe 已过；只让被测的这次 List 失败
	if _, err := d.List(ctx, pathOf(), model.Page{}); err == nil {
		t.Fatal("首次 PROPFIND 500 时 List 应报错")
	}
	// 错误不得留下缓存条目。
	d.listCache.mu.Lock()
	_, cached := d.listCache.dirs[""]
	d.listCache.mu.Unlock()
	if cached {
		t.Fatal("错误响应后根目录仍被写入缓存（会 30s 返回假空目录）")
	}
	// 服务端恢复后应重新抓取，看到真实文件。
	ctl.set(false)
	res, err := d.List(ctx, pathOf(), model.Page{})
	if err != nil {
		t.Fatalf("恢复后 List 失败: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Name != "appeared.txt" {
		t.Fatalf("错误后恢复应重新抓取看到 appeared.txt，实际 %+v", res.Entries)
	}
}

// TestQA_CacheDirCountCap 锁目录数上限：缓存目录数不得超过 listCacheMaxDirs。
func TestQA_CacheDirCountCap(t *testing.T) {
	f := newFixture(t, withGeneratedListing(1))
	d := newDriverFor(t, f)
	ctx := context.Background()
	// 大量不同目录（每目录 1 条）灌入，超限后 LRU 淘汰。
	for i := 0; i < 100; i++ {
		if _, err := d.List(ctx, pathOf(fmt.Sprintf("d%03d", i)), model.Page{Limit: 10}); err != nil {
			t.Fatalf("List d%03d 失败: %v", i, err)
		}
	}
	d.listCache.mu.Lock()
	dirs, total := d.listCache.lru.Len(), d.listCache.total
	d.listCache.mu.Unlock()
	t.Logf("灌入 100 个目录后：缓存目录数=%d（上限 %d），条目总数=%d", dirs, listCacheMaxDirs, total)
	if dirs > listCacheMaxDirs {
		t.Fatalf("缓存目录数 %d 超过上限 %d", dirs, listCacheMaxDirs)
	}
	if total > listCacheMaxEntries {
		t.Fatalf("缓存条目 %d 超过上限 %d", total, listCacheMaxEntries)
	}
}

// TestQA_CacheEntryCountCap 锁条目总数上限：3 个 4 万条目录 = 12 万 > 10 万，
// 必须 LRU 淘汰把条目压回上限内，而不是无界增长。
func TestQA_CacheEntryCountCap(t *testing.T) {
	const per = 40000
	f := newFixture(t, withGeneratedListing(per))
	d := newDriverFor(t, f)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := d.List(ctx, pathOf(fmt.Sprintf("big%d", i)), model.Page{Limit: 10}); err != nil {
			t.Fatalf("List big%d 失败: %v", i, err)
		}
		d.listCache.mu.Lock()
		total := d.listCache.total
		d.listCache.mu.Unlock()
		t.Logf("灌入第 %d 个 4 万条目录后：条目总数=%d（上限 %d）", i+1, total, listCacheMaxEntries)
	}
	d.listCache.mu.Lock()
	total, dirs := d.listCache.total, d.listCache.lru.Len()
	d.listCache.mu.Unlock()
	if total > listCacheMaxEntries {
		t.Fatalf("条目总数 %d 超过上限 %d（未封顶，内存无界增长风险）", total, listCacheMaxEntries)
	}
	if dirs > listCacheMaxDirs {
		t.Fatalf("目录数 %d 超过上限 %d", dirs, listCacheMaxDirs)
	}
}

// TestQA_CacheResetDuringFlightNoDeadlock 独立确认主理人疑点二：
// reset() 清空 fetching 却**不** Broadcast，是否会让 cond.Wait() 的等待者永久阻塞？
//
// 构造：G1 成为抓取者并阻塞在 fetch；G2 命中 fetching 进入 cond.Wait；随即 reset()；
// 再放行 G1。若等待者能被 G1 抓取完成后的 Broadcast 唤醒，则两者都在超时内返回 → 安全。
func TestQA_CacheResetDuringFlightNoDeadlock(t *testing.T) {
	c := newDirListCache()
	t0 := time.Unix(1_700_000_000, 0)
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	fetch := func() ([]model.CloudEntry, error) {
		startOnce.Do(func() { close(started) })
		<-release
		return []model.CloudEntry{{Name: "x"}}, nil
	}

	done1 := make(chan error, 1)
	go func() { _, e := c.get("k", func() time.Time { return t0 }, fetch); done1 <- e }()
	<-started // G1 已成为抓取者并阻塞

	done2 := make(chan error, 1)
	go func() { _, e := c.get("k", func() time.Time { return t0 }, fetch); done2 <- e }()
	// 给 G2 时间进入 cond.Wait（拿到锁、看到 fetching[k]=true 后 Wait）。
	time.Sleep(80 * time.Millisecond)

	c.reset() // 关键：清空 fetching 但不 Broadcast
	close(release)

	for i, ch := range []chan error{done1, done2} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("goroutine G%d 在 reset() 期间永久阻塞（reset 未 Broadcast 导致死等）", i+1)
		}
	}
}

// TestCacheFetchedAtUsesCompletionTime 是 KNOWN-1 的回归守卫（原为取证用例，已修后翻转）。
//
// 退化场景：单次抓取耗时 T > TTL（超大目录 / 慢链路）。若 fetchedAt 取 List **入口**
// 时刻，条目写进缓存时就已过期 → 后续每次 List 都重抓，缓存恰好对最需要它的目录失效。
// 正确语义：fetchedAt 取**抓取完成**时刻，条目从写入选起仍有完整 TTL。
//
// 这里用可推进的时钟确定性复现：fetch 执行期间把时钟推进到 t0+TTL+5s，
// 断言（1）fetchedAt 等于完成时刻而非 t0；（2）紧接着的一次 List 直接命中、不再抓取。
func TestCacheFetchedAtUsesCompletionTime(t *testing.T) {
	c := newDirListCache()
	t0 := time.Unix(1_700_000_000, 0)
	fetchCount := 0
	now := t0
	clock := func() time.Time { return now }
	fetch := func() ([]model.CloudEntry, error) {
		fetchCount++
		// 模拟这次抓取耗时 > TTL：抓取结束时真实时钟已前进到 t0+TTL+5s。
		now = t0.Add(listCacheTTL + 5*time.Second)
		return []model.CloudEntry{{Name: "x"}}, nil
	}

	if _, err := c.get("k", clock, fetch); err != nil {
		t.Fatalf("首次 get: %v", err)
	}
	wantFetchedAt := t0.Add(listCacheTTL + 5*time.Second)
	c.mu.Lock()
	fetchedAt := c.dirs["k"].fetchedAt
	c.mu.Unlock()
	if !fetchedAt.Equal(wantFetchedAt) {
		t.Fatalf("fetchedAt=%v，期望等于抓取完成时刻 %v（若为 %v 说明退回用入口时刻）", fetchedAt, wantFetchedAt, t0)
	}
	// 第二次：以"当前真实时间"（=完成时刻）读，now-fetchedAt=0<TTL → 命中，不再抓取。
	if _, err := c.get("k", clock, fetch); err != nil {
		t.Fatalf("二次 get: %v", err)
	}
	if fetchCount != 1 {
		t.Fatalf("fetch 次数=%d，期望 1（抓取耗时>TTL 时也应命中缓存，否则每次 Readdir 都重抓）", fetchCount)
	}
}

// TestQA_StreamingParseMemoryBounded 佐证「流式解析不整段入内存」：
// 把 40000 条 multistatus 通过 io.Pipe **边写边读**地喂给 parseMultiStatusStream。
// 结合结构性事实（xml.Decoder 逐 Token/DecodeElement，无 io.ReadAll、cappedReader 128MB 封顶）
// 说明内存只与"结果集 + 单条"相关。硬阈值受 GC 抖动影响，故只记录、只断言条目数。
func TestQA_StreamingParseMemoryBounded(t *testing.T) {
	const n = 40000
	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		tpl := `<D:response><D:href>/f%05d.txt</D:href><D:propstat><D:prop>` +
			`<D:displayname>f%05d.txt</D:displayname><D:resourcetype/>` +
			`<D:getcontentlength>1024</D:getcontentlength><D:getetag>"etag"</D:getetag>` +
			`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`
		_, _ = io.WriteString(pw, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
		for i := 0; i < n; i++ {
			_, _ = fmt.Fprintf(pw, tpl, i, i)
		}
		_, _ = io.WriteString(pw, `</D:multistatus>`)
	}()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	ms, err := parseMultiStatusStream(pr)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("流式解析 40000 条失败: %v", err)
	}
	if len(ms.Responses) != n {
		t.Fatalf("解析出 %d 条，期望 %d", len(ms.Responses), n)
	}
	heapDeltaMB := (int64(after.HeapAlloc) - int64(before.HeapAlloc)) >> 20
	t.Logf("流式解析 %d 条：解析前后 HeapAlloc 增量≈%d MB（响应体≈20MB；整段 io.ReadAll 需额外约 20MB raw buffer）", n, heapDeltaMB)
}
