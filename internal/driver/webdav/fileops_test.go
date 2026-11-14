// 本文件覆盖 WebDAV 的元数据与结构变更（T-05 验收项 1、2）。
//
// 两个降级用例是本文件的重点：MOVE→COPY+DELETE 与 COPY→GET+PUT。
// 它们不只是"能跑通"，还必须证明"降级真的发生了"（数请求）且"能力位被翻转"
// （上层据此在 API 响应里标 degraded=true）。

package webdav

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// TestFullChain 覆盖验收项 1：列目录/上传/下载/重命名/删除/建目录全链路。
func TestFullChain(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()

	// ① Mkdir
	dirEnt, err := d.Mkdir(ctx, pathOf(), "docs")
	if err != nil {
		t.Fatalf("Mkdir 失败: %v", err)
	}
	if !dirEnt.IsDir || dirEnt.Name != "docs" {
		t.Fatalf("Mkdir 返回的条目不对: %+v", dirEnt)
	}
	if !f.exists("docs") {
		t.Fatal("服务端未创建目录 docs")
	}
	// 重复建同名目录必须是 CLOUD_CONFLICT 而不是"静默成功"。
	if _, err := d.Mkdir(ctx, pathOf(), "docs"); codeOf(err) != model.CodeCloudConflict {
		t.Fatalf("重复 Mkdir 应返回 CLOUD_CONFLICT，实际 %v", err)
	}

	// ② Upload（文件名含空格 / # / & ，验证 URL 编码链）
	const name = "a b#c&d.txt"
	content := []byte("hello webdav 你好")
	filePath := pathOf("docs", name)
	upEnt := uploadBytes(t, d, filePath, content)
	if upEnt.Size != int64(len(content)) || !upEnt.SizeKnown {
		t.Fatalf("上传条目大小不对: %+v", upEnt)
	}
	if !f.exists("docs/" + name) {
		t.Fatalf("服务端未出现文件 %q（URL 编码可能错了）", name)
	}
	if got := f.readFile(t, "docs/"+name); !bytes.Equal(got, content) {
		t.Fatalf("服务端内容不符: %q", got)
	}

	// ③ List
	res, err := d.List(ctx, pathOf("docs"), model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("docs 下应有 1 个条目，实际 %d（%+v）", len(res.Entries), res.Entries)
	}
	if res.Entries[0].Name != name {
		t.Fatalf("条目名 = %q，期望 %q", res.Entries[0].Name, name)
	}
	if res.Total != 1 {
		t.Fatalf("Total = %d，期望 1", res.Total)
	}

	// ④ Download
	if got := downloadBytes(t, d, filePath); !bytes.Equal(got, content) {
		t.Fatalf("下载内容不符: %q", got)
	}

	// ⑤ Stat
	st, err := d.Stat(ctx, filePath)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if st.IsDir || st.Size != int64(len(content)) {
		t.Fatalf("Stat 结果不对: %+v", st)
	}
	// Stat 不存在的路径必须 404。
	if _, err := d.Stat(ctx, pathOf("docs", "nope.txt")); codeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("Stat 不存在应返回 CLOUD_NOT_FOUND，实际 %v", err)
	}

	// ⑥ Rename（同目录 MOVE）
	renamed := pathOf("docs", "b.txt")
	if err := d.Move(ctx, filePath, renamed); err != nil {
		t.Fatalf("Move 失败: %v", err)
	}
	if f.exists("docs/" + name) {
		t.Fatal("重命名后旧文件仍存在")
	}
	if got := f.readFile(t, "docs/b.txt"); !bytes.Equal(got, content) {
		t.Fatalf("重命名后内容不符: %q", got)
	}

	// ⑦ Copy
	copied := pathOf("docs", "c.txt")
	if err := d.Copy(ctx, renamed, copied); err != nil {
		t.Fatalf("Copy 失败: %v", err)
	}
	if got := f.readFile(t, "docs/c.txt"); !bytes.Equal(got, content) {
		t.Fatalf("复制后内容不符: %q", got)
	}

	// ⑧ Delete（幂等：删两次都成功）
	if err := d.Delete(ctx, renamed, driver.DeleteOptions{}); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	if err := d.Delete(ctx, renamed, driver.DeleteOptions{}); err != nil {
		t.Fatalf("重复 Delete 应幂等成功: %v", err)
	}
	if f.exists("docs/b.txt") {
		t.Fatal("删除后文件仍存在")
	}

	// ⑨ 空目录列表
	if err := d.Delete(ctx, copied, driver.DeleteOptions{}); err != nil {
		t.Fatalf("Delete copied 失败: %v", err)
	}
	res, err = d.List(ctx, pathOf("docs"), model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(res.Entries) != 0 {
		t.Fatalf("docs 应为空，实际 %d 条", len(res.Entries))
	}

	// ⑩ Delta 必须是 ErrUnsupported（上层据此退化全量扫描）
	if _, err := d.Delta(ctx, model.DeltaCursor{}, model.DeltaBudget{}); !isUnsupportedErr(err) {
		t.Fatalf("Delta 应返回 DRIVER_UNSUPPORTED，实际 %v", err)
	}
}

