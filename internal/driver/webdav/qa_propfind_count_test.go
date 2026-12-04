// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_propfind_count_test.go —— QA 取证：PROPFIND 请求放大计数的「修前 vs 修后」真实数字。
//
// 刻意只用公开 Driver API + fixture（f.count），**不引用任何新内部符号**，
// 因此这个文件在「修前（stash 掉产品改动）」与「修后」两个世界都能编译，
// 同一份用例在两个世界跑出的 PROPFIND 计数即为真实对比（2 万条：修前 20 → 修后 1）。
//
// 计数发生在 HTTP handler 最外层（fixture.counting 包在 httptest.Server 外），
// 是真实发出的 HTTP 请求数，不是驱动内部自增，杜绝「自报数」。
package webdav

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestQA_PropfindCount20k 翻完 20000 条（1000/页，共 20 页）统计真实 PROPFIND 次数。
//
// 修后（有缓存）：整目录只 1 次全量抓取 → 期望 1。
// 修前（无缓存）：每页各抓一次 → 20 次（用例会红并打印 got，供取证对比）。
func TestQA_PropfindCount20k(t *testing.T) {
	const n = 20000
	f := newFixture(t, withGeneratedListing(n))
	d := newDriverFor(t, f)
	ctx := context.Background()
	base := f.count("PROPFIND") // Init 的 Depth:0 探活

	pages := 0
	seen := 0
	cursor := ""
	for {
		res, err := d.List(ctx, pathOf(), model.Page{Cursor: cursor, Limit: 1000})
		if err != nil {
			t.Fatalf("第 %d 页 List 失败: %v", pages, err)
		}
		seen += len(res.Entries)
		pages++
		if !res.HasMore {
			break
		}
		cursor = res.NextCursor
		if pages > 100 {
			t.Fatalf("翻页未收敛")
		}
	}
	got := f.count("PROPFIND") - base
	t.Logf("20000 条 / 1000 每页：%d 页，累计 %d 条，真实 PROPFIND=%d", pages, seen, got)
	if seen != n {
		t.Fatalf("收集 %d 条，期望 %d", seen, n)
	}
	if got != 1 {
		t.Fatalf("20000 条整目录共 %d 次 PROPFIND，期望 1（修前此处应为 20，即请求放大 20 倍）", got)
	}
}
