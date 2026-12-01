// qa_files_group_audit_test.go：QA 对 files 组 5 个新增端点的**独立审计**。
//
// 与被测方（工程师）的 files_group*_test.go 刻意不共享任何断言与夹具：
// 本文件自带 qaHarness（真 SQLite + 真 service + 真 transport + mock 驱动），
// 目的是"用另一套脚手架再证一遍"，避免同一份误解被两边同时继承。
//
// 覆盖重点（按"最可能是假动作"排序）：
//
//	A 删除确认流的安全门槛（含不存在路径是否计数、令牌单次有效、影响面变化、
//	  令牌是否绑定路径集合、trash 不支持是否零副作用、permanent 确认词与校验顺序）；
//	B move/copy 的前缀陷阱、自身子树、跨账号 501 无死任务、跨盘嵌套、无原生复制、冲突策略、幂等；
//	C search 的截断阈值、deep=1 的 501、scope 非法值不回落、scope=dir 的子树语义；
//	D tree 的"路径是文件必须 400"、depth 边界、hasChildren/cacheState 语义；
//	E 既有方向切换确认流在新 Scope 机制下未被破坏 + 既有 files 端点可用 + 响应形状逐字段核对。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// ---------------- 夹具 ----------------

// qaLogBuf 是并发安全的日志缓冲（断言 "缺 Idempotency-Key 记警告" 用）。
type qaLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *qaLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *qaLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// qaHarness 是 QA 自己的 API 夹具。
type qaHarness struct {
	t     *testing.T
	s     *Server
	svc   *service.Service
	h     http.Handler
	dir   string
	db    *sqlite.DB
	accID string
	logs  *qaLogBuf
	// 记录被创建的 mock 实例：service 会把驱动包进 driver.guarded，
	// 所以 svc.Driver() 拿不到 *mock.Driver，只能从工厂侧存档。
	mu    sync.Mutex
	mocks []*mock.Driver
}

// qaOpts 是装配参数。
type qaOpts struct {
	// seed 是 mock 驱动的初始条目（目录以 "/" 结尾）。
	seed []mock.SeedFile
	// caps 非 nil 时覆盖驱动能力（注意：必须带 DriveID，否则 mock.New 会整体回落到默认能力，
	// 于是"构造一个不支持回收站的驱动"会静默失效——这是本组最容易踩的坑）。
	caps *model.Capability
}

// newQAHarness 装配一套独立环境，并预置别名 acc1 的 mock 账号。
func newQAHarness(t *testing.T, o qaOpts) *qaHarness {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	secrets, err := secret.Open(filepath.Join(dir, "secrets.dat"))
	if err != nil {
		t.Fatalf("打开凭证库失败: %v", err)
	}

	logs := &qaLogBuf{}
	h := &qaHarness{t: t, dir: dir, db: db, logs: logs}

	desc := mock.Descriptor()
	opts := mock.Options{InitialFiles: o.seed}
	if o.caps != nil {
		opts.Caps = *o.caps
		desc.Caps = *o.caps
	}
	desc.Factory = func() driver.Driver {
		md := mock.New(opts)
		h.mu.Lock()
		h.mocks = append(h.mocks, md)
		h.mu.Unlock()
		return md
	}

	reg := driver.NewRegistry()
	if err := reg.RegisterDescriptor(desc); err != nil {
		t.Fatalf("注册 mock 驱动失败: %v", err)
	}

	spool := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatalf("创建暂存目录失败: %v", err)
	}
	svc, err := service.New(service.Options{
		Store: db, Secrets: secrets, Registry: reg, SpoolDir: spool,
	})
	if err != nil {
		t.Fatalf("构造服务层失败: %v", err)
	}

	s := New(Options{Services: svc, Logger: newQALogger(logs)})
	h.s, h.svc, h.h = s, svc, s.Handler()

	// service 层的事件走 slog.Default()（service.Options 没有 Logger 字段），
	// 要把默认 logger 也接到同一个缓冲，才能断言 files.conflict.probe_capped 这类
	// 服务层可观测性要求。本包测试不并行，故全局替换是安全的；cleanup 恢复原值。
	prevDefault := slog.Default()
	slog.SetDefault(newQALogger(logs))
	t.Cleanup(func() { slog.SetDefault(prevDefault) })

	rec := h.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "acc1",
		"credentials": map[string]string{"user": "u", "pass": "p"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置账号失败: %d %s", rec.Code, rec.Body.String())
	}
	h.accID = h.stringField(rec, "id")
	if h.accID == "" {
		t.Fatalf("预置账号响应缺 id: %s", rec.Body.String())
	}
	return h
}

// qaEnvelope 是响应壳（code 在成功时是数字 0、失败时是字符串错误码，故用 RawMessage）。
type qaEnvelope struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	TraceID string          `json:"traceId"`
	Data    json.RawMessage `json:"data"`
}

// codeString 把 code 归一成字符串（数字 0 → "0"）。
func (e qaEnvelope) codeString() string {
	return strings.Trim(strings.TrimSpace(string(e.Code)), `"`)
}

// decodeQA 解析响应壳（不依赖其它测试文件的 decodeEnvelope）。
func (h *qaHarness) decodeQA(rec *httptest.ResponseRecorder) qaEnvelope {
	h.t.Helper()
	var e qaEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		h.t.Fatalf("响应不是合法 JSON：%v\n%s", err, rec.Body.String())
	}
	return e
}

// do 发一个请求（非 GET 自动带 CSRF 头）。body 可省略（等价于空体）。
func (h *qaHarness) do(method, target string, body ...any) *httptest.ResponseRecorder {
	h.t.Helper()
	var b any
	if len(body) > 0 {
		b = body[0]
	}
	return h.doWithHeaders(method, target, b, nil)
}

// doWithHeaders 是 do 的带请求头版本（Idempotency-Key 等）。
func (h *qaHarness) doWithHeaders(method, target string, body any, hdrs map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			h.t.Fatalf("序列化请求体失败: %v", err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, rd)
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("X-CSD-Request", "1")
		req.Header.Set("Origin", "http://localhost:5244")
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec
}

// expect 断言状态码并返回 data。
func (h *qaHarness) expect(rec *httptest.ResponseRecorder, want int) json.RawMessage {
	h.t.Helper()
	if rec.Code != want {
		h.t.Fatalf("状态码 = %d，期望 %d；响应体：%s", rec.Code, want, rec.Body.String())
	}
	return h.decodeQA(rec).Data
}

// expectNoBody 断言状态码（204 等无响应体的场景）。
func (h *qaHarness) expectNoBody(rec *httptest.ResponseRecorder, want int) {
	h.t.Helper()
	if rec.Code != want {
		h.t.Fatalf("状态码 = %d，期望 %d；响应体：%s", rec.Code, want, rec.Body.String())
	}
}

// expectCode 断言状态码 + 错误码。
func (h *qaHarness) expectCode(rec *httptest.ResponseRecorder, wantStatus int, wantCode model.Code) json.RawMessage {
	h.t.Helper()
	data := h.expect(rec, wantStatus)
	if got := h.decodeQA(rec).codeString(); got != string(wantCode) {
		h.t.Fatalf("错误码 = %q，期望 %q；响应体：%s", got, wantCode, rec.Body.String())
	}
	return data
}

// stringField 取 data 里的字符串字段。
func (h *qaHarness) stringField(rec *httptest.ResponseRecorder, key string) string {
	h.t.Helper()
	var m map[string]any
	if err := json.Unmarshal(h.decodeQA(rec).Data, &m); err != nil {
		h.t.Fatalf("data 不是对象：%v", err)
	}
	s, _ := m[key].(string)
	return s
}

// vpath 拼虚拟路径。
func (h *qaHarness) vpath(rel string) string {
	if rel == "" {
		return "/mock/acc1"
	}
	return "/mock/acc1/" + rel
}

// qaChallenge 是三处签发点共用的 403 data 形状（openapi ConfirmChallenge）。
type qaChallenge struct {
	ConfirmToken string  `json:"confirmToken"`
	ExpiresAt    int64   `json:"expiresAt"`
	ConfirmWord  *string `json:"confirmWord"`
	Reason       string  `json:"reason"`
	Impact       struct {
		Files  int64    `json:"files"`
		Bytes  int64    `json:"bytes"`
		Sample []string `json:"sample"`
	} `json:"impact"`
}

// mustChallenge 断言 403 SYS_CONFIRM_REQUIRED 并解出挑战。
func (h *qaHarness) mustChallenge(rec *httptest.ResponseRecorder) qaChallenge {
	h.t.Helper()
	if rec.Code != http.StatusForbidden {
		h.t.Fatalf("状态码 = %d，期望 403（SYS_CONFIRM_REQUIRED）；响应体：%s", rec.Code, rec.Body.String())
	}
	env := h.decodeQA(rec)
	if env.codeString() != string(model.CodeSysConfirmRequired) {
		h.t.Fatalf("错误码 = %q，期望 %q", env.Code, model.CodeSysConfirmRequired)
	}
	var ch qaChallenge
	if err := json.Unmarshal(env.Data, &ch); err != nil {
		h.t.Fatalf("挑战对象解析失败：%v\n%s", err, env.Data)
	}
	if ch.ConfirmToken == "" || ch.ExpiresAt == 0 {
		h.t.Fatalf("挑战缺少 confirmToken/expiresAt：%s", env.Data)
	}
	return ch
}