// isUnsupportedErr 判断是否为"驱动不支持"。
func isUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	return codeOf(err) == model.CodeDriverUnsupported
}

// TestListCursorPagination 保护"游标分页不重不漏"。
func TestListCursorPagination(t *testing.T) {
	f := newFixture(t)
	if err := mkdirAllLocal(f.dir, "d1"); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	for i := 1; i <= 6; i++ {
		f.seedFile(t, fmt.Sprintf("f%d.txt", i), []byte("x"))
	}
	d := newDriverFor(t, f)

	seen := make([]string, 0, 8)
	cursor := ""
	pages := 0
	for {
		res, err := d.List(context.Background(), pathOf(), model.Page{Cursor: cursor, Limit: 3})
		if err != nil {
			t.Fatalf("List 失败: %v", err)
		}
		pages++
		for _, e := range res.Entries {
			seen = append(seen, e.Name)
		}
		if !res.HasMore {
			if res.NextCursor != "" {
				t.Fatal("没有下一页时 NextCursor 必须为空")
			}
			break
		}
		if res.NextCursor == cursor {
			t.Fatal("游标未前进，会导致死循环")
		}
		cursor = res.NextCursor
		if pages > 10 {
			t.Fatal("分页次数异常，可能游标比较有误")
		}
	}
	if pages != 3 {
		t.Fatalf("7 条 / 每页 3 条应为 3 页，实际 %d 页", pages)
	}
	want := []string{"d1", "f1.txt", "f2.txt", "f3.txt", "f4.txt", "f5.txt", "f6.txt"}
	if len(seen) != len(want) {
		t.Fatalf("共取到 %d 条，期望 %d 条: %v", len(seen), len(want), seen)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("第 %d 条 = %q，期望 %q（全序应为 %v）", i, seen[i], want[i], want)
		}
	}
}

