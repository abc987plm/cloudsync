// files_tree_test.go：目录树懒加载与索引搜索的服务层验收（T02 验收点⑥ + R1/R4）。
package service

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// TestTreeChildrenDepth2 覆盖 T02 验收点⑥：`a/{b/{c}}, a/f.txt` 在 depth=2 下
// 返回 4 条（a、b、f.txt、c），且目录节点的 hasChildren 恒为 true（乐观）。
func TestTreeChildrenDepth2(t *testing.T) {
	f := newFilesFixture(t, mock.Options{InitialFiles: []mock.SeedFile{
		{Path: "a/b/c/leaf.txt", Content: []byte("x")},
		{Path: "a/f.txt", Content: []byte("y")},
	}})
	f.account(t, "a1")
	ctx := context.Background()

	res, err := f.svc.TreeChildren(ctx, vpath("a1", ""), 2)
	if err != nil {
		t.Fatalf("TreeChildren 失败: %v", err)
	}
	got := make(map[string]model.TreeNode, len(res.Nodes))
	for _, n := range res.Nodes {
		got[n.Name] = n
	}
	for _, name := range []string{"a", "b", "f.txt", "c"} {
		if _, ok := got[name]; !ok {
			t.Fatalf("depth=2 结果缺 %q：%+v", name, res.Nodes)
		}
	}
	if len(res.Nodes) != 4 {
		t.Fatalf("depth=2 应返回 4 条，实际 %d 条：%+v", len(res.Nodes), res.Nodes)
	}
	if !got["c"].HasChildren {
		t.Fatal("目录节点 hasChildren 必须为 true（乐观）：索引 child_count 不可信")
	}
	if got["f.txt"].IsDir || got["f.txt"].HasChildren {
		t.Fatalf("文件节点不该是目录也不该有子项: %+v", got["f.txt"])
	}
	if got["a"].Path != vpath("a1", "a") {
		t.Fatalf("节点 path = %q，期望完整虚拟路径 %q", got["a"].Path, vpath("a1", "a"))
	}
	// 没有同步盘 → 全部 uncached（这是准确值：盘外条目本来就没有本地内容）。
	for _, n := range res.Nodes {
		if n.CacheState != string(model.CacheUncached) {
			t.Fatalf("盘外条目 cacheState 应为 uncached，实际 %q", n.CacheState)
		}
	}

	// depth=1 只列本层。
	res, err = f.svc.TreeChildren(ctx, vpath("a1", ""), 1)
	if err != nil {
		t.Fatalf("depth=1 失败: %v", err)
	}
	if len(res.Nodes) != 1 || res.Nodes[0].Name != "a" {
		t.Fatalf("depth=1 应只返回 1 条（a），实际 %+v", res.Nodes)
	}
}

// TestTreeChildrenErrors 锁定 tree 的两条前置错误：
// 路径是文件 → PARAM_CLOUD_NOT_DIR（不能返回空树冒充"空目录"）；不存在 → 404。
func TestTreeChildrenErrors(t *testing.T) {
	f := newFilesFixture(t, mock.Options{InitialFiles: []mock.SeedFile{
		{Path: "a/f.txt", Content: []byte("y")},
	}})
	f.account(t, "a1")
	ctx := context.Background()

	if _, err := f.svc.TreeChildren(ctx, vpath("a1", "a/f.txt"), 1); model.CodeOf(err) != model.CodeParamCloudNotDir {
		t.Fatalf("文件路径应报 PARAM_CLOUD_NOT_DIR，实际 %v", err)
	}
	if _, err := f.svc.TreeChildren(ctx, vpath("a1", "nope"), 1); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("不存在路径应报 CLOUD_NOT_FOUND，实际 %v", err)
	}
}

// TestSearchFiles 覆盖 R4 的 scope 三档与响应形状（maxResults 必须回显常量）。
func TestSearchFiles(t *testing.T) {
	f := newFilesFixture(t, mock.Options{})
	accID := f.account(t, "a1")
	ctx := context.Background()
	now := nowFn()

	// 索引是搜索的唯一数据源（tree 走驱动，search 走索引）。
	nodes := []model.Node{
		{AccountID: accID, RelPath: "docs/report-2024.pdf", Name: "report-2024.pdf",
			IsDir: false, Size: 10, SizeKnown: true, Origin: model.OriginCloudScan,
			CreatedAt: now, UpdatedAt: now},
		{AccountID: accID, RelPath: "docs/sub/report-2025.pdf", Name: "report-2025.pdf",
			IsDir: false, Size: 20, SizeKnown: true, Origin: model.OriginCloudScan,
			CreatedAt: now, UpdatedAt: now},
		{AccountID: accID, RelPath: "other.txt", Name: "other.txt",
			IsDir: false, Size: 1, SizeKnown: true, Origin: model.OriginCloudScan,
			CreatedAt: now, UpdatedAt: now},
	}
	if err := f.db.Nodes().UpsertBatch(ctx, nodes); err != nil {
		t.Fatalf("预置索引失败: %v", err)
	}

	// ① scope=account：命中 2 条，Path 是完整虚拟路径。
	res, err := f.svc.SearchFiles(ctx, "REPORT", store.SearchScopeAccount, vpath("a1", ""))
	if err != nil {
		t.Fatalf("账号内搜索失败: %v", err)
	}
	if len(res.Items) != 2 || res.Truncated {
		t.Fatalf("账号内命中 %d 条（truncated=%v），期望 2 条", len(res.Items), res.Truncated)
	}
	if res.MaxResults != sqlite.SearchMaxResults() {
		t.Fatalf("maxResults = %d，期望 %d（必须回显常量）", res.MaxResults, sqlite.SearchMaxResults())
	}
	for _, it := range res.Items {
		if it.Path != "/mock/a1/"+it.RelPath {
			t.Fatalf("搜索结果 path = %q，期望完整虚拟路径 /mock/a1/%s", it.Path, it.RelPath)
		}
	}

	// ② scope=dir：只返回 docs 子树。
	res, err = f.svc.SearchFiles(ctx, "report", store.SearchScopeDir, vpath("a1", "docs"))
	if err != nil {
		t.Fatalf("子树搜索失败: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("docs 子树命中 %d 条，期望 2 条", len(res.Items))
	}
	res, err = f.svc.SearchFiles(ctx, "report", store.SearchScopeDir, vpath("a1", "docs/sub"))
	if err != nil {
		t.Fatalf("子树搜索失败: %v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("docs/sub 子树命中 %d 条，期望 1 条", len(res.Items))
	}

	// ③ scope=all：不需要 path。
	res, err = f.svc.SearchFiles(ctx, "report", store.SearchScopeAll, "")
	if err != nil {
		t.Fatalf("跨账号搜索失败: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("跨账号命中 %d 条，期望 2 条", len(res.Items))
	}

	// ④ 空关键词 / 非法 scope / 缺 path → 400（不静默回落）。
	if _, err := f.svc.SearchFiles(ctx, "   ", store.SearchScopeAll, ""); model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("空关键词应报 PARAM_INVALID，实际 %v", err)
	}
	if _, err := f.svc.SearchFiles(ctx, "report", store.SearchScope("weird"), ""); model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("非法 scope 应报 PARAM_INVALID，实际 %v", err)
	}
	if _, err := f.svc.SearchFiles(ctx, "report", store.SearchScopeAccount, ""); model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("scope=account 缺 path 应报 PARAM_INVALID，实际 %v", err)
	}
}
