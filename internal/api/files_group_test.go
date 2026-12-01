// files_group_test.go：files 组 5 端点的端点级验收（T05）。
//
// 装配说明：`newHarness`（handlers_test.go）不接受驱动工厂，而本组需要
// "带初始文件/自定义能力"的 mock（1.2GB 元数据、无回收站驱动），因此本文件
// 自带 `newGroupHarness` + `seededDescriptor`。**不改** handlers_test.go。
//
// 安全门槛的可机械验证（本文件的重点，不是"跑通 happy path"）：
//   - 51 条批量删除必触发 403（T-15 验收点⑤）；
//   - 1.2GB 单文件必触发 403，且 permanent 下发确认词；
//   - 确认词服务端校验（错词/缺词 → 400）；
//   - 令牌单次有效、影响面变化 → 409；
//   - trash 不支持的驱动 → **501 整批拒绝**（不静默降级为永久删除）。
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

// groupHarness 是带可观测日志的 API 夹具（本组专用）。
type groupHarness struct {
	t    *testing.T
	s    *Server
	svc  *service.Service
	h    http.Handler
	dir  string
	acc  string
	logs *syncBuffer
	// drivers 记录被创建的驱动实例（断言 CallCount 用；一个账号一个实例）。
	mu      sync.Mutex
	drivers []*mock.Driver
}

// driver 返回首个被创建的驱动实例（acc1 的实例）。
func (h *groupHarness) driver(t *testing.T) *mock.Driver {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.drivers) == 0 {
		t.Fatal("尚无驱动实例")
	}
	return h.drivers[0]
}

// syncBuffer 是并发安全的日志缓冲（handler 与测试线程都会碰它）。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write 实现 io.Writer。
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String 返回当前日志全文。
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// seededDescriptor 返回一个按需播种的 mock 驱动描述符。
//
// `caps != nil` 时用它覆盖默认能力（其余字段由 Capability.Normalize 补齐）。
func seededDescriptor(seed []mock.SeedFile, caps *model.Capability) driver.Descriptor {
	desc := mock.Descriptor()
	opts := mock.Options{InitialFiles: seed}
	if caps != nil {
		opts.Caps = *caps
	}
	desc.Factory = func() driver.Driver { return mock.New(opts) }
	if caps != nil {
		desc.Caps = *caps
	}
	return desc
}

// newGroupHarness 装配一套独立的 API 环境（真库 + 真凭证库 + 播种 mock 驱动）。
func newGroupHarness(t *testing.T, desc driver.Descriptor) *groupHarness {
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
	h := &groupHarness{t: t, dir: dir, logs: &syncBuffer{}}
	// 包一层工厂：既保留播种参数，又记录实例供 CallCount 断言。
	inner := desc.Factory
	desc.Factory = func() driver.Driver {
		d := inner()
		if md, ok := d.(*mock.Driver); ok {
			h.mu.Lock()
			h.drivers = append(h.drivers, md)
			h.mu.Unlock()
		}
		return d
	}
	reg := driver.NewRegistry()
	if err := reg.RegisterDescriptor(desc); err != nil {
		t.Fatalf("注册 mock 驱动失败: %v", err)
	}
	spool := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatalf("创建暂存目录失败: %v", err)
	}
	svc, err := service.New(service.Options{Store: db, Secrets: secrets, Registry: reg, SpoolDir: spool})
	if err != nil {
		t.Fatalf("构造服务层失败: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.svc = svc
	h.s = New(Options{Services: svc, Logger: logger})
	h.h = h.s.Handler()

	rec := h.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"driveId": "mock", "alias": "acc1",
		"credentials": map[string]string{"user": "u", "pass": "p"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("预置账号失败: %d %s", rec.Code, rec.Body.String())
	}
	h.acc = h.dataFieldString(rec, "id")
	return h
}

// dataFieldString 从响应的 data 里取字符串字段。
func (h *groupHarness) dataFieldString(rec *httptest.ResponseRecorder, key string) string {
	h.t.Helper()
	_, data := h.env(rec)
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		h.t.Fatalf("data 不是对象: %v\n%s", err, data)
	}
	s, _ := m[key].(string)
	return s
}

