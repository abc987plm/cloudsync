// qa_files_shape_lock_test.go：**响应形状锁**——让 `GET /files` / `GET /files/stat` 的
// 契约与实现之间的漂移不可能再悄无声息地发生。
//
// 为什么需要这个文件（本轮病根）：openapi 长期把 `GET /files` 的 `data` 声明成 `FileList`
// （`items[]` + `FileEntry` 20 字段），实现返回的却是 `{entries,nextCursor,total,hasMore}`、
// 元素是 `CloudEntry`（13 字段）。两边各自"看着都对"，因为**没有任何一条测试断言过真实 JSON
// 的 key 名**——既有的 files 组测试只解出 `entries`/`hasMore` 就往下走，键名写错照样绿。
//
// 断言口径（刻意如此，不要改）：
//   - **只解真实 JSON 再比 key 集**，绝不反射 Go 结构体。反射拿到的是 `json` tag 的**声明**，
//     测不出"tag 被改名"或"handler 换了另一个结构体"——而本轮病根正是 tag 名（`entries` vs `items`）。
//   - 允许集常量集中在文件顶部，契约变化时一处改。
//
// 夹具沿用同包 `qa_files_group_audit_test.go` 的 `newQAHarness`（真实 SQLite 落 `t.TempDir()`、
// 真实 secret 库、真实 service 层、mock 驱动、真实中间件栈）。选它而不是 `newHarness` 的唯一原因：
// 它支持按字节数精确播种条目（本文件要靠 size 区分"按名序"与"按大小序"）。
package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// ---- 契约允许集（唯一改动点）----
//
// 对应 docs/openapi.yaml `components/schemas/FileList` 与 `CloudEntry`
// （第二十三轮回写后：`FileList.items` → `entries`、元素 `FileEntry` → `CloudEntry`）。

// qaFilesListAllowedKeys 是 `GET /files` 200 的 `data` **允许**出现的键全集。
// `nextCursor` 带 `omitempty`，只在有下一页时出现——所以它"可以没有"，但"不许有别的"。
var qaFilesListAllowedKeys = []string{"entries", "hasMore", "total", "nextCursor"}

// qaFilesListRequiredKeys 是 `GET /files` 200 的 `data` **必须**出现的键（无 `omitempty`）。
var qaFilesListRequiredKeys = []string{"entries", "hasMore", "total"}

// qaFilesEntryAllowedKeys 是 `FileList.entries[]` 元素（= `CloudEntry`）的 13 字段全集，
// 带 `omitempty` 的 5 个（cloudId/parentId/hash/hashAlgo/rawAttrs）可以缺省。
var qaFilesEntryAllowedKeys = []string{
	"name", "isDir", "size", "sizeKnown", "mtime", "createdAt",
	"cloudId", "parentId", "hash", "hashAlgo", "isTrashed", "readonly", "rawAttrs",
}

// qaFilesEntryRequiredKeys 是 `CloudEntry` 里**没有 `omitempty`** 的 8 个字段，任何驱动都必须给。
var qaFilesEntryRequiredKeys = []string{
	"name", "isDir", "size", "sizeKnown", "mtime", "createdAt", "isTrashed", "readonly",
}

// qaFilesStatForbiddenKeys 是 `GET /files/stat` **绝对不许**出现的字段。
//
// 前 6 个是"索引投影 / 本地派生"字段：它们不在驱动层，`handleStatFile` 只有
// `requirePath → StatFile → driver.Stat → WriteOK`，零富化步骤，所以不可能出现。
// 一旦有人在这里补了富化（或把 `data` 换成 `Node`/`FileEntry`），本锁先红。
var qaFilesStatForbiddenKeys = []string{
	"syncState", "cacheState", "path", "nodeId", "mtimeCloud", "mtimeLocal",
	"transferState", "progress", "cachedBytes", "versionSeq",
}

// ---- 断言小工具（命名带 qaShape 前缀，避免与同包其它测试文件撞名）----

