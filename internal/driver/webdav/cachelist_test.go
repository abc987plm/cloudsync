// SPDX-License-Identifier: AGPL-3.0-or-later
// cachelist_test.go —— 目录枚举 TTL 缓存的验收用例（请求放大 / TTL / 写后失效 / 语义不变）。
//
// 为什么放在驱动层：缓存是 List 的实现细节，用 fixture 的 PROPFIND 计数就能直接
// 证明"一次 Readdir 只发一次 PROPFIND"，不必绕到 WinFsp 或 API 层。
package webdav

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// collectPages 按每页 limit 翻到底，返回每一页的条目（用于语义比对）。
func collectPages(t *testing.T, d *Driver, dir model.CloudPath, limit int) [][]model.CloudEntry {
	t.Helper()
	out := make([][]model.CloudEntry, 0, 4)
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatalf("翻页未收敛（cursor=%q）", cursor)
		}
		res, err := d.List(context.Background(), dir, model.Page{Cursor: cursor, Limit: limit})
		if err != nil {
			t.Fatalf("List 失败: %v", err)
		}
		out = append(out, res.Entries)
		if !res.HasMore {
			return out
		}
		cursor = res.NextCursor
	}
}

// TestListCacheSinglePROPFINDPerDir 是 B（消重复 PROPFIND）的主用例：
// 同一目录翻 3 页（模拟 Readdir 的 1000/页）只应产生 **1 次** PROPFIND；
// 换一个目录未命中 → 再多 1 次。
// 修前：每页 1 次，共 3 次（放大 3 倍，N 越大越夸张）。
func TestListCacheSinglePROPFINDPerDir(t *testing.T) {
	const n = 3000
	f := newFixture(t, withGeneratedListing(n))
	d := newDriverFor(t, f) // Init 自己会发 1 次 Depth:0 PROPFIND
	base := f.count("PROPFIND")

	pages := collectPages(t, d, pathOf(), 1000)
	if len(pages) != 3 {
		t.Fatalf("3000 条按 1000/页应为 3 页，实际 %d 页", len(pages))
	}
	if got := f.count("PROPFIND") - base; got != 1 {
		t.Fatalf("同目录翻 3 页共发出 %d 次 PROPFIND，期望 1（TTL 内命中）", got)
	}

	// 未命中（另一个目录）必须重新发请求，证明缓存不是"永远返回旧值"。
	if _, err := d.List(context.Background(), pathOf("another"), model.Page{Limit: 10}); err != nil {
		t.Fatalf("另一目录 List 失败: %v", err)
	}
	if got := f.count("PROPFIND") - base; got != 2 {
		t.Fatalf("换目录后累计 PROPFIND = %d，期望 2（未命中要重新抓取）", got)
	}

	// 对照组：绕过缓存（等价于修前"每次 List 都全量 PROPFIND"）→ 3 页 = 3 次请求，
	// 这正是请求被放大的原因；缓存把它压到 1 次。
	d.cacheOff = true
	collectPages(t, d, pathOf("raw"), 1000)
	d.cacheOff = false
	if got := f.count("PROPFIND") - base; got != 5 {
		t.Fatalf("绕过缓存翻 3 页后累计 PROPFIND = %d，期望 5（+3，证明无缓存时每页一次）", got)
	}
}

// TestListCacheTTLExpiry 用注入时钟快进：TTL 内命中、超过 TTL 必须重新 PROPFIND。
func TestListCacheTTLExpiry(t *testing.T) {
	f := newFixture(t, withGeneratedListing(10))
	d := newDriverFor(t, f)
	now := time.Unix(1_700_000_000, 0)
	d.now = func() time.Time { return now }
	base := f.count("PROPFIND")

	listOnce := func() {
		t.Helper()
		if _, err := d.List(context.Background(), pathOf(), model.Page{Limit: 10}); err != nil {
			t.Fatalf("List 失败: %v", err)
		}
	}

	listOnce()
	listOnce()
	if got := f.count("PROPFIND") - base; got != 1 {
		t.Fatalf("TTL 内两次 List 共 %d 次 PROPFIND，期望 1", got)
	}
	now = now.Add(listCacheTTL + time.Second)
	listOnce()
	if got := f.count("PROPFIND") - base; got != 2 {
		t.Fatalf("超过 TTL 后累计 PROPFIND = %d，期望 2（必须重新抓取）", got)
	}
}

// TestListCacheInvalidatedByWrites 锁正确性：写操作成功后缓存必须立即失效，
// 不能靠 TTL 自然过期。覆盖 Put（Upload）与 Delete 两条最常用的路径。
func TestListCacheInvalidatedByWrites(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()

	res, err := d.List(ctx, pathOf(), model.Page{})
	if err != nil {
		t.Fatalf("初始 List 失败: %v", err)
	}
	if len(res.Entries) != 0 {
		t.Fatalf("空目录应返回 0 条，实际 %d", len(res.Entries))
	}

	// 上传后必须马上能看到（上传内部会失效父目录缓存）。
	uploadBytes(t, d, pathOf("fresh.txt"), []byte("hello"))
	res, err = d.List(ctx, pathOf(), model.Page{})
	if err != nil {
		t.Fatalf("上传后 List 失败: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Name != "fresh.txt" {
		t.Fatalf("上传后应看到 fresh.txt，实际 %+v", res.Entries)
	}

	// 删除后必须马上消失。
	if err := d.Delete(ctx, pathOf("fresh.txt"), driver.DeleteOptions{}); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	res, err = d.List(ctx, pathOf(), model.Page{})
	if err != nil {
		t.Fatalf("删除后 List 失败: %v", err)
	}
	if len(res.Entries) != 0 {
		t.Fatalf("删除后应为空，实际 %+v", res.Entries)
	}
}

// TestListCacheSemanticsIdentical 断言"走缓存"与"绕过缓存"的分页结果逐项一致：
// 缓存只应省请求，不应改变排序、游标或 Total 语义。
func TestListCacheSemanticsIdentical(t *testing.T) {
	f := newFixture(t)
	for i := 1; i <= 6; i++ {
		f.seedFile(t, "f"+string(rune('0'+i))+".txt", []byte("x"))
	}
	if err := mkdirAllLocal(f.dir, "dir-a"); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	d := newDriverFor(t, f)

	cached := collectPages(t, d, pathOf(), 3)
	d.cacheOff = true // 测试专用旁路：每次 List 都真实 PROPFIND
	defer func() { d.cacheOff = false }()
	uncached := collectPages(t, d, pathOf(), 3)

	if !reflect.DeepEqual(cached, uncached) {
		t.Fatalf("缓存与绕过缓存的分页结果不一致:\n cached=%+v\n raw=%+v", cached, uncached)
	}
}