// do 发请求（可带幂等键）。
func (h *groupHarness) do(method, target string, body any, idemKey ...string) *httptest.ResponseRecorder {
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
	if len(idemKey) > 0 && idemKey[0] != "" {
		req.Header.Set("Idempotency-Key", idemKey[0])
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec
}

// env 解析响应壳。
func (h *groupHarness) env(rec *httptest.ResponseRecorder) (any, json.RawMessage) {
	h.t.Helper()
	e := decodeEnvelope(h.t, rec.Body.String())
	return e.Code, e.Data
}

// vpath 构造虚拟路径。
func (h *groupHarness) vpath(rel string) string {
	if rel == "" {
		return "/mock/acc1"
	}
	return "/mock/acc1/" + rel
}

// challenge 是 403 响应里的挑战对象（只取测试关心的字段）。
type challenge struct {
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

// mustChallenge 断言 403 + SYS_CONFIRM_REQUIRED 并解出挑战对象。
func (h *groupHarness) mustChallenge(rec *httptest.ResponseRecorder) challenge {
	h.t.Helper()
	if rec.Code != http.StatusForbidden {
		h.t.Fatalf("状态码 = %d，期望 403：%s", rec.Code, rec.Body.String())
	}
	code, data := h.env(rec)
	if code != string(model.CodeSysConfirmRequired) {
		h.t.Fatalf("错误码 = %v，期望 %s", code, model.CodeSysConfirmRequired)
	}
	var ch challenge
	if err := json.Unmarshal(data, &ch); err != nil {
		h.t.Fatalf("挑战对象解析失败: %v\n%s", err, data)
	}
	if ch.ConfirmToken == "" {
		h.t.Fatalf("挑战缺少 confirmToken: %s", data)
	}
	if ch.ExpiresAt == 0 {
		h.t.Fatalf("挑战缺少 expiresAt: %s", data)
	}
	return ch
}

// manyFiles 造 n 个 1 字节文件（放在 dir 下），返回其相对路径。
func manyFiles(dirRel string, n int) []mock.SeedFile {
	out := make([]mock.SeedFile, 0, n+1)
	out = append(out, mock.SeedFile{Path: dirRel + "/"})
	for i := 0; i < n; i++ {
		out = append(out, mock.SeedFile{Path: fmt.Sprintf("%s/f%03d.txt", dirRel, i), Size: 1})
	}
	return out
}

// TestBatchDelete50NoConfirm51Confirm 覆盖 T-15 验收点⑤（独立断言一次）：
// 50 条不需要确认、51 条必须确认。
func TestBatchDelete50NoConfirm51Confirm(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor(manyFiles("many", 60), nil))

	// ① 50 条 → 直接执行（回收站），无 403。
	paths50 := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		paths50 = append(paths50, h.vpath(fmt.Sprintf("many/f%03d.txt", i)))
	}
	rec := h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": paths50, "mode": "trash"})
	if rec.Code != http.StatusOK {
		t.Fatalf("50 条删除状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var res model.BatchResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("结果解析失败: %v", err)
	}
	if len(res.Succeeded) != 50 || len(res.Failed) != 0 {
		t.Fatalf("50 条应全部成功: ok=%d failed=%d", len(res.Succeeded), len(res.Failed))
	}

	// ② 51 条 → 403 SYS_CONFIRM_REQUIRED，impact.files=51，trash 无确认词。
	paths51 := make([]string, 0, 51)
	for i := 0; i < 51; i++ {
		paths51 = append(paths51, h.vpath(fmt.Sprintf("many/f%03d.txt", i)))
	}
	rec = h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": paths51, "mode": "trash"})
	ch := h.mustChallenge(rec)
	if ch.Impact.Files != 51 {
		t.Fatalf("impact.files = %d，期望 51", ch.Impact.Files)
	}
	if ch.ConfirmWord != nil {
		t.Fatalf("trash 不该下发确认词，实际 %q", *ch.ConfirmWord)
	}
	if len(ch.Impact.Sample) > 5 {
		t.Fatalf("impact.sample 最多 5 条，实际 %d 条", len(ch.Impact.Sample))
	}
	if ch.Reason == "" {
		t.Fatal("挑战缺少 reason（前端原样展示）")
	}
}

// TestBatchDeleteExpandedChildrenTrigger 覆盖"1 个目录含 60 文件"也必须确认：
// 契约只写了 paths>50 或 bytes>1GB，那按契约单条 path 不会触发——
// 而用户会一次丢 60 个文件，这与 FR-24 的意图冲突（本实现取超集）。
func TestBatchDeleteExpandedChildrenTrigger(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor(manyFiles("many", 60), nil))
	rec := h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{h.vpath("many")}, "mode": "trash"})
	ch := h.mustChallenge(rec)
	if ch.Impact.Files != 61 {
		t.Fatalf("impact.files = %d，期望 61（目录自身 + 60 个子项）", ch.Impact.Files)
	}
}