// mockDriver 返回 handler 实际使用的 mock 驱动实例（可断言 CallCount）。
//
// 不能走 svc.Driver()：service 把驱动包进了 driver.guarded（能力闸门/panic 隔离），
// 拿到的类型不是 *mock.Driver。工厂侧的存档与 handler 用的是同一个对象。
func (h *qaHarness) mockDriver() *mock.Driver {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.mocks) == 0 {
		h.t.Fatal("还没有创建 mock 驱动实例（先发一个会触达驱动的请求）")
	}
	return h.mocks[0]
}

// statSize 走 GET /files/stat 读条目字节数（顺带验证既有端点未被破坏）。
func (h *qaHarness) statSize(rel string) int64 {
	h.t.Helper()
	rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath(rel)), nil)
	data := h.expect(rec, http.StatusOK)
	var ent struct {
		IsDir bool  `json:"isDir"`
		Size  int64 `json:"size"`
	}
	if err := json.Unmarshal(data, &ent); err != nil {
		h.t.Fatalf("stat 解析失败：%v", err)
	}
	return ent.Size
}

// seedIndexNodes 直接往索引里写节点行（搜索用）。
//
// ParentID 刻意留 nil（= SQL NULL），与对账 poll 路径建行的形态一致——
// 这样"实现偷偷依赖 parent_id 建树/子树"就会被暴露。
func (h *qaHarness) seedIndexNodes(nodes []model.Node) {
	h.t.Helper()
	for i := range nodes {
		nodes[i].AccountID = h.accID
		if nodes[i].Origin == "" {
			nodes[i].Origin = model.OriginCloudScan
		}
		if nodes[i].MtimeCloud == 0 {
			nodes[i].MtimeCloud = 1700000000000
		}
		if !nodes[i].SizeKnown {
			nodes[i].SizeKnown = true
		}
	}
	if err := h.svc.Store().Nodes().UpsertBatch(context.Background(), nodes); err != nil {
		h.t.Fatalf("写入索引节点失败: %v", err)
	}
}

// seedSyncRoot 直接落库一个同步盘（挂载校验不在本文件的职责内）。
func (h *qaHarness) seedSyncRoot(id, cloudRelPath string) *model.SyncRoot {
	h.t.Helper()
	local := filepath.Join(h.dir, "local-"+id)
	if err := os.MkdirAll(local, 0o755); err != nil {
		h.t.Fatalf("建本地目录失败: %v", err)
	}
	root := &model.SyncRoot{
		ID: id, AccountID: h.accID, CloudRelPath: cloudRelPath, LocalPath: local,
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror, State: model.SyncRootActive,
	}
	if err := h.svc.Store().SyncRoots().Create(context.Background(), root); err != nil {
		h.t.Fatalf("落库同步盘 %s 失败: %v", id, err)
	}
	return root
}

// manySeed 造 dir 目录 + n 个 1 字节文件。
func manySeed(dir string, n int) []mock.SeedFile {
	out := make([]mock.SeedFile, 0, n+1)
	out = append(out, mock.SeedFile{Path: dir + "/"})
	for i := 0; i < n; i++ {
		out = append(out, mock.SeedFile{Path: fmt.Sprintf("%s/f%03d.txt", dir, i), Size: 1})
	}
	return out
}

// ---------------- A. 删除确认流 ----------------

// TestQA_DeleteConfirmCountsMissingPaths 对应 A1：
// 51 条（**含不存在的路径**）必须触发 403 且 impact.files==51；50 条直接执行。
//
// 为什么这条最重要：若实现只用"存在的条目"计数，客户端把 51 条里混进 30 条已删路径，
// 就能把 files 压到 21 而绕过确认流——安全门槛形同不存在。
func TestQA_DeleteConfirmCountsMissingPaths(t *testing.T) {
	seed := manySeed("many", 21) // 21 个真实文件
	h := newQAHarness(t, qaOpts{seed: seed})

	build := func(existing, missing int) []string {
		out := make([]string, 0, existing+missing)
		for i := 0; i < existing; i++ {
			out = append(out, h.vpath(fmt.Sprintf("many/f%03d.txt", i)))
		}
		for i := 0; i < missing; i++ {
			out = append(out, h.vpath(fmt.Sprintf("gone/nope%02d.txt", i)))
		}
		return out
	}

	// ① 51 条：21 存在 + 30 不存在 → 403，files 必须是 51（不是 21）。
	rec := h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": build(21, 30), "mode": "trash"})
	ch := h.mustChallenge(rec)
	if ch.Impact.Files != 51 {
		t.Fatalf("impact.files = %d，期望 51（不存在的路径也必须计数）；否则「51 条里混已删路径」可绕过确认", ch.Impact.Files)
	}
	if ch.ConfirmWord != nil {
		t.Fatalf("trash 不得下发确认词，实际 %q", *ch.ConfirmWord)
	}
	if len(ch.Impact.Sample) > 5 {
		t.Fatalf("impact.sample = %d 条，契约上限 5", len(ch.Impact.Sample))
	}
	if ch.Reason == "" {
		t.Fatal("挑战缺 reason（前端禁止自造文案，必须由服务端下发）")
	}

	// ② 50 条：21 存在 + 29 不存在 → 不触发确认，直接执行。
	data := h.expect(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": build(21, 29), "mode": "trash"}), http.StatusOK)
	var res model.BatchResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("BatchResult 解析失败：%v", err)
	}
	if len(res.Succeeded) != 21 || len(res.Failed) != 29 {
		t.Fatalf("50 条删除结果 = ok:%d failed:%d，期望 ok:21 failed:29", len(res.Succeeded), len(res.Failed))
	}
	for _, f := range res.Failed {
		if f.Code != string(model.CodeCloudNotFound) {
			t.Fatalf("不存在路径的失败码 = %q，期望 %q", f.Code, model.CodeCloudNotFound)
		}
	}
}

// TestQA_DeleteTokenIsSingleUse 对应 A2：同一 confirmToken 用第二次必须 409 SYS_CONFIRM_STALE。
func TestQA_DeleteTokenIsSingleUse(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: manySeed("many", 51)})

	paths := make([]string, 0, 51)
	for i := 0; i < 51; i++ {
		paths = append(paths, h.vpath(fmt.Sprintf("many/f%03d.txt", i)))
	}
	body := map[string]any{"paths": paths, "mode": "trash"}
	ch := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete", body))

	replay := map[string]any{"paths": paths, "mode": "trash", "confirmToken": ch.ConfirmToken}

	// 第一次重放：令牌有效 → 200。
	h.expect(h.do(http.MethodPost, "/api/v1/files/delete", replay), http.StatusOK)

	// 第二次重放（同一 token，且路径集合已不存在）→ 409。
	h.expectCode(h.do(http.MethodPost, "/api/v1/files/delete", replay),
		http.StatusConflict, model.CodeSysConfirmStale)
}

// TestQA_DeleteTokenStaleWhenImpactChanges 对应 A3：
// 拿到 token 后目录里多出一个条目 → 影响面变化 → 409。
func TestQA_DeleteTokenStaleWhenImpactChanges(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: manySeed("many", 60)})

	// 单个目录 path：展开 61 条（目录自身 + 60 子项）→ 触发确认。
	body := map[string]any{"paths": []string{h.vpath("many")}, "mode": "trash"}
	ch := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete", body))
	if ch.Impact.Files != 61 {
		t.Fatalf("impact.files = %d，期望 61", ch.Impact.Files)
	}

	// 影响面变化：目标目录里新增一个子目录。
	rec := h.do(http.MethodPost, "/api/v1/files/mkdir", map[string]string{"path": h.vpath("many/newdir")})
	if rec.Code != http.StatusCreated {
		t.Fatalf("mkdir 状态码 = %d：%s", rec.Code, rec.Body.String())
	}

	h.expectCode(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{h.vpath("many")}, "mode": "trash", "confirmToken": ch.ConfirmToken}),
		http.StatusConflict, model.CodeSysConfirmStale)
}