// qaShapeObject 把一段真实 JSON 解成 map[string]any（**不做结构体映射**）。
func qaShapeObject(t *testing.T, where string, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s 不是 JSON 对象：%v\n原文：%s", where, err, raw)
	}
	if m == nil {
		t.Fatalf("%s 是 null，期望对象：%s", where, raw)
	}
	return m
}

// qaShapeKeys 返回 m 的键集（排序后，便于失败时报出稳定顺序）。
func qaShapeKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// qaShapeRequireKeys 断言"必须都在"（缺一个就 Fatal）。
func qaShapeRequireKeys(t *testing.T, where string, m map[string]any, want []string) {
	t.Helper()
	got := m
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Fatalf("%s 缺必填字段 %q；实际键集 = %v", where, k, qaShapeKeys(m))
		}
	}
}

// qaShapeRequireOnlyKeys 断言"实际键集 ⊆ 允许集"（多一个就 Fatal）。
//
// 用子集而不是相等：`omitempty` 字段在部分驱动下缺失是合法的，
// 但**任何一个不在允许集里的键**都是契约外扩充，必须在这里被拦下。
func qaShapeRequireOnlyKeys(t *testing.T, where string, m map[string]any, allowed []string) {
	t.Helper()
	allow := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		allow[k] = true
	}
	for _, k := range qaShapeKeys(m) {
		if !allow[k] {
			t.Fatalf("%s 出现契约外字段 %q；实际键集 = %v，允许集 = %v"+
				"（契约改动请先改本文件顶部的允许集常量）", where, k, qaShapeKeys(m), allowed)
		}
	}
}

// qaShapeRequireAbsentKeys 断言"这些键必须不存在"（存在即 Fatal）。
func qaShapeRequireAbsentKeys(t *testing.T, where string, m map[string]any, forbidden []string) {
	t.Helper()
	for _, k := range forbidden {
		if _, ok := m[k]; ok {
			t.Fatalf("%s 出现禁止字段 %q（实际键集 = %v）；该字段不属于本端点契约，"+
				"它的出现意味着响应形状已漂移", where, k, qaShapeKeys(m))
		}
	}
}

// qaShapeEntries 从 list 的 data 里取 entries 数组（断言它是数组、不是 null）。
func qaShapeEntries(t *testing.T, data map[string]any) []any {
	t.Helper()
	raw, ok := data["entries"]
	if !ok {
		t.Fatalf("data 缺 entries；实际键集 = %v（旧契约的 items 名必须消失，但 entries 必须存在）",
			qaShapeKeys(data))
	}
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("entries 不是数组（%T）：%v。空目录必须是 []，不是 null", raw, raw)
	}
	return arr
}

// qaShapeListEntries 发一次 GET /files 并返回解码后的 data 与 entries。
func qaShapeListEntries(t *testing.T, h *qaHarness, query string) (map[string]any, []any) {
	t.Helper()
	rec := h.do(http.MethodGet, "/api/v1/files?path="+url.QueryEscape(h.vpath(""))+query, nil)
	raw := h.expect(rec, http.StatusOK)
	data := qaShapeObject(t, "GET /files data", raw)
	return data, qaShapeEntries(t, data)
}

// qaShapeNames 取 entries 的 name 序列（保序）。
func qaShapeNames(t *testing.T, entries []any) []string {
	t.Helper()
	out := make([]string, 0, len(entries))
	for i, e := range entries {
		obj, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("entries[%d] 不是对象（%T）：%v", i, e, e)
		}
		name, _ := obj["name"].(string)
		out = append(out, name)
	}
	return out
}

// qaShapeSeed3 是"两个文件 + 一个目录"的标准种子（本轮取证与形状锁共用）。
func qaShapeSeed3() []mock.SeedFile {
	return []mock.SeedFile{
		{Path: "a.txt", Size: 100},
		{Path: "b.txt", Size: 900},
		{Path: "dir/"},
	}
}

// ---- 用例 1：GET /files 的 data 形状锁（本轮核心回归护栏）----

