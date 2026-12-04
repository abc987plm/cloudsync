// SPDX-License-Identifier: AGPL-3.0-or-later
// largedir_test.go —— 大目录回归：PROPFIND 千条级响应必须能流式解析且不重复抓取。
//
// 修前事实（2026-12-05，主理人实测）：readBody 用 io.LimitReader(16MB) **静默截断**，
// 40000 条（≈18MB）的合法 multistatus 读到一半就停，parseMultiStatus 报「可能是服务器
// 返回了 HTML 错误页」——把"我们自己没读完"误导成"服务端错误页"。
package webdav

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestLargeDir40kStreamsAndPaginates 是 A（流式解析）的主回归。
//
// 断言：40000 条 multistatus 能成功解析、属性正确、整目录翻页拿满且不重不漏。
// 该用例在修前**必须红**（16MB 截断 → 解析失败），修后绿。
func TestLargeDir40kStreamsAndPaginates(t *testing.T) {
	const n = 40000
	f := newFixture(t, withGeneratedListing(n))
	d := newDriverFor(t, f)
	ctx := context.Background()
	base := f.count("PROPFIND") // Init 的 Depth:0 探活不计入下面的大目录断言

	// 单页：总数为全量 40000，页内 1000 条（PageMaxLimit）。
	res, err := d.List(ctx, pathOf(), model.Page{Limit: 1000})
	if err != nil {
		t.Fatalf("40000 条大目录 List 失败（很可能是 PROPFIND 响应被读取上限截断）: %v", err)
	}
	if res.Total != n {
		t.Fatalf("Total = %d，期望全量 %d", res.Total, n)
	}
	if len(res.Entries) != 1000 {
		t.Fatalf("首页条目 = %d，期望 1000", len(res.Entries))
	}
	first := res.Entries[0]
	if first.Name != "f00000.txt" || first.IsDir || !first.SizeKnown || first.Size != 1024 {
		t.Fatalf("首条属性不正确: %+v", first)
	}
	if first.Hash != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("ETag 未解析: %q", first.Hash)
	}

	// 整目录翻页：必须拿满 n 条且不重复（键集游标严格前进）。
	seen := make(map[string]struct{}, n)
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > n/1000+5 {
			t.Fatalf("翻页未收敛：已翻 %d 页、收集 %d 条", pages, len(seen))
		}
		page, err := d.List(ctx, pathOf(), model.Page{Cursor: cursor, Limit: 1000})
		if err != nil {
			t.Fatalf("第 %d 页 List 失败: %v", pages, err)
		}
		for _, e := range page.Entries {
			if _, dup := seen[e.Name]; dup {
				t.Fatalf("条目 %s 重复返回", e.Name)
			}
			seen[e.Name] = struct{}{}
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != n {
		t.Fatalf("翻页收集 %d 条，期望 %d（漏扫/重复）", len(seen), n)
	}
	// 整目录 40 页翻完只应发 1 次 PROPFIND（TTL 内命中）；无缓存时这里是 40 次全量抓取。
	if got := f.count("PROPFIND") - base; got != 1 {
		t.Fatalf("40000 条整目录翻页共 %d 次 PROPFIND，期望 1", got)
	}
}
