// files_group_search_tree_test.go：tree / search / move / copy 四端点的端点级验收（T05）。
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// ---- GET /files/tree ----

// TestFilesTreeEndpoint 覆盖 T03 验收点⑧：节点含 path/name/isDir/hasChildren/cacheState，
// depth=2 预取，404 与"路径是文件"400 都不返回空树。
func TestFilesTreeEndpoint(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "a/b/c/leaf.txt", Content: []byte("x")},
		{Path: "a/f.txt", Content: []byte("y")},
	}, nil))

	rec := h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath(""))+"&depth=2", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tree 状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var res model.TreeResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("tree 响应解析失败: %v\n%s", err, data)
	}
	byName := make(map[string]model.TreeNode, len(res.Nodes))
	for _, n := range res.Nodes {
		byName[n.Name] = n
	}
	for _, name := range []string{"a", "b", "f.txt", "c"} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("depth=2 结果缺 %q：%+v", name, res.Nodes)
		}
	}
	if n := byName["a"]; n.Path != h.vpath("a") || !n.IsDir || !n.HasChildren {
		t.Fatalf("节点字段异常: %+v", n)
	}
	if n := byName["c"]; !n.HasChildren {
		t.Fatal("目录节点 hasChildren 必须乐观为 true")
	}
	if n := byName["f.txt"]; n.IsDir || n.HasChildren || n.CacheState != string(model.CacheUncached) {
		t.Fatalf("文件节点字段异常: %+v", n)
	}

	// 不存在 → 404（不是空树）。
	rec = h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("nope")), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在路径状态码 = %d，期望 404：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeCloudNotFound) {
		t.Fatalf("错误码 = %v，期望 CLOUD_NOT_FOUND", code)
	}

	// 路径是文件 → 400 PARAM_CLOUD_NOT_DIR（空树会被误读成"空目录"）。
	rec = h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("a/f.txt")), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("文件路径状态码 = %d，期望 400：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeParamCloudNotDir) {
		t.Fatalf("错误码 = %v，期望 PARAM_CLOUD_NOT_DIR", code)
	}
}

// ---- GET /files/search ----