// TestQA_FilesListShapeLock 锁住 `GET /files` 200 的 `data` 形状：
//
//	键集 ⊆ {entries, hasMore, total, nextCursor}，且 entries/hasMore/total 必须存在，
//	且 **`items` 必须不存在**（旧契约的键名，本轮病根）。
//
// 元素一律是 `CloudEntry`：键集 ⊆ 13 个允许字段，且 8 个非 omitempty 字段必须存在。
//
// 这条用例红了的含义：有人改了 `model.ListResult` 的 json tag、或 handler 换了返回结构体、
// 或契约又写回了 `items`。三种情况都必须在合并前看见。
func TestQA_FilesListShapeLock(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: qaShapeSeed3()})

	// ① 首页（无 nextCursor）。
	data, entries := qaShapeListEntries(t, h, "")
	qaShapeRequireKeys(t, "GET /files data", data, qaFilesListRequiredKeys)
	qaShapeRequireOnlyKeys(t, "GET /files data", data, qaFilesListAllowedKeys)
	qaShapeRequireAbsentKeys(t, "GET /files data", data, []string{"items", "parentWritable"})

	if len(entries) != 3 {
		t.Fatalf("entries 条目数 = %d，期望 3（a.txt/b.txt/dir）：%v", len(entries), entries)
	}
	for i, e := range entries {
		obj, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("entries[%d] 不是对象（%T）", i, e)
		}
		where := "entries[" + qaShapeNames(t, entries)[i] + "]"
		qaShapeRequireKeys(t, where, obj, qaFilesEntryRequiredKeys)
		qaShapeRequireOnlyKeys(t, where, obj, qaFilesEntryAllowedKeys)
		// 条目只有 name、没有 path：完整路径由调用方拼接（契约明文）。
		qaShapeRequireAbsentKeys(t, where, obj, []string{"path", "nodeId", "syncState", "cacheState"})
	}

	// ② total 恒返回且是数字（mock 驱动恒 -1 = 未知，不是"共 0 项"）。
	if _, ok := data["total"].(float64); !ok {
		t.Fatalf("total 不是数字（%T）：%v——契约声明「恒返回；-1 表示未知」", data["total"], data["total"])
	}
	if _, ok := data["hasMore"].(bool); !ok {
		t.Fatalf("hasMore 不是布尔（%T）：%v——契约声明「恒返回」，且是分页的唯一权威判据",
			data["hasMore"], data["hasMore"])
	}
}

// ---- 用例 2：GET /files/stat 的 data 形状锁 ----

// TestQA_FilesStatShapeLock 锁住 `GET /files/stat` 200 的 `data`：
//
//   - 键集 ⊆ `CloudEntry` 的 13 字段；
//   - 必须不缺 name/isDir/size/sizeKnown/mtime/createdAt/isTrashed/readonly；
//   - **必须不含** syncState / cacheState / path / nodeId / mtimeCloud（契约明说"零富化"）。
//
// 后半句是本轮最容易被"好意补全"破坏的一处：`/files/stat` 只做 `driver.Stat` 直出，
// 补上状态字段就变成另一种语义（且要付一次 `sync_state` 点查），必须由契约改动来驱动，
// 不能由"顺手加个字段"来驱动。
func TestQA_FilesStatShapeLock(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: qaShapeSeed3()})

	rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("a.txt")), nil)
	raw := h.expect(rec, http.StatusOK)
	data := qaShapeObject(t, "GET /files/stat data", raw)

	qaShapeRequireKeys(t, "GET /files/stat data", data, qaFilesEntryRequiredKeys)
	qaShapeRequireOnlyKeys(t, "GET /files/stat data", data, qaFilesEntryAllowedKeys)
	qaShapeRequireAbsentKeys(t, "GET /files/stat data", data, qaFilesStatForbiddenKeys)

	// stat 的 name 是"所请求路径的最后一段"，不是完整路径。
	if got, _ := data["name"].(string); got != "a.txt" {
		t.Fatalf("stat.name = %q，期望 %q（只有末段，完整路径由调用方拼接）", got, "a.txt")
	}
	// 目录也是同一个类型（`CloudEntry`），不是另一种 schema。
	rec = h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("dir")), nil)
	dir := qaShapeObject(t, "GET /files/stat(dir) data", h.expect(rec, http.StatusOK))
	qaShapeRequireKeys(t, "GET /files/stat(dir) data", dir, qaFilesEntryRequiredKeys)
	qaShapeRequireOnlyKeys(t, "GET /files/stat(dir) data", dir, qaFilesEntryAllowedKeys)
	if isDir, _ := dir["isDir"].(bool); !isDir {
		t.Fatalf("目录 stat 的 isDir = %v，期望 true：%v", dir["isDir"], dir)
	}
}