// TestMoveFallsBackToCopyDelete 覆盖验收项 2：MOVE 405 → 自动 COPY+DELETE，且标降级。
func TestMoveFallsBackToCopyDelete(t *testing.T) {
	f := newFixture(t, withMOVE405())
	d := newDriverFor(t, f)
	ctx := context.Background()

	content := []byte("payload-for-move")
	uploadBytes(t, d, pathOf("a.txt"), content)

	if err := d.Move(ctx, pathOf("a.txt"), pathOf("b.txt")); err != nil {
		t.Fatalf("MOVE 不支持时 Move 应自动降级成功，实际 %v", err)
	}
	if f.exists("a.txt") {
		t.Fatal("降级移动后源文件仍存在")
	}
	if got := f.readFile(t, "b.txt"); !bytes.Equal(got, content) {
		t.Fatalf("降级移动后内容不符: %q", got)
	}

	// 降级必须"看得见"：请求计数证明走了 COPY+DELETE。
	if n := f.count("MOVE"); n != 1 {
		t.Fatalf("应只尝试 1 次 MOVE（不重试非幂等方法），实际 %d", n)
	}
	if n := f.count("COPY"); n < 1 {
		t.Fatalf("降级路径应发出 COPY，实际 %d 次", n)
	}
	if n := f.count("DELETE"); n < 1 {
		t.Fatalf("降级路径应发出 DELETE，实际 %d 次", n)
	}
	// 能力位必须被翻开：上层据此在 /files/move 响应里标 degraded=true。
	caps := d.Capability()
	if caps.SupportsMove || caps.SupportsRename {
		t.Fatalf("降级后 SupportsMove/SupportsRename 必须为 false: %+v", caps)
	}
	if !hasAspect(d.Degradations(), AspectMove) {
		t.Fatalf("应记录 move 降级，实际 %+v", d.Degradations())
	}

	// 第二次移动直接走降级路径，不再白试一次 MOVE（避免每次都多一次 405）。
	uploadBytes(t, d, pathOf("c.txt"), content)
	if err := d.Move(ctx, pathOf("c.txt"), pathOf("d.txt")); err != nil {
		t.Fatalf("第二次降级移动失败: %v", err)
	}
	if n := f.count("MOVE"); n != 1 {
		t.Fatalf("已知不支持 MOVE 后不应再尝试，MOVE 次数 = %d", n)
	}
}

// TestMoveDirFallback 覆盖目录级降级移动（COPY 递归 + DELETE 递归）。
func TestMoveDirFallback(t *testing.T) {
	f := newFixture(t, withMOVE405())
	d := newDriverFor(t, f)
	ctx := context.Background()

	f.seedFile(t, "src/deep/a.txt", []byte("aaa"))
	f.seedFile(t, "src/b.txt", []byte("bbb"))

	if err := d.Move(ctx, pathOf("src"), pathOf("dst")); err != nil {
		t.Fatalf("目录降级移动失败: %v", err)
	}
	if f.exists("src") {
		t.Fatal("目录降级移动后源目录仍存在")
	}
	if got := f.readFile(t, "dst/deep/a.txt"); !bytes.Equal(got, []byte("aaa")) {
		t.Fatalf("子孙内容不符: %q", got)
	}
	if got := f.readFile(t, "dst/b.txt"); !bytes.Equal(got, []byte("bbb")) {
		t.Fatalf("子内容不符: %q", got)
	}
}

// TestCopyFallbackToGetPut 覆盖"COPY 也不支持"时退化为递归 GET+PUT。
func TestCopyFallbackToGetPut(t *testing.T) {
	f := newFixture(t, withMOVE405(), withCOPY405())
	d := newDriverFor(t, f)
	ctx := context.Background()

	f.seedFile(t, "src/x.txt", []byte("xxx"))
	f.seedFile(t, "src/sub/y.txt", []byte("yyy"))

	// 目录复制：MKCOL + 逐文件 GET/PUT。
	if err := d.Copy(ctx, pathOf("src"), pathOf("bak")); err != nil {
		t.Fatalf("递归复制失败: %v", err)
	}
	if got := f.readFile(t, "bak/x.txt"); !bytes.Equal(got, []byte("xxx")) {
		t.Fatalf("复制内容不符: %q", got)
	}
	if got := f.readFile(t, "bak/sub/y.txt"); !bytes.Equal(got, []byte("yyy")) {
		t.Fatalf("子孙复制内容不符: %q", got)
	}
	if !hasAspect(d.Degradations(), AspectCopy) {
		t.Fatalf("应记录 copy 降级，实际 %+v", d.Degradations())
	}
	if d.Capability().SupportsCopy {
		t.Fatal("降级后 SupportsCopy 必须为 false")
	}

	// 移动在"COPY 与 MOVE 都不支持"的最坏情况下仍必须成功。
	if err := d.Move(ctx, pathOf("bak/x.txt"), pathOf("bak/z.txt")); err != nil {
		t.Fatalf("最坏情况下移动失败: %v", err)
	}
	if got := f.readFile(t, "bak/z.txt"); !bytes.Equal(got, []byte("xxx")) {
		t.Fatalf("最坏情况下内容不符: %q", got)
	}
	if f.exists("bak/x.txt") {
		t.Fatal("最坏情况下源文件仍存在")
	}
}