// TestFilesSearchEndpoint 覆盖 T04 验收点⑥：deep=1 → 501（不是 400、不是静默降级）、
// deep=0 命中且 maxResults 回显常量、scope 非法 → 400。
func TestFilesSearchEndpoint(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor(nil, nil))
	seedSearchIndex(t, h)

	// deep=0：命中 2 条 + maxResults。
	rec := h.do(http.MethodGet, "/api/v1/files/search?q=report&scope=account&path="+
		url.QueryEscape(h.vpath("")), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("搜索结果码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var res model.SearchResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("搜索响应解析失败: %v\n%s", err, data)
	}
	if len(res.Items) != 2 {
		t.Fatalf("命中 %d 条，期望 2 条：%s", len(res.Items), data)
	}
	if res.MaxResults != sqlite.SearchMaxResults() {
		t.Fatalf("maxResults = %d，期望 %d", res.MaxResults, sqlite.SearchMaxResults())
	}
	// 逐条比对固定期望值：响应里的 "path" 必须是"账号虚拟前缀 + rel_path"的完整
	// 虚拟路径（客户端要能直接把它喂回 /files/tree、/files/move 等端点）。
	//
	// 这里按 name 建索引而不是 rel_path / accountId：SearchItem 内嵌 Node，Node 的
	// RelPath 也带 `json:"path"`（被外层 Path 遮蔽，反序列化永远落空），AccountID 是
	// `json:"-"`（本来就不出网）。用 it.RelPath 或 it.AccountID 做断言只会恒假，
	// 测不出任何东西。
	wantPath := map[string]string{
		"report-2024.pdf": "/mock/acc1/docs/report-2024.pdf",
		"report-2025.pdf": "/mock/acc1/docs/sub/report-2025.pdf",
	}
	for _, it := range res.Items {
		want, ok := wantPath[it.Name]
		if !ok {
			t.Fatalf("命中项 name = %q，不在预期集合内", it.Name)
		}
		if it.Path != want {
			t.Fatalf("命中项 path = %q，期望 %q", it.Path, want)
		}
	}

	// scope=dir：只返回子树。
	rec = h.do(http.MethodGet, "/api/v1/files/search?q=report&scope=dir&path="+
		url.QueryEscape(h.vpath("docs")), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("子树搜索状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	_, data = h.env(rec)
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("子树搜索解析失败: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("docs 子树命中 %d 条，期望 2 条", len(res.Items))
	}

	// deep=1 → 501 DRIVER_UNSUPPORTED（能力未实现，与"参数非法"区分开）。
	rec = h.do(http.MethodGet, "/api/v1/files/search?q=report&deep=1", nil)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("deep=1 状态码 = %d，期望 501：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeDriverUnsupported) {
		t.Fatalf("deep=1 错误码 = %v，期望 DRIVER_UNSUPPORTED", code)
	}

	// scope 非法 → 400（不静默回落 account）。
	rec = h.do(http.MethodGet, "/api/v1/files/search?q=report&scope=weird", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 scope 状态码 = %d，期望 400：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeParamInvalid) {
		t.Fatalf("非法 scope 错误码 = %v，期望 PARAM_INVALID", code)
	}

	// 缺 q → 400。
	rec = h.do(http.MethodGet, "/api/v1/files/search", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 q 状态码 = %d，期望 400", rec.Code)
	}
}

// seedSearchIndex 往索引里写两条可命中的行（search 只读索引，不读驱动）。
func seedSearchIndex(t *testing.T, h *groupHarness) {
	t.Helper()
	ctx := context.Background()
	nodes := []model.Node{
		{AccountID: h.acc, RelPath: "docs/report-2024.pdf", Name: "report-2024.pdf",
			Size: 10, SizeKnown: true, Origin: model.OriginCloudScan, CreatedAt: 1, UpdatedAt: 1},
		{AccountID: h.acc, RelPath: "docs/sub/report-2025.pdf", Name: "report-2025.pdf",
			Size: 20, SizeKnown: true, Origin: model.OriginCloudScan, CreatedAt: 1, UpdatedAt: 1},
		{AccountID: h.acc, RelPath: "other.txt", Name: "other.txt",
			Size: 1, SizeKnown: true, Origin: model.OriginCloudScan, CreatedAt: 1, UpdatedAt: 1},
	}
	if err := h.svc.Store().Nodes().UpsertBatch(ctx, nodes); err != nil {
		t.Fatalf("预置搜索索引失败: %v", err)
	}
}

// ---- POST /files/move ----

// TestFilesMoveIntoSelfAndPrefixTrap 覆盖 T04 验收点①：段边界比较
// （`a/b` vs `a/bc` 不是父子），且整批 400 在任何副作用之前。
func TestFilesMoveIntoSelfAndPrefixTrap(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "a/b/leaf.txt", Content: []byte("x")},
	}, nil))

	rec := h.do(http.MethodPost, "/api/v1/files/move", map[string]any{
		"srcs": []string{h.vpath("a/b")}, "dst": h.vpath("a/b/c"),
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("移进自己状态码 = %d，期望 400：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeParamMoveIntoSelf) {
		t.Fatalf("错误码 = %v，期望 PARAM_MOVE_INTO_SELF", code)
	}
	if n := h.driver(t).CallCount("Move"); n != 0 {
		t.Fatalf("请求级拒绝不该有副作用（Move 应 0 次），实际 %d", n)
	}

	// 前缀陷阱：a/bc 不是 a/b 的后代 → 不该报 MOVE_INTO_SELF
	// （目标不存在 → 404/其它码，但绝不是这个码）。
	rec = h.do(http.MethodPost, "/api/v1/files/move", map[string]any{
		"srcs": []string{h.vpath("a/b")}, "dst": h.vpath("a/bc"),
	})
	if code, _ := h.env(rec); code == string(model.CodeParamMoveIntoSelf) {
		t.Fatalf("a/bc 不是 a/b 的子目录，不该报 PARAM_MOVE_INTO_SELF：%s", rec.Body.String())
	}
}

// TestFilesMoveConflictPolicies 覆盖 T04 验收点③：
// ask → 200 + failed[0].code=CLOUD_CONFLICT；overwrite → succeeded 且目标已变。
func TestFilesMoveConflictPolicies(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "src/report.txt", Content: []byte("new")},
		{Path: "dst/report.txt", Content: []byte("old")},
	}, nil))
	body := map[string]any{
		"srcs": []string{h.vpath("src/report.txt")}, "dst": h.vpath("dst"),
		"conflictPolicy": "ask",
	}

	rec := h.do(http.MethodPost, "/api/v1/files/move", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("ask 状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var mv model.MoveResult
	if err := json.Unmarshal(data, &mv); err != nil {
		t.Fatalf("move 响应解析失败: %v\n%s", err, data)
	}
	if len(mv.Failed) != 1 || mv.Failed[0].Code != string(model.CodeCloudConflict) {
		t.Fatalf("ask 应逐条 CLOUD_CONFLICT: %+v", mv.Failed)
	}
	if mv.RelayTaskIDs == nil || len(mv.RelayTaskIDs) != 0 {
		t.Fatalf("relayTaskIds 必须是 [] 而不是 null：%s", data)
	}

	rec = h.do(http.MethodPost, "/api/v1/files/move", map[string]any{
		"srcs": []string{h.vpath("src/report.txt")}, "dst": h.vpath("dst"),
		"conflictPolicy": "overwrite",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("overwrite 状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data = h.env(rec)
	if err := json.Unmarshal(data, &mv); err != nil {
		t.Fatalf("overwrite 响应解析失败: %v", err)
	}
	if len(mv.Succeeded) != 1 || len(mv.Failed) != 0 {
		t.Fatalf("overwrite 应成功: %+v", mv)
	}
	if rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("dst/report.txt")), nil); rec.Code != http.StatusOK {
		t.Fatalf("overwrite 后目标应存在，stat 状态码 = %d", rec.Code)
	}
}

// TestFilesMoveCrossAccountIs501 覆盖 T04 验收点②：跨账号 → 501，
// 且**不产生**中转任务（relay 引擎不存在，建任务只会立刻 failed）。
func TestFilesMoveCrossAccountIs501(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "a.txt", Content: []byte("a")},
	}, nil))
	rec := h.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "acc2",
		"credentials": map[string]string{"user": "u", "pass": "p"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置 acc2 失败: %d %s", rec.Code, rec.Body.String())
	}
	before := transferCount(t, h)

	rec = h.do(http.MethodPost, "/api/v1/files/move", map[string]any{
		"srcs": []string{h.vpath("a.txt")}, "dst": "/mock/acc2/dst",
	})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("跨账号状态码 = %d，期望 501：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeDriverUnsupported) {
		t.Fatalf("跨账号错误码 = %v，期望 DRIVER_UNSUPPORTED", code)
	}
	if after := transferCount(t, h); after != before {
		t.Fatalf("跨账号被拒绝后不该新增传输任务: before=%d after=%d", before, after)
	}
}

