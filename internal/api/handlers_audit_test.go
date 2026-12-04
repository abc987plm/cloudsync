// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_audit_test.go —— M5 GET /audit 与写操作埋点的 API 级用例。
//
// 覆盖：空集合必须是 `[]`、action/时间区间筛选、from>to 400、坏游标 400、
// keyset 分页"不重不漏"（故意造同毫秒并列行）、各写操作各写一行（批量删除单行）。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/store"
)

// auditPage 是 /audit 的响应形状（测试侧解码用）。
type auditPage struct {
	Items []struct {
		ID     int64  `json:"id"`
		Action string `json:"action"`
		Target string `json:"target"`
		Detail string `json:"detail"`
		At     int64  `json:"at"`
	} `json:"items"`
	NextCursor string `json:"nextCursor"`
}

// insertAudit 直接往库里写一条审计（绕过 HTTP，用于构造历史数据）。
func insertAudit(t *testing.T, st store.Store, action, target, detail string, at int64) *model.AuditEntry {
	t.Helper()
	e := &model.AuditEntry{Action: action, Target: target, Detail: detail, At: at}
	if err := st.AuditLog().Append(context.Background(), e); err != nil {
		t.Fatalf("写入审计失败: %v", err)
	}
	return e
}

// doJSON 发一个请求并返回记录器（非 GET 自动带 CSRF 头）。
func doJSON(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, rd)
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("X-CSD-Request", "1")
		req.Header.Set("Origin", "http://localhost:5244")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decodeAuditPage 解码 /audit 的 data 段。
func decodeAuditPage(t *testing.T, rec *httptest.ResponseRecorder) auditPage {
	t.Helper()
	var env struct {
		Data auditPage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, rec.Body.String())
	}
	return env.Data
}

// TestAuditEmptyTableSerializesArray 锁住"空集合 = []，不是 null"。
func TestAuditEmptyTableSerializesArray(t *testing.T) {
	s, _ := newLeanServer(t, nil)
	rec := doJSON(t, s.Handler(), http.MethodGet, "/api/v1/audit", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("空表必须序列化成 \"items\":[]（不是 null），实际: %s", rec.Body.String())
	}
	if page := decodeAuditPage(t, rec); page.NextCursor != "" {
		t.Fatalf("空表 nextCursor 应为空串，实际 %q", page.NextCursor)
	}
}

// TestAuditFilters 覆盖 action 精确筛选、from/to 闭区间、口径错误 400。
func TestAuditFilters(t *testing.T) {
	s, st := newLeanServer(t, nil)
	h := s.Handler()
	base := time.Now().UnixMilli() - 100_000
	insertAudit(t, st, model.AuditAccountCreate, "acc-1", "", base)
	insertAudit(t, st, model.AuditAccountDelete, "acc-1", "", base+1000)
	insertAudit(t, st, model.AuditFileDelete, "/a.txt", "single", base+2000)

	// ① action 精确匹配。
	page := decodeAuditPage(t, mustOK(t, doJSON(t, h, http.MethodGet,
		"/api/v1/audit?action="+url.QueryEscape(model.AuditAccountDelete), nil)))
	if len(page.Items) != 1 || page.Items[0].Action != model.AuditAccountDelete {
		t.Fatalf("action 筛选结果不对: %+v", page.Items)
	}

	// ② 未知 action 不报错，返回空列表（值域不校验）。
	rec := mustOK(t, doJSON(t, h, http.MethodGet, "/api/v1/audit?action=no.such.action", nil))
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("未知 action 应返回空列表，实际: %s", rec.Body.String())
	}

	// ③ from/to 闭区间（边界值命中）。
	page = decodeAuditPage(t, mustOK(t, doJSON(t, h, http.MethodGet,
		fmt.Sprintf("/api/v1/audit?from=%d&to=%d", base, base+1000), nil)))
	if len(page.Items) != 2 {
		t.Fatalf("闭区间应命中 2 条，实际 %d 条: %+v", len(page.Items), page.Items)
	}

	// ④ from > to → 400 PARAM_INVALID。
	rec = doJSON(t, h, http.MethodGet,
		fmt.Sprintf("/api/v1/audit?from=%d&to=%d", base+2000, base), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("from>to 的状态码 = %d，期望 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), string(model.CodeParamInvalid)) {
		t.Fatalf("from>to 应返回 PARAM_INVALID，实际: %s", rec.Body.String())
	}

	// ⑤ 时间参数不是整数 → 400。
	if rec = doJSON(t, h, http.MethodGet, "/api/v1/audit?from=abc", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("from=abc 的状态码 = %d，期望 400", rec.Code)
	}

	// ⑥ 结果项字段严格 5 个（不返回 actor/ip）。
	page = decodeAuditPage(t, mustOK(t, doJSON(t, h, http.MethodGet, "/api/v1/audit", nil)))
	if len(page.Items) == 0 {
		t.Fatal("全量查询不应为空")
	}
	body := mustOK(t, doJSON(t, h, http.MethodGet, "/api/v1/audit", nil)).Body.String()
	for _, banned := range []string{`"actor"`, `"ip"`} {
		if strings.Contains(body, banned) {
			t.Fatalf("/audit 不得返回 %s，实际: %s", banned, body)
		}
	}
}