// ---- 用例 3：sort/order/type/state 四个参数被忽略（当前事实）----

// TestQA_FilesListIgnoresSortParams 锁住"四个参数当前被忽略"这一事实：
// `?sort=size&order=desc&type=file&state=bogus` 与不带参数返回的 name 序列**逐项相等**。
//
// 【将来一定会红，红得对】FR-21（排序/筛选）落地后本用例必然失败。
// **那时请把它改成断言"排序真的生效"（如 size desc 时 name 序列 = b.txt,c.txt,a.txt），
// 不要直接删掉这条**——删掉就等于又放开了一个"参数写了但不生效"的静默漂移窗口。
//
// 尺寸故意做成"按名序"≠"按大小序"：a=100、b=900、c=50 →
// 名序 a,b,c；大小降序 b,c,a。（若按 a=900/b=100/c=50 播种，两个顺序恰好相同，
// 这条用例就什么都锁不住了——这是本用例最容易写错的地方。）
func TestQA_FilesListIgnoresSortParams(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "a.txt", Size: 100},
		{Path: "b.txt", Size: 900},
		{Path: "c.txt", Size: 50},
		{Path: "dir/"},
	}})

	_, base := qaShapeListEntries(t, h, "")
	baseNames := qaShapeNames(t, base)
	if len(baseNames) != 4 {
		t.Fatalf("基线条目数 = %d，期望 4：%v", len(baseNames), baseNames)
	}
	// 基线必须已经"按名序"或至少不是"按大小降序"，否则下面的相等断言等于没断言。
	// mock 驱动是"目录在前 + 名称自然序"，故基线 = [dir, a.txt, b.txt, c.txt]。
	wantBase := []string{"dir", "a.txt", "b.txt", "c.txt"}
	if strings.Join(baseNames, ",") != strings.Join(wantBase, ",") {
		t.Fatalf("基线顺序 = %v，期望 %v（mock 驱动：目录在前 + 名称自然序）。"+
			"基线变了说明驱动排序改了，本用例的比较基准必须同步更新", baseNames, wantBase)
	}

	// 四个参数一起传（含两个非法取值）：必须与不传时**逐项相等**。
	// `state=bogus` 一并覆盖"非法枚举不报错"——若实现将来加了枚举校验，这里会以 400 失败，
	// 那同样是"契约需要同步"的信号。
	cases := []string{
		"&sort=size&order=desc",
		"&sort=name&order=desc",
		"&type=file",   // 关键：目录仍会被返回（见下方断言）
		"&type=dir",    // 关键：文件仍会被返回
		"&state=bogus", // 非法取值
		"&sort=size&order=desc&type=file&state=bogus",
	}
	for _, q := range cases {
		_, got := qaShapeListEntries(t, h, q)
		gotNames := qaShapeNames(t, got)
		if strings.Join(gotNames, ",") != strings.Join(baseNames, ",") {
			t.Fatalf("query %q 改变了返回顺序/内容：%v ≠ 基线 %v。\n"+
				"当前实现的既定事实是「四个参数被忽略」（handleListFiles 只读 path/cursor/limit）。\n"+
				"若这是 FR-21 落地后的新行为，请按用例注释把断言改成「排序生效」，不要删用例",
				q, gotNames, baseNames)
		}
	}

	// 硬结论：`type=file` 时目录也会返回（契约已标注该后果，这里把它钉成可验证事实）。
	_, typed := qaShapeListEntries(t, h, "&type=file")
	hasDir := false
	for _, e := range typed {
		if obj, ok := e.(map[string]any); ok {
			if isDir, _ := obj["isDir"].(bool); isDir {
				hasDir = true
			}
		}
	}
	if !hasDir {
		t.Logf("注意：type=file 已开始过滤目录（FR-21 部分落地？）——" +
			"请同步更新契约里「type=file 时目录也会一并返回」的标注")
	}
}