// TestQA_DeleteTokenBoundToPathSet 对应 A4：
// 令牌必须绑定"具体那一组路径"，A 集合的 token 不能用于 B 集合（哪怕条目数与字节数相同）。
func TestQA_DeleteTokenBoundToPathSet(t *testing.T) {
	h := newQAHarness(t, qaOpts{})

	setA := make([]string, 0, 51)
	setB := make([]string, 0, 51)
	for i := 0; i < 51; i++ {
		setA = append(setA, h.vpath(fmt.Sprintf("xa/a%02d.txt", i)))
		setB = append(setB, h.vpath(fmt.Sprintf("xb/b%02d.txt", i)))
	}

	// 先证明 A 集合的 token 对 A 本身有效（否则下面的 409 可能只是"令牌本来就不对"）。
	chA := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": setA, "mode": "trash"}))
	if chA.Impact.Files != 51 || chA.Impact.Bytes != 0 {
		t.Fatalf("A 集合影响面 = files:%d bytes:%d，期望 51/0", chA.Impact.Files, chA.Impact.Bytes)
	}
	h.expect(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": setA, "mode": "trash", "confirmToken": chA.ConfirmToken}), http.StatusOK)

	// 再取一个新 token，重放到 B 集合（数量、字节数完全相同）。
	chA2 := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": setA, "mode": "trash"}))
	h.expectCode(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": setB, "mode": "trash", "confirmToken": chA2.ConfirmToken}),
		http.StatusConflict, model.CodeSysConfirmStale)
}

// TestQA_DeleteTrashUnsupportedIs501WithoutSideEffect 对应 A5：
// 驱动声明 SupportsTrash=false + mode=trash → 501，且**零副作用**：
// 目标仍在（Stat 200）、驱动 Delete 调用 0 次、响应无 BatchResult（failed[] 不被污染）。
func TestQA_DeleteTrashUnsupportedIs501WithoutSideEffect(t *testing.T) {
	caps := mock.DefaultCapability()
	caps.SupportsTrash = false // 关键：DriveID 已带，不会被 mock.New 回落成默认能力
	h := newQAHarness(t, qaOpts{
		seed: []mock.SeedFile{{Path: "keep/a.txt", Content: []byte("abc")}},
		caps: &caps,
	})
	if h.mockDriver().Capability().SupportsTrash {
		t.Fatal("夹具失效：驱动仍声明支持回收站，本用例无法验证能力闸门")
	}

	rec := h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{h.vpath("keep/a.txt")}, "mode": "trash"})
	env := h.decodeQA(rec)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("状态码 = %d，期望 501（DRIVER_UNSUPPORTED 经 unsupportedTo501 重映射）；响应体：%s",
			rec.Code, rec.Body.String())
	}
	if env.codeString() != string(model.CodeDriverUnsupported) {
		t.Fatalf("错误码 = %q，期望 %q", env.Code, model.CodeDriverUnsupported)
	}
	// failed[] 不被污染：501 是整批拒绝，不应带部分结果。
	if s := strings.TrimSpace(string(env.Data)); s != "" && s != "null" {
		t.Fatalf("501 响应不该带 data（BatchResult 污染）：%s", s)
	}
	// 零副作用：驱动一次 Delete 都没发生，文件仍在。
	if n := h.mockDriver().CallCount("Delete"); n != 0 {
		t.Fatalf("驱动 Delete 调用 %d 次，期望 0（trash 不支持必须在签发/执行前拒绝）", n)
	}
	h.expect(h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("keep/a.txt")), nil),
		http.StatusOK)
}

// TestQA_DeletePermanentConfirmWordAndOrder 对应 A6 + A7：
//   - 小批量永久删除（1 文件 < 50 且 < 1GB）也必须进确认流（A7）；
//   - 挑战下发「永久删除」；缺词/错词 400；正确词 200；
//   - **顺序**：错词不该烧掉令牌（词校验在消费令牌之前），同一 token 换正确词仍可成功。
func TestQA_DeletePermanentConfirmWordAndOrder(t *testing.T) {
	h := newQAHarness(t, qaOpts{
		seed: []mock.SeedFile{{Path: "small/a.txt", Content: []byte("hello")}},
	})

	target := h.vpath("small/a.txt")
	ch := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{target}, "mode": "permanent"}))
	if ch.ConfirmWord == nil || *ch.ConfirmWord != "永久删除" {
		t.Fatalf("permanent 必须下发确认词「永久删除」，实际 %v", ch.ConfirmWord)
	}
	if ch.Impact.Files != 1 {
		t.Fatalf("impact.files = %d，期望 1", ch.Impact.Files)
	}

	// 缺词 → 400，且提示里必须出现确认词原文（前端靠它渲染输入框）。
	rec := h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{target}, "mode": "permanent", "confirmToken": ch.ConfirmToken})
	data := h.expectCode(rec, http.StatusBadRequest, model.CodeParamInvalid)
	if !strings.Contains(h.decodeQA(rec).Message, "永久删除") {
		t.Fatalf("缺词提示未包含「永久删除」：%s", h.decodeQA(rec).Message)
	}
	_ = data

	// 错词 → 400。
	h.expectCode(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{target}, "mode": "permanent",
			"confirmToken": ch.ConfirmToken, "confirmWord": "确认删除"}),
		http.StatusBadRequest, model.CodeParamInvalid)

	// 同一个 token + 正确词 → 200。若错词已经烧掉令牌，这里会是 409（设计明确禁止）。
	h.expect(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{target}, "mode": "permanent",
			"confirmToken": ch.ConfirmToken, "confirmWord": "永久删除"}), http.StatusOK)

	// 文件真的没了。
	if rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(target), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("永久删除后 stat 状态码 = %d，期望 404：%s", rec.Code, rec.Body.String())
	}
}

// ---------------- B. move / copy ----------------

// TestQA_MovePrefixTrapAndIntoSelf 对应 B8 + B9：
//   - `a/b` 与 `a/bc` 不是父子（dst=/a/bc + src=/a/b 必须成功）；
//   - dst=/a/b/sub + src=/a/b 必须 400 PARAM_MOVE_INTO_SELF；
//   - dst == src、dst 是 src 的祖先 也 400。
func TestQA_MovePrefixTrapAndIntoSelf(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "a/b/inner.txt", Content: []byte("x")},
		{Path: "a/bc/other.txt", Content: []byte("y")},
	}})

	// ① dst 是 src 的后代 → 400（任何副作用之前整批拒绝）。
	h.expectCode(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("a/b")}, "dst": h.vpath("a/b/sub")}),
		http.StatusBadRequest, model.CodeParamMoveIntoSelf)

	// ② 前缀陷阱：a/bc 不是 a/b 的子目录 → 必须成功（不是 400）。
	data := h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("a/b")}, "dst": h.vpath("a/bc")}), http.StatusOK)
	var mv model.MoveResult
	if err := json.Unmarshal(data, &mv); err != nil {
		t.Fatalf("MoveResult 解析失败：%v", err)
	}
	if len(mv.Succeeded) != 1 || mv.Succeeded[0] != h.vpath("a/b") {
		t.Fatalf("前缀陷阱误判：succeeded=%v failed=%+v（a/b 与 a/bc 不是父子关系）", mv.Succeeded, mv.Failed)
	}
	// 目标位置真的出现了 b/inner.txt。
	h.expect(h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("a/bc/b/inner.txt")), nil),
		http.StatusOK)

	// ③ dst == src → 400。
	h.expectCode(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("a/bc/b")}, "dst": h.vpath("a/bc/b")}),
		http.StatusBadRequest, model.CodeParamMoveIntoSelf)

	// ④ dst 是 src 的祖先 → 400（会形成环 / 空操作）。
	h.expectCode(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("a/bc/b")}, "dst": h.vpath("a/bc")}),
		http.StatusBadRequest, model.CodeParamMoveIntoSelf)
}

// TestQA_MoveCrossAccountIs501AndNoDeadTask 对应 B10：
// 跨账号 → 501（诚实拒绝），且不得产生任何 transfer_tasks 行。
// 契约说"受理并返回任务 ID"，但 relay 引擎不存在——造死任务是假成功。
func TestQA_MoveCrossAccountIs501AndNoDeadTask(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "src/x.txt", Content: []byte("x")},
	}})

	// 建第二个账号（同一 mock 驱动）。
	rec := h.do(http.MethodPost, "/api/v1/accounts", map[string]any{"driveId": "mock", "alias": "acc2"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("建 acc2 失败：%d %s", rec.Code, rec.Body.String())
	}

	before := h.transferTaskCount()

	h.expectCode(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("src/x.txt")}, "dst": "/mock/acc2/dst"}),
		http.StatusNotImplemented, model.CodeDriverUnsupported)

	if after := h.transferTaskCount(); after != before {
		t.Fatalf("跨账号移动产生了 %d 条 transfer_tasks（前 %d 后 %d）：不该建死任务",
			after-before, before, after)
	}
}

// transferTaskCount 汇总 transfer_tasks 总数。
func (h *qaHarness) transferTaskCount() int64 {
	h.t.Helper()
	m, err := h.svc.Store().Transfers().CountByState(context.Background())
	if err != nil {
		h.t.Fatalf("统计传输任务失败: %v", err)
	}
	var total int64
	for _, n := range m {
		total += n
	}
	return total
}

// TestQA_MoveCloudNested 对应 B11：目标落在**另一个**同步盘内 → 400 PARAM_CLOUD_NESTED。
//
// 陷阱：路径段里的是账号**别名**，而 sync_roots.account_id 存的是账号 **ID**。
// 若实现拿别名去比 account_id，这条校验会静默失效（一条盘都匹配不上）。
// 因此本用例先断言别名 != 账号 ID，再验校验真的生效。
func TestQA_MoveCloudNested(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "A/x.txt", Content: []byte("x")},
		{Path: "A/sub/"},
		{Path: "B/"},
	}})

	if h.accID == "acc1" {
		t.Fatalf("夹具失效：账号 ID 与别名相同（%q），无法验出「用别名比 account_id」的缺陷", h.accID)
	}
	h.seedSyncRoot("root-A", "A")
	h.seedSyncRoot("root-B", "B")

	h.expectCode(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("A/x.txt")}, "dst": h.vpath("B")}),
		http.StatusBadRequest, model.CodeParamCloudNested)

	// 反向对照：同一盘内移动不该被拦（证明上面的 400 是盘归属判定而不是别的原因）。
	h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("A/x.txt")}, "dst": h.vpath("A/sub")}), http.StatusOK)
}