// TestAuditBadCursorRejected 覆盖坏游标的四种形态。
func TestAuditBadCursorRejected(t *testing.T) {
	s, _ := newLeanServer(t, nil)
	h := s.Handler()
	for _, bad := range []string{"abc", "1", "1|", "-1|5", "1|2|3"} {
		rec := doJSON(t, h, http.MethodGet, "/api/v1/audit?cursor="+url.QueryEscape(bad), nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("cursor=%q 的状态码 = %d，期望 400", bad, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), string(model.CodeParamInvalid)) {
			t.Fatalf("cursor=%q 应返回 PARAM_INVALID，实际: %s", bad, rec.Body.String())
		}
	}
}

// TestAuditCursorPagination 覆盖 keyset 分页"不重不漏"。
//
// 关键点：故意让多组行**共用同一毫秒**（每 7 条同 at），从而必须靠
// `(at, id)` 复合次序才不丢行；单纯按 at 排序的游标在这里一定翻车。
func TestAuditCursorPagination(t *testing.T) {
	s, st := newLeanServer(t, nil)
	h := s.Handler()
	base := time.Now().UnixMilli() - 200_000

	want := make(map[int64]bool, 250)
	for i := 0; i < 250; i++ {
		at := base + int64(i/7)*3 // 每 7 条同一毫秒
		e := insertAudit(t, st, model.AuditFileDelete, fmt.Sprintf("/f%d", i),
			fmt.Sprintf("n=%d mode=trash", i), at)
		want[e.ID] = true
	}

	seen := make(map[int64]int, 250)
	cursor := ""
	for pages := 1; ; pages++ {
		if pages > 10 {
			t.Fatalf("分页未收敛（超过 10 页），已收集 %d 条", len(seen))
		}
		target := "/api/v1/audit"
		if cursor != "" {
			target += "?cursor=" + url.QueryEscape(cursor)
		}
		page := decodeAuditPage(t, mustOK(t, doJSON(t, h, http.MethodGet, target, nil)))
		if len(page.Items) == 0 {
			t.Fatalf("第 %d 页为空，但游标为 %q", pages, cursor)
		}
		for _, it := range page.Items {
			seen[it.ID]++
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	if len(seen) != len(want) {
		t.Fatalf("收集到 %d 条，期望 %d 条（漏行或重复参与计数）", len(seen), len(want))
	}
	for id, n := range seen {
		if !want[id] {
			t.Fatalf("出现未插入的 id=%d", id)
		}
		if n != 1 {
			t.Fatalf("id=%d 被返回 %d 次（游标重复）", id, n)
		}
	}
}

// TestAuditInstrumentation 覆盖各写操作的埋点（创建/删除账号、创建挂载、
// 单文件删除、批量删除只写一行）。
func TestAuditInstrumentation(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	mnt := &fakeMountsAPI{}
	s := New(Options{Services: a.svc, MountsAPI: mnt})
	h := s.Handler()

	// ① 创建账号（mock 驱动）→ 删除。newHarness 已预置 acc1，故再建 acc2。
	rec := doJSON(t, h, http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "acc2",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建账号失败: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("创建账号响应不是 JSON: %v", err)
	}
	if err := json.Unmarshal(env.Data, &created); err != nil {
		t.Fatalf("创建账号 data 解析失败: %v", err)
	}
	if rec = doJSON(t, h, http.MethodDelete, "/api/v1/accounts/"+created.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("删除账号失败: %d %s", rec.Code, rec.Body.String())
	}

	// ② 创建挂载（后端为 fakeMountsAPI，返回 id=m1）。
	rec = doJSON(t, h, http.MethodPost, "/api/v1/mounts", map[string]any{
		"cloudPath": "/mock/acc1/docs", "driveLetter": "Y",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建挂载失败: %d %s", rec.Code, rec.Body.String())
	}

	// ③ 单文件删除：先建两个目录，逐个删一个（单文件端点）。
	for _, p := range []string{"/mock/acc1/d1", "/mock/acc1/d2"} {
		if rec = doJSON(t, h, http.MethodPost, "/api/v1/files/mkdir", map[string]any{"path": p}); rec.Code != http.StatusCreated {
			t.Fatalf("建目录 %s 失败: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	if rec = doJSON(t, h, http.MethodDelete, "/api/v1/files", map[string]any{"path": "/mock/acc1/d1"}); rec.Code != http.StatusNoContent {
		t.Fatalf("单文件删除失败: %d %s", rec.Code, rec.Body.String())
	}

	// ④ 批量删除两个目录（回收站）→ 只写一行审计。
	for _, p := range []string{"/mock/acc1/b1", "/mock/acc1/b2"} {
		if rec = doJSON(t, h, http.MethodPost, "/api/v1/files/mkdir", map[string]any{"path": p}); rec.Code != http.StatusCreated {
			t.Fatalf("建目录 %s 失败: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	rec = doJSON(t, h, http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": []string{"/mock/acc1/b1", "/mock/acc1/b2"}, "mode": "trash",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("批量删除失败: %d %s", rec.Code, rec.Body.String())
	}

	// ⑤ 校验审计行。
	all := decodeAuditPage(t, mustOK(t, doJSON(t, h, http.MethodGet, "/api/v1/audit", nil)))
	byAction := make(map[string][]int, len(all.Items))
	for i, it := range all.Items {
		byAction[it.Action] = append(byAction[it.Action], i)
	}

	// account.create：acc1（装配时）+ acc2 = 2 行，且 acc2 那行的 detail 带 drive/label。
	var createRows []auditPageItem
	for _, idx := range byAction[model.AuditAccountCreate] {
		createRows = append(createRows, auditPageItem(all.Items[idx]))
	}
	if len(createRows) != 2 {
		t.Fatalf("account.create 应 2 行，实际 %d 行: %+v", len(createRows), createRows)
	}
	found := false
	for _, it := range createRows {
		if it.Target == created.ID && it.Detail == "drive=mock label=acc2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("account.create 缺 acc2 的行: %+v", createRows)
	}

	// account.delete：1 行，target = 被删账号。
	if n := len(byAction[model.AuditAccountDelete]); n != 1 {
		t.Fatalf("account.delete 应 1 行，实际 %d 行", n)
	} else if it := all.Items[byAction[model.AuditAccountDelete][0]]; it.Target != created.ID {
		t.Fatalf("account.delete 的 target = %q，期望 %q", it.Target, created.ID)
	}

	// mount.create：1 行，target = m1，detail 含 account/letter/mode。
	if n := len(byAction[model.AuditMountCreate]); n != 1 {
		t.Fatalf("mount.create 应 1 行，实际 %d 行", n)
	} else if it := all.Items[byAction[model.AuditMountCreate][0]]; it.Target != "m1" ||
		!strings.HasPrefix(it.Detail, "account=acc1 letter=Y mode=") {
		t.Fatalf("mount.create 行不对: %+v", it)
	}

	// file.delete：单文件 1 行（detail=single）+ 批量 1 行（n=2，只一行）。
	var single, batch int
	for _, idx := range byAction[model.AuditFileDelete] {
		it := all.Items[idx]
		switch {
		case it.Detail == "single":
			single++
			if it.Target != "/mock/acc1/d1" {
				t.Fatalf("单文件删除的 target = %q", it.Target)
			}
		case strings.HasPrefix(it.Detail, "n="):
			batch++
			// n=提交数、ok=真实删除成功数：只记 n 会把「提交 2 条成功 1 条」记成删了 2 条。
			if !strings.Contains(it.Detail, "n=2 ok=2 failed=0 mode=trash") {
				t.Fatalf("批量删除 detail = %q，期望含 n=2 ok=2 failed=0 mode=trash", it.Detail)
			}
			if it.Target != "" {
				t.Fatalf("批量删除的 target 应为空串，实际 %q", it.Target)
			}
		}
	}
	if single != 1 {
		t.Fatalf("单文件删除应 1 行，实际 %d 行", single)
	}
	if batch != 1 {
		t.Fatalf("批量删除 2 个路径只应写 1 行审计，实际 %d 行", batch)
	}
}

// auditPageItem 是 auditPage.Items 元素的别名（便于把值搬进切片比较）。
type auditPageItem struct {
	ID     int64
	Action string
	Target string
	Detail string
	At     int64
}

// mustOK 断言 200 并返回记录器。
func mustOK(t *testing.T, rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	return rec
}

// TestAuditUnbindDetailNeverExpandsFailedPaths 锁住「解绑审计只记计数、不展开失败清单」。
//
// 真实缺陷形态：`UnbindCleanupReport.Failed` 上千条时，用 `%v` 打印整个报告会把
// detail 撑成 MB 级——审计行变成半个日志文件，首屏查询也会被拖垮。这里直接构造
// 500 条失败路径，断言 detail 有界、只含计数、不含任何路径内容。
func TestAuditUnbindDetailNeverExpandsFailedPaths(t *testing.T) {
	failed := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		failed = append(failed, fmt.Sprintf(`D:/sync/root/sub/%04d/被占用.docx`, i))
	}
	cl := &service.UnbindCleanupReport{
		Deleted:  812,
		Trashed:  3,
		Failed:   failed,
		KeptRoot: true,
	}
	detail := auditUnbindDetail(cl)

	if len(detail) > auditDetailMaxBytes {
		t.Fatalf("detail 长度 %d 超过上限 %d（说明把失败清单展开了）", len(detail), auditDetailMaxBytes)
	}
	if strings.Contains(detail, `\`) || strings.Contains(detail, "被占用") {
		t.Fatalf("detail 里出现了路径内容，必须只记计数：%q", detail)
	}
	for _, want := range []string{"deleted=812", "trashed=3", "failed=500", "keptRoot=true"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("detail 缺少 %q：%q", want, detail)
		}
	}
	if got := auditUnbindDetail(nil); got != "" {
		t.Fatalf("cl 为 nil 时应返回空串，实际 %q", got)
	}
}

// TestAuditSyncUnbindCallSiteIsCountOnly 在 **HTTP 层**锁住调用点：
// 解绑后写进库的 detail 必须是计数形态、有界、不含路径。
//
// 为什么不能只测 auditUnbindDetail：只测帮助函数的话，调用点被人改回
// `fmt.Sprintf("localCleanup=%v", cl)` 时测试依然全绿（函数还在、只是没人调）。
func TestAuditSyncUnbindCallSiteIsCountOnly(t *testing.T) {
	a := newHarness(t, harnessOptions{})
	rec := a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "docs", "localPath": t.TempDir(),
		"direction": "down_only",
	})
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("建盘状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	// 建盘响应是影响面 + root 的组合形状，id 在 data.root.id 里。
	var created struct {
		Root struct {
			ID string `json:"id"`
		} `json:"root"`
	}
	data := mustData(t, rec.Body.String())
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("解析建盘响应失败: %v（%s）", err, string(data))
	}
	if created.Root.ID == "" {
		t.Fatalf("建盘响应里没有 root.id：%s", string(data))
	}
	rootID := created.Root.ID

	rec = a.do(http.MethodDelete, "/api/v1/sync-roots/"+rootID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("解绑状态码 = %d：%s", rec.Code, rec.Body.String())
	}

	rec = mustOK(t, a.do(http.MethodGet, "/api/v1/audit?action="+url.QueryEscape(model.AuditSyncUnbind), nil))
	var page auditPage
	if err := json.Unmarshal(mustData(t, mustOK(t, rec).Body.String()), &page); err != nil {
		t.Fatalf("解析 /audit 响应失败: %v", err)
	}
	var row *auditPageItem
	for i := range page.Items {
		if page.Items[i].Action == model.AuditSyncUnbind {
			row = &auditPageItem{
				ID: page.Items[i].ID, Action: page.Items[i].Action,
				Target: page.Items[i].Target, Detail: page.Items[i].Detail, At: page.Items[i].At,
			}
			break
		}
	}
	if row == nil {
		t.Fatalf("解绑后没有 sync.unbind 审计行（items=%d）", len(page.Items))
	}
	if row.Target != rootID {
		t.Fatalf("解绑审计 target = %q，期望 %q", row.Target, rootID)
	}
	if len(row.Detail) > auditDetailMaxBytes {
		t.Fatalf("解绑审计 detail 长度 %d 超过上限 %d", len(row.Detail), auditDetailMaxBytes)
	}
	if strings.ContainsAny(row.Detail, `/\`) || strings.Contains(row.Detail, "deleted=") == false {
		t.Fatalf("解绑审计 detail 应为计数形态且不含路径：%q", row.Detail)
	}
}