// TestBatchDeletePermanentConfirmWord 覆盖 permanent 的确认词全链路：
// 403 下发词 → 缺词 400 → 错词 400 → 正确词 200 且文件真的消失。
func TestBatchDeletePermanentConfirmWord(t *testing.T) {
	seed := []mock.SeedFile{
		{Path: "big/a.bin", Size: 1200 << 20}, // 只造元数据，不落 1.2GB 内容
	}
	h := newGroupHarness(t, seededDescriptor(seed, nil))

	body := map[string]any{
		"paths": []string{h.vpath("big/a.bin")},
		"mode":  "permanent",
	}
	rec := h.do(http.MethodPost, "/api/v1/files/delete", body)
	ch := h.mustChallenge(rec)
	if ch.ConfirmWord == nil || *ch.ConfirmWord != "永久删除" {
		t.Fatalf("permanent 必须下发确认词「永久删除」，实际 %v", ch.ConfirmWord)
	}
	if ch.Impact.Bytes < 1200<<20 {
		t.Fatalf("impact.bytes = %d，应 ≥ 1.2GB（1GB 阈值必须被跨过）", ch.Impact.Bytes)
	}

	// 缺确认词 → 400，且**不烧掉令牌**（同一个 token 还应该能用）。
	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": body["paths"], "mode": "permanent", "confirmToken": ch.ConfirmToken,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 confirmWord 状态码 = %d，期望 400：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeParamInvalid) {
		t.Fatalf("缺词应 400 PARAM_INVALID，实际 %v", code)
	}
	if msg := decodeEnvelope(t, rec.Body.String()).Message; !strings.Contains(msg, "永久删除") {
		t.Fatalf("缺词提示必须原样包含下发过的确认词「永久删除」，实际 %q", msg)
	}

	// 错确认词 → 400。
	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": body["paths"], "mode": "permanent",
		"confirmToken": ch.ConfirmToken, "confirmWord": "删除吧",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("错确认词状态码 = %d，期望 400", rec.Code)
	}

	// 正确确认词 → 200，文件真的消失。
	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": body["paths"], "mode": "permanent",
		"confirmToken": ch.ConfirmToken, "confirmWord": "永久删除",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("正确确认词状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var res model.BatchResult
	if err := json.Unmarshal(data, &res); err != nil || len(res.Succeeded) != 1 {
		t.Fatalf("删除结果异常: %v %s", err, data)
	}
	if rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("big/a.bin")), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("永久删除后 stat 状态码 = %d，期望 404：%s", rec.Code, rec.Body.String())
	}

	// 同一 token 再用一次 → 409 SYS_CONFIRM_STALE。
	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": body["paths"], "mode": "permanent",
		"confirmToken": ch.ConfirmToken, "confirmWord": "永久删除",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复使用令牌状态码 = %d，期望 409", rec.Code)
	}
	if code, _ := h.env(rec); code != string(model.CodeSysConfirmStale) {
		t.Fatalf("重复使用令牌错误码 = %v，期望 SYS_CONFIRM_STALE", code)
	}
}