// TestMoveRejectsInvalid 覆盖移动/复制的参数防护。
func TestMoveRejectsInvalid(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()

	if err := d.Move(ctx, pathOf("a"), pathOf("a")); codeOf(err) != model.CodeParamInvalid {
		t.Fatalf("同源同目标应 PARAM_INVALID，实际 %v", err)
	}
	if err := d.Move(ctx, pathOf("a"), pathOf("a", "b")); codeOf(err) != model.CodeParamMoveIntoSelf {
		t.Fatalf("移动到自身子目录应 PARAM_MOVE_INTO_SELF，实际 %v", err)
	}
	if err := d.Copy(ctx, pathOf("a"), pathOf("a", "b")); codeOf(err) != model.CodeParamMoveIntoSelf {
		t.Fatalf("复制到自身子目录应 PARAM_MOVE_INTO_SELF，实际 %v", err)
	}
	if err := d.Move(ctx, pathOf(), pathOf("x")); codeOf(err) != model.CodeParamInvalid {
		t.Fatalf("移动账号根应 PARAM_INVALID，实际 %v", err)
	}
	// 不存在的源 → CLOUD_NOT_FOUND（不是 500）。
	if err := d.Move(ctx, pathOf("nope"), pathOf("x")); codeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("移动不存在的源应 CLOUD_NOT_FOUND，实际 %v", err)
	}
}

// TestMkdirNameValidation 覆盖名称校验（Windows 非法名必须在驱动侧拦下）。
func TestMkdirNameValidation(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()
	for _, name := range []string{"", ".", "..", "a/b", "a\\b", "a:b", "a?b", "a*b", "CON"} {
		if _, err := d.Mkdir(ctx, pathOf(), name); err == nil {
			t.Fatalf("名称 %q 应被拒绝", name)
		}
	}
}

// TestCloudRelConversion 单测虚拟路径 → 服务端相对路径的换算。
func TestCloudRelConversion(t *testing.T) {
	cases := []struct {
		name string
		p    model.CloudPath
		want string
	}{
		{"账号根", model.CloudPath{RelPath: ""}, ""},
		{"空间根", model.CloudPath{RelPath: "根目录"}, ""},
		{"空间下一层", model.CloudPath{RelPath: "根目录/docs"}, "docs"},
		{"深层", model.CloudPath{RelPath: "根目录/docs/sub"}, "docs/sub"},
		{"用 SpaceRootID 作空间段", model.CloudPath{RelPath: "root/docs"}, "docs"},
		{"无空间段（下层直接拼）", spacePath("docs", "a.txt"), "docs/a.txt"},
		{"转义段被还原", pathOf("a b#c.txt"), "a b#c.txt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := cloudRel(c.p)
			if err != nil {
				t.Fatalf("cloudRel 失败: %v", err)
			}
			if got != c.want {
				t.Fatalf("cloudRel = %q，期望 %q", got, c.want)
			}
		})
	}
}

// TestSortKeyOfOrder 单测列表排序键（目录在前 + 自然序）。
func TestSortKeyOfOrder(t *testing.T) {
	dir := model.CloudEntry{Name: "zzz", IsDir: true}
	file := model.CloudEntry{Name: "aaa", IsDir: false}
	if sortKeyOf(dir) >= sortKeyOf(file) {
		t.Fatal("目录必须排在文件之前")
	}
	if sortKeyOf(model.CloudEntry{Name: "img2"}) >= sortKeyOf(model.CloudEntry{Name: "img10"}) {
		t.Fatal("自然序要求 img2 < img10")
	}
}