// TestQA_CopyWithoutNativeSupport 对应 B12：
// SupportsCopy=false → 逐条 failed{DRIVER_UNSUPPORTED} 且 degraded=false（不伪装成"下载→上传"成功）。
func TestQA_CopyWithoutNativeSupport(t *testing.T) {
	caps := mock.DefaultCapability()
	caps.SupportsCopy = false
	h := newQAHarness(t, qaOpts{
		seed: []mock.SeedFile{{Path: "src/x.txt", Content: []byte("x")}, {Path: "dst/"}},
		caps: &caps,
	})
	if h.mockDriver().Capability().SupportsCopy {
		t.Fatal("夹具失效：驱动仍声明支持复制")
	}

	data := h.expect(h.do(http.MethodPost, "/api/v1/files/copy",
		map[string]any{"srcs": []string{h.vpath("src/x.txt")}, "dst": h.vpath("dst")}), http.StatusOK)
	var cp model.CopyResult
	if err := json.Unmarshal(data, &cp); err != nil {
		t.Fatalf("CopyResult 解析失败：%v", err)
	}
	if cp.Degraded {
		t.Fatal("degraded 必须为 false：本期没有下载→上传降级实现，谎报 true 会让前端误判")
	}
	if len(cp.Succeeded) != 0 || len(cp.Failed) != 1 {
		t.Fatalf("期望逐条失败：ok=%v failed=%+v", cp.Succeeded, cp.Failed)
	}
	if cp.Failed[0].Code != string(model.CodeDriverUnsupported) {
		t.Fatalf("失败码 = %q，期望 %q", cp.Failed[0].Code, model.CodeDriverUnsupported)
	}
	// 不得真的复制出东西。
	if rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("dst/x.txt")), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("无原生复制的驱动竟然复制成功（stat=%d）", rec.Code)
	}
}

// TestQA_MoveConflictPolicies 对应 B13：skip 不覆盖 / overwrite 覆盖 / ask 逐条 CLOUD_CONFLICT / rename 生成新名。
func TestQA_MoveConflictPolicies(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "dst/"},
		{Path: "dst/same.txt", Content: []byte("old")}, // 3 字节
		{Path: "p1/same.txt", Content: []byte("brandnew")},
		{Path: "p2/same.txt", Content: []byte("brandnew")},
		{Path: "p3/same.txt", Content: []byte("brandnew")},
		{Path: "p4/same.txt", Content: []byte("brandnew")}, // 8 字节
	}})

	// ① ask（缺省）：该条 failed{CLOUD_CONFLICT}，整体仍 200。
	data := h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("p1/same.txt")}, "dst": h.vpath("dst")}), http.StatusOK)
	var ask model.MoveResult
	if err := json.Unmarshal(data, &ask); err != nil {
		t.Fatalf("ask 结果解析失败：%v", err)
	}
	if len(ask.Succeeded) != 0 || len(ask.Failed) != 1 || ask.Failed[0].Code != string(model.CodeCloudConflict) {
		t.Fatalf("ask 策略应逐条 failed{CLOUD_CONFLICT}，实际 ok=%v failed=%+v", ask.Succeeded, ask.Failed)
	}

	// ② skip：计 succeeded 且**不覆盖**（目标仍 3 字节）。
	data = h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("p2/same.txt")}, "dst": h.vpath("dst"), "conflictPolicy": "skip"}),
		http.StatusOK)
	var skip model.MoveResult
	_ = json.Unmarshal(data, &skip)
	if len(skip.Succeeded) != 1 {
		t.Fatalf("skip 应计 succeeded（已是期望状态），实际 ok=%v failed=%+v", skip.Succeeded, skip.Failed)
	}
	if got := h.statSize("dst/same.txt"); got != 3 {
		t.Fatalf("skip 覆盖了目标：size = %d，期望 3（原内容）", got)
	}

	// ③ overwrite：覆盖成功（目标变 8 字节）。
	data = h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("p3/same.txt")}, "dst": h.vpath("dst"), "conflictPolicy": "overwrite"}),
		http.StatusOK)
	var ow model.MoveResult
	_ = json.Unmarshal(data, &ow)
	if len(ow.Succeeded) != 1 {
		t.Fatalf("overwrite 应成功，实际 ok=%v failed=%+v", ow.Succeeded, ow.Failed)
	}
	if got := h.statSize("dst/same.txt"); got != 8 {
		t.Fatalf("overwrite 未生效：size = %d，期望 8", got)
	}

	// ④ rename：生成 "same (1).txt"。
	h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("p4/same.txt")}, "dst": h.vpath("dst"), "conflictPolicy": "rename"}),
		http.StatusOK)
	h.expect(h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("dst/same (1).txt")), nil),
		http.StatusOK)
}

// TestQA_MoveCaseCollisionLandsInFailed 记录一处**契约与实现的口径差异**：
// openapi `/files/move` 的 400 描述里列了 `PARAM_CASE_COLLISION`，但设计与实现都把它
// 当成**逐条失败**（`failed[]{PARAM_CASE_COLLISION}`，整体 200）——按设计 §R5.4，
// 这才能在批量里"其它路径继续成功"。本用例固定实现口径，供契约回写时对齐。
func TestQA_MoveCaseCollisionLandsInFailed(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "dst/Same.txt", Content: []byte("old")},
		{Path: "x/same.txt", Content: []byte("new!")},
	}})

	data := h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("x/same.txt")}, "dst": h.vpath("dst")}), http.StatusOK)
	var mv model.MoveResult
	if err := json.Unmarshal(data, &mv); err != nil {
		t.Fatalf("MoveResult 解析失败：%v", err)
	}
	if len(mv.Succeeded) != 0 || len(mv.Failed) != 1 || mv.Failed[0].Code != string(model.CodeParamCaseCollision) {
		t.Fatalf("大小写碰撞应逐条 failed{PARAM_CASE_COLLISION}（整体 200），实际 ok=%v failed=%+v",
			mv.Succeeded, mv.Failed)
	}
	// 目标没被覆盖。
	if got := h.statSize("dst/Same.txt"); got != 3 {
		t.Fatalf("大小写碰撞时目标被改写了：size=%d，期望 3", got)
	}
}

// TestQA_MoveCaseCollisionBeyondFirstPage 探边界：目标目录条目数超过驱动分页上限（1000）时，
// 大小写碰撞检测还灵不灵。
//
// 设计 §R5.4 与契约都要求「目标目录里已有仅大小写不同的同名项 → 该条 failed{PARAM_CASE_COLLISION}
// （Windows 落盘会撞，必须在云端就拒绝）」，没有规模豁免。而实现用**一次** List（Limit=1000、
// 不翻页，见 internal/service/files_batch.go 的 listNameMap）建碰撞表——超过 1000 条的目标目录
// 里，排在第二页之后的同名项会被漏判，于是"看起来做了、其实只做了前 1000 条"。
//
// 构造：dst 有 1000 个 a####.txt（排在前）+ zzz.txt（排在第 1001 位）+ 源 ZZZ.txt。
// 期望：failed{PARAM_CASE_COLLISION}。若实际是 succeeded，说明碰撞检测只覆盖首页。
func TestQA_MoveCaseCollisionBeyondFirstPage(t *testing.T) {
	seed := make([]mock.SeedFile, 0, 1003)
	seed = append(seed, mock.SeedFile{Path: "dst/"})
	for i := 0; i < 1000; i++ {
		seed = append(seed, mock.SeedFile{Path: fmt.Sprintf("dst/a%04d.txt", i), Size: 1})
	}
	seed = append(seed, mock.SeedFile{Path: "dst/zzz.txt", Size: 1})
	seed = append(seed, mock.SeedFile{Path: "src/ZZZ.txt", Size: 1})
	h := newQAHarness(t, qaOpts{seed: seed})

	data := h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("src/ZZZ.txt")}, "dst": h.vpath("dst")}), http.StatusOK)
	var mv model.MoveResult
	if err := json.Unmarshal(data, &mv); err != nil {
		t.Fatalf("MoveResult 解析失败：%v", err)
	}
	if len(mv.Failed) != 1 || mv.Failed[0].Code != string(model.CodeParamCaseCollision) {
		t.Fatalf("目标目录 >1000 条时大小写碰撞被漏判：ok=%v failed=%+v。"+
			"listNameMap 只 List 了首页（Limit=1000、未翻页），"+
			"排在第二页的大小写同名项进不了碰撞表 → 云端不拒绝 → Windows 落盘会撞",
			mv.Succeeded, mv.Failed)
	}
}