// TestBatchDeleteTrashConfirmThenStale 覆盖 trash 的确认闭环与"影响面已变化"：
// 目录下新增文件后重放 → 409。
func TestBatchDeleteTrashConfirmThenStale(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor(manyFiles("many", 60), nil))
	body := map[string]any{"paths": []string{h.vpath("many")}, "mode": "trash"}

	ch := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete", body))

	// 影响面变化：目录里再建一个子目录（计数 +1 → 令牌必变）。
	if rec := h.do(http.MethodPost, "/api/v1/files/mkdir",
		map[string]string{"path": h.vpath("many/extra")}); rec.Code != http.StatusCreated {
		t.Fatalf("建目录失败: %d %s", rec.Code, rec.Body.String())
	}
	rec := h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": body["paths"], "mode": "trash", "confirmToken": ch.ConfirmToken,
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("影响面变化后重放状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeSysConfirmStale) {
		t.Fatalf("影响面变化错误码 = %v，期望 SYS_CONFIRM_STALE", code)
	}

	// 重新拿挑战 → 重放成功，且回收站语义生效（List 不可见、Stat 404）。
	ch2 := h.mustChallenge(h.do(http.MethodPost, "/api/v1/files/delete", body))
	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": body["paths"], "mode": "trash", "confirmToken": ch2.ConfirmToken,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("重放状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	if rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("many")), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("回收站删除后 stat 状态码 = %d，期望 404", rec.Code)
	}
}

// TestBatchDeleteTrashUnsupportedIs501 覆盖主理人裁决的修正 1：
// 驱动不支持回收站时，`mode=trash` 返回 **501**（不是 400、不是 503），
// 且**一条都不删**。
func TestBatchDeleteTrashUnsupportedIs501(t *testing.T) {
	caps := mock.DefaultCapability()
	caps.SupportsTrash = false
	seed := []mock.SeedFile{{Path: "keep.txt", Content: []byte("keep")}}
	h := newGroupHarness(t, seededDescriptor(seed, &caps))

	rec := h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{h.vpath("keep.txt")}, "mode": "trash"})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("状态码 = %d，期望 501：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeDriverUnsupported) {
		t.Fatalf("错误码 = %v，期望 DRIVER_UNSUPPORTED（501 只改状态不改码）", code)
	}
	// 文件必须还在（闸门在删除之前）。
	if rec := h.do(http.MethodGet, "/api/v1/files/stat?path="+url.QueryEscape(h.vpath("keep.txt")), nil); rec.Code != http.StatusOK {
		t.Fatalf("被 501 拒绝后文件不该消失，stat 状态码 = %d", rec.Code)
	}
	// permanent 仍可用（支持的形态不被闸门挡住）——但需确认词。
	rec = h.do(http.MethodPost, "/api/v1/files/delete",
		map[string]any{"paths": []string{h.vpath("keep.txt")}, "mode": "permanent"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("permanent 应进确认流（403），实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestBatchDeleteParamValidation 覆盖请求级参数校验。
func TestBatchDeleteParamValidation(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor(nil, nil))

	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"空 paths", map[string]any{"paths": []string{}, "mode": "trash"}, http.StatusBadRequest},
		{"非法 mode", map[string]any{"paths": []string{h.vpath("a.txt")}, "mode": "purge"}, http.StatusBadRequest},
		{"非法路径", map[string]any{"paths": []string{"a.txt"}, "mode": "trash"}, http.StatusBadRequest},
	}
	for _, c := range cases {
		rec := h.do(http.MethodPost, "/api/v1/files/delete", c.body)
		if rec.Code != c.want {
			t.Fatalf("%s：状态码 = %d，期望 %d：%s", c.name, rec.Code, c.want, rec.Body.String())
		}
	}
}

// TestBatchDeleteAsyncFailureDoesNotAbortBatch 覆盖逐条失败不中断：
// 3 条里 1 条不存在 → 200 且 failed 带 CLOUD_NOT_FOUND。
func TestBatchDeleteAsyncFailureDoesNotAbortBatch(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "a.txt", Content: []byte("a")},
		{Path: "b.txt", Content: []byte("b")},
	}, nil))
	rec := h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": []string{h.vpath("a.txt"), h.vpath("b.txt"), h.vpath("missing.txt")},
		"mode":  "trash",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	_, data := h.env(rec)
	var res model.BatchResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("结果解析失败: %v", err)
	}
	if len(res.Succeeded) != 2 || len(res.Failed) != 1 {
		t.Fatalf("ok=%d failed=%d，期望 2/1", len(res.Succeeded), len(res.Failed))
	}
	if res.Failed[0].Code != string(model.CodeCloudNotFound) {
		t.Fatalf("失败码 = %s，期望 CLOUD_NOT_FOUND", res.Failed[0].Code)
	}
}