// transferCount 返回当前传输任务总数。
func transferCount(t *testing.T, h *groupHarness) int {
	t.Helper()
	m, err := h.svc.Store().Transfers().CountByState(context.Background())
	if err != nil {
		t.Fatalf("统计传输任务失败: %v", err)
	}
	total := 0
	for _, n := range m {
		total += int(n)
	}
	return total
}

// ---- POST /files/copy ----

// TestFilesCopyEndpoint 覆盖 T04 验收点④⑤：recursive=false + 目录 → 逐条 PARAM_INVALID
// 且 degraded=false；正常目录复制出现同样子树。
func TestFilesCopyEndpoint(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "tree/leaf.txt", Content: []byte("x")},
		{Path: "target/"},
	}, nil))

	rec := h.do(http.MethodPost, "/api/v1/files/copy", map[string]any{
		"srcs": []string{h.vpath("tree")}, "dst": h.vpath("target"), "recursive": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("recursive=false 状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var cp model.CopyResult
	if err := json.Unmarshal(data, &cp); err != nil {
		t.Fatalf("copy 响应解析失败: %v\n%s", err, data)
	}
	if cp.Degraded {
		t.Fatal("本期无下载→上传降级实现，degraded 必须为 false")
	}
	if len(cp.Failed) != 1 || cp.Failed[0].Code != string(model.CodeParamInvalid) {
		t.Fatalf("目录 + recursive=false 应逐条 PARAM_INVALID: %+v", cp.Failed)
	}

	// 默认 recursive=true → 目标出现同样子树。
	rec = h.do(http.MethodPost, "/api/v1/files/copy", map[string]any{
		"srcs": []string{h.vpath("tree")}, "dst": h.vpath("target"),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("copy 状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data = h.env(rec)
	if err := json.Unmarshal(data, &cp); err != nil {
		t.Fatalf("copy 响应解析失败: %v", err)
	}
	if len(cp.Succeeded) != 1 {
		t.Fatalf("目录复制应成功: %+v", cp)
	}
	rec = h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("target/tree/leaf.txt")), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("复制后目标子树应存在，stat 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
}

// TestFilesCopyNoNativeSupport 覆盖"无原生复制"：逐条 DRIVER_UNSUPPORTED 且 degraded=false。
func TestFilesCopyNoNativeSupport(t *testing.T) {
	caps := mock.DefaultCapability()
	caps.SupportsCopy = false
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "src/a.txt", Content: []byte("a")},
		{Path: "dst/"},
	}, &caps))

	rec := h.do(http.MethodPost, "/api/v1/files/copy", map[string]any{
		"srcs": []string{h.vpath("src/a.txt")}, "dst": h.vpath("dst"),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（逐条失败而不是整批报错）：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var cp model.CopyResult
	if err := json.Unmarshal(data, &cp); err != nil {
		t.Fatalf("解析失败: %v\n%s", err, data)
	}
	if len(cp.Failed) != 1 || cp.Failed[0].Code != string(model.CodeDriverUnsupported) {
		t.Fatalf("应逐条 DRIVER_UNSUPPORTED: %+v", cp.Failed)
	}
	if cp.Degraded {
		t.Fatal("不支持复制时不该谎报降级")
	}
}

// TestFilesRelocateParamValidation 覆盖请求级参数校验（不静默回落）。
func TestFilesRelocateParamValidation(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor(nil, nil))
	cases := []struct {
		name string
		path string
		body map[string]any
	}{
		{"空 srcs", "/api/v1/files/move", map[string]any{"srcs": []string{}, "dst": h.vpath("dst")}},
		{"空 dst", "/api/v1/files/move", map[string]any{"srcs": []string{h.vpath("a.txt")}, "dst": ""}},
		{"非法策略", "/api/v1/files/copy", map[string]any{"srcs": []string{h.vpath("a.txt")},
			"dst": h.vpath("dst"), "conflictPolicy": "merge"}},
	}
	for _, c := range cases {
		rec := h.do(http.MethodPost, c.path, c.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s：状态码 = %d，期望 400：%s", c.name, rec.Code, rec.Body.String())
		}
	}
}