// TestQA_MoveCollisionProbeListsTargetOnce 锁住 U10 修复的**第二个要求**（设计 §R5.4）：
// 目标目录的 `name_lower` 集合必须在**同一请求内按目录缓存一次**，
// 不能每条 src 都重新全量列举（100 个 src × 1000 条目录 = 100 次列举）。
//
// 观测口径与实现无关：用 mock 的 List 调用计数增量——一次 move（3 个 src、同一 dst）
// 只允许对目标目录列举 1 次。若有人把"翻页"写成"每条 src 各翻一遍"，这里会红。
func TestQA_MoveCollisionProbeListsTargetOnce(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "dst/x.txt", Content: []byte("x")},
		{Path: "s1/a.txt", Content: []byte("a")},
		{Path: "s2/b.txt", Content: []byte("b")},
		{Path: "s3/c.txt", Content: []byte("c")},
	}})

	before := h.mockDriver().CallCount("List")
	h.expect(h.do(http.MethodPost, "/api/v1/files/move", map[string]any{
		"srcs": []string{h.vpath("s1/a.txt"), h.vpath("s2/b.txt"), h.vpath("s3/c.txt")},
		"dst":  h.vpath("dst"),
	}), http.StatusOK)
	if n := h.mockDriver().CallCount("List") - before; n != 1 {
		t.Fatalf("一次 move 对目标目录列举了 %d 次，期望 1 次（按目录缓存 name_lower 集合，"+
			"否则 N 个 src 就是 N 次全目录列举）", n)
	}
}

// TestQA_MoveCaseCollisionProbeCapped 锁住 U10 的**第三要求**（设计 §R5.4）：超预算 fail-closed。
//
// 目标目录条目数超过 `conflictProbeMaxEntries=5000` 时，无法证明"没有仅大小写不同的同名项"，
// 正确行为是**逐条失败**（`failed{SYS_INTERNAL}`，整体 200 —— 不是整批 5xx：
// 这是环境事实而非缺陷，且 `failed[]` 是前端已有的常规失败通道），**不是**当作家没碰撞照常移动。
//
// 关键断言不是"返回码对不对"，而是**顺序**（§R5.4 明写：探测必须在任何驱动写操作之前）：
// 提交 2 个 src，若实现在"移动完前几条"之后才发现 capped，就会出现"用户看到 1 条失败、
// 实际已动了几条"的半执行状态。因此这里直接断言驱动 `Move` 调用计数为 **0**——
// 光断言响应体抓不到半执行。
//
// **为什么必须是 2 个 src**：1 个 src 时，"整体拒绝"与"逐条失败"恰好同形（都表现为
// "没有任何一条成功"），区分不出第三种错误实现——**首条 capped 就 return 的 fail-fast**
// （那种实现只在 failed[] 里留 1 条，第 2 条凭空消失）。所以这里额外断言
// `len(failed)==2` 且 `failed[].path` 是**用户提交的 path**（不是展开后的子路径：
// BatchResult.path 是给「逐条重试」用的，写成子路径会让重试重发用户从未提交过的路径）。
//
// 本用例还顺带保证「批量语义没有被降级成整批拒绝」：若有人把 capped 改成请求级 5xx，
// 它会**同时红两处**（`succeeded`/`failed` 字段整体消失、code 断言拿不到值）。
//
// 【状态】待 Engineer 实现 U10 后转绿（当前为红色，属预期）。
func TestQA_MoveCaseCollisionProbeCapped(t *testing.T) {
	seed := make([]mock.SeedFile, 0, 5005)
	seed = append(seed, mock.SeedFile{Path: "dst/"})
	for i := 0; i < 5001; i++ {
		seed = append(seed, mock.SeedFile{Path: fmt.Sprintf("dst/a%04d.txt", i), Size: 1})
	}
	seed = append(seed, mock.SeedFile{Path: "src/a.txt", Size: 1})
	seed = append(seed, mock.SeedFile{Path: "src/b.txt", Size: 1})
	h := newQAHarness(t, qaOpts{seed: seed})

	submitted := []string{h.vpath("src/a.txt"), h.vpath("src/b.txt")}
	data := h.expect(h.do(http.MethodPost, "/api/v1/files/move", map[string]any{
		"srcs": submitted,
		"dst":  h.vpath("dst"),
	}), http.StatusOK)
	var mv model.MoveResult
	if err := json.Unmarshal(data, &mv); err != nil {
		t.Fatalf("MoveResult 解析失败：%v", err)
	}
	if len(mv.Succeeded) != 0 {
		t.Fatalf("目标目录 5001 条、碰撞校验未完成时仍然移动成功（succeeded=%v）："+
			"应 fail-closed 而不是赌没有碰撞", mv.Succeeded)
	}
	if len(mv.Failed) != len(submitted) {
		t.Fatalf("超预算时 failed 覆盖 %d/%d 条 src（failed=%+v）："+
			"每条提交的 src 都必须有一条失败记录，"+
			"只留 1 条说明实现是「首条 capped 就 return」的 fail-fast，第 2 条凭空消失",
			len(mv.Failed), len(submitted), mv.Failed)
	}
	seen := make(map[string]bool, len(mv.Failed))
	for _, f := range mv.Failed {
		if f.Code != string(model.CodeSysInternal) {
			t.Fatalf("超预算的失败码 = %q，期望 %q（failed=%+v）",
				f.Code, model.CodeSysInternal, mv.Failed)
		}
		// 粒度：failed[].path 必须是用户提交的 path，不是展开后的子路径。
		ok := false
		for _, p := range submitted {
			if f.Path == p {
				ok = true
				break
			}
		}
		if !ok {
			t.Fatalf("failed[].path = %q，不在用户提交的路径集 %v 内"+
				"（BatchResult.path 是给逐条重试用的，不能是展开后的子路径）", f.Path, submitted)
		}
		if seen[f.Path] {
			t.Fatalf("failed[] 里重复出现同一个 path: %s", f.Path)
		}
		seen[f.Path] = true
	}
	// 顺序要求：探测在任何写之前 → 一次 Move 都不许发生。
	if n := h.mockDriver().CallCount("Move"); n != 0 {
		t.Fatalf("碰撞探测超预算后仍执行了 %d 次 Move：探测必须在任何驱动写操作之前完成，"+
			"否则会出现「用户看到 1 条失败、实际已动了几条」的半执行状态", n)
	}
	if !strings.Contains(h.logs.String(), "files.conflict.probe_capped") {
		t.Fatalf("超预算缺 files.conflict.probe_capped 日志（可观测性要求）")
	}
}

// TestQA_MoveIdempotency 对应 B14：
// 同 key 同体 → 不重复执行（驱动 Move 次数不增长）；同 key 异体 → 409；缺 key → 照常执行。
func TestQA_MoveIdempotency(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "dst/"},
		{Path: "m1/x.txt", Content: []byte("x")},
		{Path: "m2/y.txt", Content: []byte("y")},
	}})

	body := map[string]any{"srcs": []string{h.vpath("m1/x.txt")}, "dst": h.vpath("dst")}
	hdr := map[string]string{"Idempotency-Key": "qa-move-1"}

	h.expect(h.doWithHeaders(http.MethodPost, "/api/v1/files/move", body, hdr), http.StatusOK)
	first := h.mockDriver().CallCount("Move")

	// 重放：同 key 同体 → 200 且**不再执行**。
	h.expect(h.doWithHeaders(http.MethodPost, "/api/v1/files/move", body, hdr), http.StatusOK)
	if n := h.mockDriver().CallCount("Move"); n != first {
		t.Fatalf("幂等重放又执行了一次：Move 调用 %d → %d", first, n)
	}

	// 同 key 异体 → 409 SYS_IDEMPOTENCY_CONFLICT。
	h.expectCode(h.doWithHeaders(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("m2/y.txt")}, "dst": h.vpath("dst")}, hdr),
		http.StatusConflict, model.CodeSysIdempotencyConflict)

	// 缺 key → 照常执行（既有裁决：缺头不拒绝，只记警告）。
	h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("m2/y.txt")}, "dst": h.vpath("dst")}), http.StatusOK)
	if n := h.mockDriver().CallCount("Move"); n <= first {
		t.Fatalf("缺 Idempotency-Key 时未执行：Move 调用仍为 %d", n)
	}
	if !strings.Contains(h.logs.String(), "files.idempotency.missing") {
		t.Fatal("缺 Idempotency-Key 未记 files.idempotency.missing 警告")
	}
}

// ---------------- C. search ----------------

// TestQA_SearchTruncation 对应 C15：
// 5001 条命中 → 返回 5000 + truncated=true + maxResults=5000；恰好 5000 条 → truncated=false。
func TestQA_SearchTruncation(t *testing.T) {
	h := newQAHarness(t, qaOpts{})

	bulk := make([]model.Node, 0, 5001)
	for i := 0; i < 5001; i++ {
		name := fmt.Sprintf("bulk%04d.txt", i)
		bulk = append(bulk, model.Node{RelPath: "bulk/" + name, Name: name})
	}
	few := make([]model.Node, 0, 5000)
	for i := 0; i < 5000; i++ {
		name := fmt.Sprintf("few%04d.txt", i)
		few = append(few, model.Node{RelPath: "few/" + name, Name: name, Size: 1})
	}
	h.seedIndexNodes(append(bulk, few...))

	// ① 5001 命中 → 截断。
	data := h.expect(h.do(http.MethodGet, "/api/v1/files/search?q=bulk&scope=account&path="+
		url.QueryEscape(h.vpath("")), nil), http.StatusOK)
	var hit model.SearchResult
	if err := json.Unmarshal(data, &hit); err != nil {
		t.Fatalf("SearchResult 解析失败：%v", err)
	}
	if len(hit.Items) != 5000 || !hit.Truncated {
		t.Fatalf("5001 命中 → items=%d truncated=%v，期望 5000/true", len(hit.Items), hit.Truncated)
	}
	if hit.MaxResults != 5000 {
		t.Fatalf("maxResults = %d，期望 5000（阈值必须服务端回显，前端禁止硬编码）", hit.MaxResults)
	}

	// ② 恰好 5000 命中 → 不截断。
	data = h.expect(h.do(http.MethodGet, "/api/v1/files/search?q=few&scope=account&path="+
		url.QueryEscape(h.vpath("")), nil), http.StatusOK)
	if err := json.Unmarshal(data, &hit); err != nil {
		t.Fatalf("SearchResult 解析失败：%v", err)
	}
	if len(hit.Items) != 5000 || hit.Truncated {
		t.Fatalf("5000 命中 → items=%d truncated=%v，期望 5000/false（边界不该误报截断）",
			len(hit.Items), hit.Truncated)
	}
	// 命中项的 path 必须是完整虚拟路径（SearchItem 遮蔽 Node.path 的关键点）。
	if !strings.HasPrefix(hit.Items[0].Path, "/mock/acc1/") {
		t.Fatalf("搜索命中的 path = %q，期望完整虚拟路径 /mock/acc1/...", hit.Items[0].Path)
	}
}