// ---- 用例 4：缺 path → 400 PARAM_INVALID ----

// TestQA_FilesListMissingPathIs400 锁住缺 `path` 的状态码与错误码。
//
// 这条是"错误面"里唯一与形状相关的硬约束：`requirePath` 直接回 400，
// 不落 404（"没这个目录"）也不落 500。`/files/stat` 同源同码，一并锁住
// （契约此前给 /files/stat 只声明了 404/503，实测 400 可达）。
func TestQA_FilesListMissingPathIs400(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: qaShapeSeed3()})

	for _, target := range []string{"/api/v1/files", "/api/v1/files/stat"} {
		rec := h.do(http.MethodGet, target, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s（缺 path）状态码 = %d，期望 400；响应体：%s",
				target, rec.Code, rec.Body.String())
		}
		env := h.decodeQA(rec)
		if got := env.codeString(); got != string(model.CodeParamInvalid) {
			t.Fatalf("GET %s（缺 path）错误码 = %q，期望 %q；响应体：%s",
				target, got, model.CodeParamInvalid, rec.Body.String())
		}
		// 400 的 data 必须是空（错误响应不该带业务 data，否则前端会误当成功载荷）。
		if s := strings.TrimSpace(string(env.Data)); s != "" && s != "null" {
			t.Fatalf("GET %s 的 400 响应带了 data：%s", target, s)
		}
	}
}

// ---- 用例 5：nextCursor 的"有/无"边界 ----

// TestQA_FilesListNextCursorOnlyWhenHasMore 锁住 `nextCursor` 的 omitempty 语义：
// 有下一页时**必须出现**且非空；无下一页时**整个字段必须缺席**（不是 null）。
//
// 为什么值得单列：契约把"末页的 nextCursor 是 `undefined` 而不是 `null`"写成了必须一起读的语义，
// 而按旧契约写 `nextCursor === null` 的客户端会正好在末页判断错。这个边界只有真实 JSON 才能验
// （结构体反射看不到 omitempty 的实际效果）。
func TestQA_FilesListNextCursorOnlyWhenHasMore(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: qaShapeSeed3()}) // 3 个条目

	// ① limit=2 → 有下一页：nextCursor 必须存在且非空，hasMore=true。
	data, entries := qaShapeListEntries(t, h, "&limit=2")
	if len(entries) != 2 {
		t.Fatalf("limit=2 返回 %d 条，期望 2", len(entries))
	}
	if more, _ := data["hasMore"].(bool); !more {
		t.Fatalf("limit=2 且目录有 3 条时 hasMore = %v，期望 true：%v", data["hasMore"], data)
	}
	cursor, ok := data["nextCursor"].(string)
	if !ok || cursor == "" {
		t.Fatalf("有下一页时 nextCursor 必须是非空字符串（存在=%v，值=%v）；实际 data = %v",
			ok, data["nextCursor"], data)
	}

	// ② 末页 → hasMore=false 且 **nextCursor 键必须整个不存在**。
	data, entries = qaShapeListEntries(t, h, "&limit=2&cursor="+url.QueryEscape(cursor))
	if more, _ := data["hasMore"].(bool); more {
		t.Fatalf("末页 hasMore = true，期望 false：%v", data)
	}
	if _, exists := data["nextCursor"]; exists {
		t.Fatalf("末页仍返回 nextCursor=%v，期望该字段整个省略（omitempty）。"+
			"按旧契约写 `nextCursor === null` 的客户端会因此误判"+
			"——权威判据是 hasMore。实际 data = %v", data["nextCursor"], data)
	}
	// 末页同样不许出现 items。
	qaShapeRequireOnlyKeys(t, "GET /files(末页) data", data, qaFilesListAllowedKeys)
	qaShapeRequireAbsentKeys(t, "GET /files(末页) data", data, []string{"items"})
	_ = entries
}