// TestQA_SearchDeepAndScopeValidation 对应 C17：
// deep=1 → 501 DRIVER_UNSUPPORTED（不静默按索引返回）；scope 非法 → 400（不静默回落）。
func TestQA_SearchDeepAndScopeValidation(t *testing.T) {
	h := newQAHarness(t, qaOpts{})
	h.seedIndexNodes([]model.Node{{RelPath: "d/a.txt", Name: "a.txt"}})

	// deep=1 → 501。
	rec := h.do(http.MethodGet, "/api/v1/files/search?q=a&depth=0&deep=1&scope=account&path="+
		url.QueryEscape(h.vpath("")), nil)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("deep=1 状态码 = %d，期望 501；响应体：%s", rec.Code, rec.Body.String())
	}
	if code := h.decodeQA(rec).codeString(); code != string(model.CodeDriverUnsupported) {
		t.Fatalf("deep=1 错误码 = %q，期望 %q", code, model.CodeDriverUnsupported)
	}

	// scope 非法 → 400（不是静默回落 account）。
	h.expectCode(h.do(http.MethodGet, "/api/v1/files/search?q=a&scope=dri&path="+
		url.QueryEscape(h.vpath("")), nil), http.StatusBadRequest, model.CodeParamInvalid)

	// q 缺失/空白 → 400。
	h.expectCode(h.do(http.MethodGet, "/api/v1/files/search?q=%20&scope=account&path="+
		url.QueryEscape(h.vpath("")), nil), http.StatusBadRequest, model.CodeParamInvalid)

	// deep=2 → 400（契约写明「deep 取值非 0/1 走 400，不是 501」）。
	h.expectCode(h.do(http.MethodGet, "/api/v1/files/search?q=a&deep=2&scope=account&path="+
		url.QueryEscape(h.vpath("")), nil), http.StatusBadRequest, model.CodeParamInvalid)
}

// TestQA_SearchScopeDirIsSubtree 对应 C18：
// scope=dir 必须是**整棵子树**（含多级后代），且不能只列直接子项、不能依赖 parent_id
// （种子行的 parent_id 刻意是 NULL，与对账 poll 建行一致）。
func TestQA_SearchScopeDirIsSubtree(t *testing.T) {
	h := newQAHarness(t, qaOpts{})
	h.seedIndexNodes([]model.Node{
		{RelPath: "tree/l1/match1.txt", Name: "match1.txt"},
		{RelPath: "tree/l1/l2/match2.txt", Name: "match2.txt"},
		{RelPath: "tree/l1/l2/l3/match3.txt", Name: "match3.txt"},
		{RelPath: "tree/l1/nomatch.txt", Name: "nomatch.txt"},
		{RelPath: "other/match4.txt", Name: "match4.txt"},
	})

	// ① scope=dir：只拿 tree 子树里的 3 条多级命中。
	data := h.expect(h.do(http.MethodGet, "/api/v1/files/search?q=match&scope=dir&path="+
		url.QueryEscape(h.vpath("tree"))), http.StatusOK)
	var res model.SearchResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("SearchResult 解析失败：%v", err)
	}
	if len(res.Items) != 3 {
		got := make([]string, 0, len(res.Items))
		for _, it := range res.Items {
			got = append(got, it.Path)
		}
		t.Fatalf("scope=dir 命中 %d 条（%v），期望 3 条：必须是整棵子树，不能只列直接子项、不能靠 parent_id",
			len(res.Items), got)
	}
	for _, it := range res.Items {
		if !strings.Contains(it.Path, "/tree/") {
			t.Fatalf("scope=dir 混入了子树外的条目：%s", it.Path)
		}
	}

	// ② scope=account：同一关键词拿 4 条（证明 dir 是真的收窄了范围）。
	data = h.expect(h.do(http.MethodGet, "/api/v1/files/search?q=match&scope=account&path="+
		url.QueryEscape(h.vpath(""))), http.StatusOK)
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("SearchResult 解析失败：%v", err)
	}
	if len(res.Items) != 4 {
		t.Fatalf("scope=account 命中 %d 条，期望 4 条", len(res.Items))
	}
}

// ---------------- D. tree ----------------

// TestQA_TreePathIsFile 对应 D19：path 指向文件 → 400 PARAM_CLOUD_NOT_DIR（绝不能返回空树）。
func TestQA_TreePathIsFile(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "dir/f.txt", Content: []byte("x")},
	}})

	rec := h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("dir/f.txt")), nil)
	data := h.expectCode(rec, http.StatusBadRequest, model.CodeParamCloudNotDir)
	if s := strings.TrimSpace(string(data)); strings.HasPrefix(s, "{") && strings.Contains(s, `"nodes":[`) {
		t.Fatalf("文件路径返回了树结构，会被误读成「目录是空的」：%s", s)
	}

	// 对照：目录路径 200。
	h.expect(h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("dir")), nil),
		http.StatusOK)

	// 不存在路径 → 404（不是空树）。
	h.expectCode(h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("nope")), nil),
		http.StatusNotFound, model.CodeCloudNotFound)
}

// qaTreeNames 取 tree 响应的节点名集合。
func (h *qaHarness) qaTreeNames(query string) []string {
	h.t.Helper()
	data := h.expect(h.do(http.MethodGet, "/api/v1/files/tree?"+query, nil), http.StatusOK)
	var res model.TreeResult
	if err := json.Unmarshal(data, &res); err != nil {
		h.t.Fatalf("TreeResult 解析失败：%v", err)
	}
	out := make([]string, 0, len(res.Nodes))
	for _, n := range res.Nodes {
		out = append(out, n.Name)
	}
	return out
}

// TestQA_TreeDepthBounds 对应 D20：
// depth=0/负数 → 按 1 处理；depth=3 → 按 2 处理；两者都不许报错。
// depth=1 只返回本层；depth=2 至多三层（本层 + 两轮展开）。
func TestQA_TreeDepthBounds(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "a/b/c/leaf.txt", Content: []byte("x")},
		{Path: "a/f.txt", Content: []byte("y")},
	}})
	root := url.QueryEscape(h.vpath(""))

	if got := h.qaTreeNames("path=" + root + "&depth=1"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("depth=1 返回 %v，期望仅本层 [a]", got)
	}
	for _, d := range []string{"0", "-1", "-99"} {
		got := h.qaTreeNames("path=" + root + "&depth=" + d)
		if len(got) != 1 {
			t.Fatalf("depth=%s 返回 %v，期望按 1 处理（仅 1 条），且不得报错", d, got)
		}
	}

	got2 := h.qaTreeNames("path=" + root + "&depth=2")
	if len(got2) != 4 {
		t.Fatalf("depth=2 返回 %v（%d 条），期望 [a b f.txt c] 共 4 条", got2, len(got2))
	}
	got3 := h.qaTreeNames("path=" + root + "&depth=3")
	if len(got3) != len(got2) {
		t.Fatalf("depth=3 返回 %d 条，期望按 maximum=2 处理（与 depth=2 相同 %d 条）", len(got3), len(got2))
	}
}

// TestQA_TreeHasChildrenAndCacheState 对应 D21 + D22：
// 目录恒 hasChildren=true（乐观）、文件恒 false；同步盘内条目是真实 cacheState、盘外恒 uncached。
func TestQA_TreeHasChildrenAndCacheState(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "a/b/c/leaf.txt", Content: []byte("x")},
		{Path: "a/f.txt", Content: []byte("y")},
		{Path: "outside/g.txt", Content: []byte("z")},
	}})

	// 把 a 挂成同步盘，并给 a/b 写一条 cached 状态行；a/f.txt 没有状态行。
	root := h.seedSyncRoot("root-a", "a")
	if err := h.svc.Store().SyncStates().Upsert(context.Background(), &model.SyncStateRow{
		SyncRootID: root.ID, RelPath: "b", SyncState: model.StateSynced,
		TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1700000000000,
	}); err != nil {
		t.Fatalf("写状态行失败: %v", err)
	}

	data := h.expect(h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("a")), nil),
		http.StatusOK)
	var res model.TreeResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("TreeResult 解析失败：%v", err)
	}
	byName := make(map[string]model.TreeNode, len(res.Nodes))
	for _, n := range res.Nodes {
		byName[n.Name] = n
	}
	if n, ok := byName["b"]; !ok || !n.IsDir || !n.HasChildren {
		t.Fatalf("目录节点必须 isDir/hasChildren 皆 true：%+v", n)
	}
	if n, ok := byName["f.txt"]; !ok || n.IsDir || n.HasChildren {
		t.Fatalf("文件节点必须 isDir/hasChildren 皆 false：%+v", n)
	}
	// cacheState：盘内的 b 是真实状态（cached），盘内的 f.txt 无状态行 → uncached。
	if got := byName["b"].CacheState; got != string(model.CacheCached) {
		t.Fatalf("同步盘内条目 cacheState = %q，期望 %q（应是真实状态而非缺省占位）", got, model.CacheCached)
	}
	if got := byName["f.txt"].CacheState; got != string(model.CacheUncached) {
		t.Fatalf("无状态行的条目 cacheState = %q，期望 %q", got, model.CacheUncached)
	}
	// 盘外恒 uncached。
	data = h.expect(h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("outside")), nil),
		http.StatusOK)
	res = model.TreeResult{}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("TreeResult 解析失败：%v", err)
	}
	if len(res.Nodes) != 1 || res.Nodes[0].CacheState != string(model.CacheUncached) {
		t.Fatalf("盘外条目 cacheState = %+v，期望 uncached", res.Nodes)
	}
}

// ---------------- E. 回归 ----------------

// TestQA_DirectionConfirmFlowAndScopeIsolation 对应 E23：
// `POST /sync-roots/{id}/direction` 的确认流（403 → token → 200）在本轮 Scope 重构后
// 必须零变化；且**跨作用域重放**必须 409（delete 的 token 不能切开方向）。
func TestQA_DirectionConfirmFlowAndScopeIsolation(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: manySeed("many", 51)})
	root := h.seedSyncRoot("root-dir", "") // 账号根挂盘，本地目录为空

	body := map[string]any{"direction": string(model.DirUpOnly)}

	// ① 首次调用 → 403 + 挑战（方向切换不下发确认词）。
	ch := h.mustChallenge(h.do(http.MethodPost, "/api/v1/sync-roots/"+root.ID+"/direction", body))
	if ch.ConfirmWord != nil {
		t.Fatalf("方向切换不得下发确认词，实际 %q", *ch.ConfirmWord)
	}

	// ② 带 token 重放 → 200。
	h.expect(h.do(http.MethodPost, "/api/v1/sync-roots/"+root.ID+"/direction",
		map[string]any{"direction": string(model.DirUpOnly), "confirmToken": ch.ConfirmToken}),
		http.StatusOK)

	// ③ 跨作用域：拿 /files/delete 的 token 来切方向 → 409 SYS_CONFIRM_STALE。
	paths := make([]string, 0, 51)
	for i := 0; i < 51; i++ {
		paths = append(paths, h.vpath(fmt.Sprintf("many/f%03d.txt", i)))
	}
	delCh := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": paths, "mode": "trash"}))
	h.expectCode(h.do(http.MethodPost, "/api/v1/sync-roots/"+root.ID+"/direction",
		map[string]any{"direction": string(model.DirUpOnly), "confirmToken": delCh.ConfirmToken}),
		http.StatusConflict, model.CodeSysConfirmStale)
}

// TestQA_ExistingFilesEndpointsUnaffected 对应 E24：
// 既有 7 个 files 端点（这里挑不依赖传输引擎的 5 个）行为零变化。
func TestQA_ExistingFilesEndpointsUnaffected(t *testing.T) {
	h := newQAHarness(t, qaOpts{})

	// mkdir
	h.expect(h.do(http.MethodPost, "/api/v1/files/mkdir", map[string]string{
		"path": h.vpath("中文 目录"),
	}), http.StatusCreated)

	// list
	data := h.expect(h.do(http.MethodGet, "/api/v1/files?path="+url.QueryEscape(h.vpath("")), nil), http.StatusOK)
	if !strings.Contains(string(data), "中文 目录") {
		t.Fatalf("list 未返回新建目录：%s", data)
	}

	// stat
	h.expect(h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("中文 目录")), nil),
		http.StatusOK)

	// rename
	h.expect(h.do(http.MethodPost, "/api/v1/files/rename", map[string]string{
		"path": h.vpath("中文 目录"), "newName": "renamed",
	}), http.StatusOK)

	// DELETE /files（单条目：body 里给 path，不是查询参数）
	h.expectNoBody(h.do(http.MethodDelete, "/api/v1/files", map[string]string{"path": h.vpath("renamed")}),
		http.StatusNoContent)
	h.expectCode(h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("renamed")), nil),
		http.StatusNotFound, model.CodeCloudNotFound)
}

// TestQA_ResponseShapeMatchesOpenAPI 对应"契约一致性核对"：
// 逐字段核对 5 个端点的响应体形状与状态码。任何"多出来的字段"都会被这里抓到，
// 从而把「自述只有 TreeNode.isDir 一处扩充」变成可验证的事实而不是口头承诺。
func TestQA_ResponseShapeMatchesOpenAPI(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: []mock.SeedFile{
		{Path: "d/f.txt", Content: []byte("x")},
		{Path: "d2/"},
		{Path: "m/"},
	}})
	// 给 m 灌 51 个条目（触发删除确认）。
	for i := 0; i < 51; i++ {
		h.expect(h.do(http.MethodPost, "/api/v1/files/mkdir",
			map[string]string{"path": h.vpath(fmt.Sprintf("m/d%02d", i))}), http.StatusCreated)
	}
	h.seedIndexNodes([]model.Node{{RelPath: "d/f.txt", Name: "f.txt", Size: 1}})

	keysOf := func(t *testing.T, raw json.RawMessage) []string {
		t.Helper()
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("data 不是对象：%v\n%s", err, raw)
		}
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	requireKeys := func(t *testing.T, where string, raw json.RawMessage, want ...string) {
		t.Helper()
		got := keysOf(t, raw)
		set := make(map[string]bool, len(got))
		for _, k := range got {
			set[k] = true
		}
		for _, w := range want {
			if !set[w] {
				t.Fatalf("%s 缺字段 %q（实际 %v）", where, w, got)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s 字段集 = %v，期望恰好 %v（多出的字段属于契约外扩充，必须登记）", where, got, want)
		}
	}

	// ① GET /files/tree → 200 {nodes[]}，节点 {path,name,isDir,hasChildren,cacheState}
	//   （isDir 是设计 §8 U1 登记的兼容性扩充，其余必须一字不差）。
	data := h.expect(h.do(http.MethodGet, "/api/v1/files/tree?path="+url.QueryEscape(h.vpath("d")), nil),
		http.StatusOK)
	requireKeys(t, "tree.data", data, "nodes")
	var treeWrap struct {
		Nodes []json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal(data, &treeWrap); err != nil || len(treeWrap.Nodes) != 1 {
		t.Fatalf("tree.nodes 解析失败或条目数 != 1：%v %s", err, data)
	}
	requireKeys(t, "tree.nodes[0]", treeWrap.Nodes[0], "path", "name", "isDir", "hasChildren", "cacheState")

	// ② POST /files/delete → 403 {confirmToken,expiresAt,impact,reason} + impact{files,bytes,sample}
	paths := make([]string, 0, 51)
	for i := 0; i < 51; i++ {
		paths = append(paths, h.vpath(fmt.Sprintf("m/d%02d", i)))
	}
	rec := h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{"paths": paths, "mode": "trash"})
	chData := h.expectCode(rec, http.StatusForbidden, model.CodeSysConfirmRequired)
	requireKeys(t, "delete.403.data", chData, "confirmToken", "expiresAt", "impact", "reason")
	var chWrap struct {
		Impact json.RawMessage `json:"impact"`
	}
	_ = json.Unmarshal(chData, &chWrap)
	requireKeys(t, "delete.403.impact", chWrap.Impact, "files", "bytes", "sample")

	// permanent 的挑战额外带 confirmWord。
	rec = h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{h.vpath("d/f.txt")}, "mode": "permanent"})
	chData = h.expectCode(rec, http.StatusForbidden, model.CodeSysConfirmRequired)
	requireKeys(t, "delete.403(permanent).data", chData,
		"confirmToken", "expiresAt", "impact", "reason", "confirmWord")

	// ③ POST /files/move → 200 {succeeded,failed,relayTaskIds}
	data = h.expect(h.do(http.MethodPost, "/api/v1/files/move",
		map[string]any{"srcs": []string{h.vpath("d/f.txt")}, "dst": h.vpath("d2")}), http.StatusOK)
	requireKeys(t, "move.data", data, "succeeded", "failed", "relayTaskIds")

	// ④ POST /files/copy → 200 {succeeded,failed,degraded}
	data = h.expect(h.do(http.MethodPost, "/api/v1/files/copy",
		map[string]any{"srcs": []string{h.vpath("d2/f.txt")}, "dst": h.vpath("d")}), http.StatusOK)
	requireKeys(t, "copy.data", data, "succeeded", "failed", "degraded")

	// ⑤ GET /files/search → 200 {items,truncated,maxResults}
	data = h.expect(h.do(http.MethodGet, "/api/v1/files/search?q=f&scope=account&path="+
		url.QueryEscape(h.vpath(""))), http.StatusOK)
	requireKeys(t, "search.data", data, "items", "truncated", "maxResults")
	// 契约把 items 声明成 FileEntry；实现返回的是 model.Node 的形状。
	// 这里硬断言 FileEntry 的必备字段在，并把**实际字段集**打进日志供契约逐字段核对。
	var searchWrap struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(data, &searchWrap); err != nil || len(searchWrap.Items) != 1 {
		t.Fatalf("search.items 解析失败或条目数 != 1：%v %s", err, data)
	}
	itemKeys := keysOf(t, searchWrap.Items[0])
	itemSet := make(map[string]bool, len(itemKeys))
	for _, k := range itemKeys {
		itemSet[k] = true
	}
	for _, k := range []string{"nodeId", "path", "name", "isDir", "size", "sizeKnown", "mtimeCloud", "readonly"} {
		if !itemSet[k] {
			t.Fatalf("search item 缺 %q（FileEntry 必备字段），实际字段集 %v", k, itemKeys)
		}
	}
	t.Logf("search.items[0] 实际字段集 = %v（契约声明为 FileEntry）", itemKeys)
}

// TestQA_DeleteConfirmFlowUnderIdempotencyKey 对应 B14 的删除侧补充：
// 确认流与幂等必须能共存——带 Idempotency-Key 的"首调 403 → 带 token 重放"
// 不能被判成"同 key 不同 payload"（指纹必须排除 confirmToken），且 403 不缓存、
// 只有 200 才缓存（第二次带同一 key 且同一 token 的重放走回放，不再执行）。
func TestQA_DeleteConfirmFlowUnderIdempotencyKey(t *testing.T) {
	h := newQAHarness(t, qaOpts{seed: manySeed("many", 51)})
	paths := make([]string, 0, 51)
	for i := 0; i < 51; i++ {
		paths = append(paths, h.vpath(fmt.Sprintf("many/f%03d.txt", i)))
	}
	hdr := map[string]string{"Idempotency-Key": "qa-del-1"}

	// 首调（带 key）→ 403，且 403 不入表。
	rec := h.doWithHeaders(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": paths, "mode": "trash"}, hdr)
	ch := h.mustChallenge(rec)

	// 带 token 重放（同 key，body 多了一个 confirmToken 字段）→ 必须 200（不是 409）。
	replay := map[string]any{"paths": paths, "mode": "trash", "confirmToken": ch.ConfirmToken}
	h.expect(h.doWithHeaders(http.MethodPost, "/api/v1/files/delete", replay, hdr), http.StatusOK)
	after := h.mockDriver().CallCount("Delete")

	// 再重放一次（同 key 同体含 token）→ 走幂等回放，不再执行。
	h.expect(h.doWithHeaders(http.MethodPost, "/api/v1/files/delete", replay, hdr), http.StatusOK)
	if n := h.mockDriver().CallCount("Delete"); n != after {
		t.Fatalf("幂等回放又执行了删除：Delete 调用 %d → %d（403 不该被缓存，200 才缓存）", after, n)
	}
}

// TestQA_SearchScopeAllSpansAccounts 对应 C 组补充：
// scope=all 必须真的跨账号（单账号实现会在多账号下静默漏结果）；
// scope=account/dir 缺 path → 400（不能静默当成"整个账号"）。
func TestQA_SearchScopeAllSpansAccounts(t *testing.T) {
	h := newQAHarness(t, qaOpts{})
	rec := h.do(http.MethodPost, "/api/v1/accounts", map[string]any{"driveId": "mock", "alias": "acc2"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("建 acc2 失败：%d %s", rec.Code, rec.Body.String())
	}
	acc2 := h.stringField(rec, "id")

	h.seedIndexNodes([]model.Node{{RelPath: "a/match-a.txt", Name: "match-a.txt"}})
	// acc2 的节点直接落库（seedIndexNodes 会强制写 acc1，这里手写）。
	if err := h.svc.Store().Nodes().UpsertBatch(context.Background(), []model.Node{{
		AccountID: acc2, RelPath: "b/match-b.txt", Name: "match-b.txt",
		Size: 1, SizeKnown: true, MtimeCloud: 1700000000000, Origin: model.OriginCloudScan,
	}}); err != nil {
		t.Fatalf("写 acc2 节点失败: %v", err)
	}

	// ① scope=account（acc1）→ 1 条。
	data := h.expect(h.do(http.MethodGet, "/api/v1/files/search?q=match&scope=account&path="+
		url.QueryEscape(h.vpath("")), nil), http.StatusOK)
	var res model.SearchResult
	_ = json.Unmarshal(data, &res)
	if len(res.Items) != 1 {
		t.Fatalf("scope=account 命中 %d 条，期望 1 条", len(res.Items))
	}

	// ② scope=all → 2 条（跨账号）。
	data = h.expect(h.do(http.MethodGet, "/api/v1/files/search?q=match&scope=all", nil), http.StatusOK)
	res = model.SearchResult{}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("SearchResult 解析失败：%v", err)
	}
	if len(res.Items) != 2 {
		got := make([]string, 0, len(res.Items))
		for _, it := range res.Items {
			got = append(got, it.Path)
		}
		t.Fatalf("scope=all 命中 %v，期望跨账号 2 条", got)
	}

	// ③ scope=account 缺 path → 400。
	h.expectCode(h.do(http.MethodGet, "/api/v1/files/search?q=match&scope=account", nil),
		http.StatusBadRequest, model.CodeParamInvalid)
	// ④ scope=dir 缺 path → 400。
	h.expectCode(h.do(http.MethodGet, "/api/v1/files/search?q=match&scope=dir", nil),
		http.StatusBadRequest, model.CodeParamInvalid)
}

// TestQA_DeleteTokenBindsExpandedSet 回归我第 1 轮报的「最脆弱的一处实现」，现已修复。
//
// 历史：第 1 轮实测发现 `deleteTokenOf` 只把 `mode|路径集|files|bytes|incomplete` 纳入摘要，
// **展开后的子项清单不在摘要里**——于是"删 1 个 1 字节文件 + 从别处复制进 1 个 1 字节文件"
// （条目数、字节数都不变）时旧令牌仍然通过，用户确认的 sample 可能整批被换掉。
// Engineer 本轮加入 `DeleteImpact.ExpandedDigest`（展开集排序后 sha256）把它堵住。
//
// 本用例现在**严格断言 409**（不再"200 或 409 都算过"——那种写法会让一次回退静默通过）。
// 末尾再加一条正向对照：重新取令牌、不做任何变更直接重放 → 200，证明摘要聚合是**稳定**的
// （驱动列举顺序抖动不该把用户无谓打断成 409）。
func TestQA_DeleteTokenBindsExpandedSet(t *testing.T) {
	seed := append(manySeed("many", 60), mock.SeedFile{Path: "other/x.txt", Size: 1})
	h := newQAHarness(t, qaOpts{seed: seed})

	dir := h.vpath("many")
	ch := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{dir}, "mode": "trash"}))
	if ch.Impact.Files != 61 || ch.Impact.Bytes != 60 {
		t.Fatalf("初始影响面 = files:%d bytes:%d，期望 61/60", ch.Impact.Files, ch.Impact.Bytes)
	}

	// 等量替换：删 1 个 1 字节文件（-1 条/-1 字节），再从别处复制进 1 个 1 字节文件（+1 条/+1 字节）。
	h.expectNoBody(h.do(http.MethodDelete, "/api/v1/files", map[string]string{
		"path": h.vpath("many/f000.txt"),
	}), http.StatusNoContent)
	h.expect(h.do(http.MethodPost, "/api/v1/files/copy", map[string]any{
		"srcs": []string{h.vpath("other/x.txt")}, "dst": dir,
	}), http.StatusOK)

	// 规模不变但**内容变了** → 必须 STALE（令牌绑定展开集，不只是规模）。
	beforeDelete := h.mockDriver().CallCount("Delete")
	h.expectCode(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{dir}, "mode": "trash", "confirmToken": ch.ConfirmToken}),
		http.StatusConflict, model.CodeSysConfirmStale)
	// 令牌失效必须**在执行之前**拦住：一条 Delete 都不许发生，
	// 否则"409 了但已经删掉几个"就是最坏结果（用户看到失败、文件却没了）。
	if n := h.mockDriver().CallCount("Delete"); n != beforeDelete {
		t.Fatalf("STALE 之前已经执行了 %d 次驱动 Delete：令牌校验必须在执行之前",
			n-beforeDelete)
	}

	// 正向对照：重新取令牌后不做任何变更 → 200（摘要对同一集合稳定，不会因列举顺序抖动误判）。
	ch2 := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{dir}, "mode": "trash"}))
	if ch2.Impact.Files != 61 || ch2.Impact.Bytes != 60 {
		t.Fatalf("替换后影响面 = files:%d bytes:%d，期望仍为 61/60（等量替换）",
			ch2.Impact.Files, ch2.Impact.Bytes)
	}
	h.expect(h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{dir}, "mode": "trash", "confirmToken": ch2.ConfirmToken}),
		http.StatusOK)
}

// ---------------- 其它小工具 ----------------

// newQALogger 构造写进缓冲的 TextHandler（断言 "缺 Idempotency-Key 记警告" 用）。
func newQALogger(buf *qaLogBuf) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}
