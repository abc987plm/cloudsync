// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_m3_test.go —— M3 缓存/挂载 14 条契约的 API 级验收（T-23）。
//
// 为什么用 mock 注入而不是真实 manager：14 条断言关心的是"HTTP 状态码 +
// envelope.code + 空集合 []"这一层契约，领域行为已在 cache/hydrate/mount
// 各自的单测覆盖。注入假后端可以把 424/400/403/409/500/503 六个错误面
// 稳定复现，不依赖 WinFsp / gcc（本机均无）。
//
// 每个用例的"为什么需要"写在用例注释里；错误码最终值以 Q3 裁决为准：
// SYS_WINFSP_MISSING=424、SYS_MAX_MOUNTS=400、SYS_UNMOUNT_STUCK=500。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// ---- 假 CacheAPI / MountsAPI ----

type fakeCacheAPI struct {
	statusErr   error
	settingsErr error
	previewErr  error
	evictErr    error
	hydrateErr  error
	releaseErr  error
	pinErr      error
	unpinErr    error
	preview     *EvictPreview
	lastScope   string
	lastValue   string
	lastUnpin   string
	lastPaths   []string
	lastPinMs   int64
	lastLimit   int64
}

func (f *fakeCacheAPI) Status(context.Context) (*CacheStatus, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return &CacheStatus{
		Root: "C:\\cache", UsedBytes: 10, LimitBytes: 100,
		PerSyncRoot: []SyncRootCacheStat{}, TopTypes: []TypeCacheStat{},
		Largest: []LargestCacheEntry{},
	}, nil
}

func (f *fakeCacheAPI) UpdateSettings(_ context.Context, root string, limit int64,
	policy string, weights map[string]float64) (*CacheSettingsResult, error) {
	f.lastLimit = limit
	if f.settingsErr != nil {
		return nil, f.settingsErr
	}
	return &CacheSettingsResult{Root: root, Limit: limit, Policy: policy,
		Weights: weights, UpdatedAt: 1700000000000}, nil
}

func (f *fakeCacheAPI) EvictPreview(_ context.Context, scope, value string) (*EvictPreview, error) {
	f.lastScope, f.lastValue = scope, value
	if f.previewErr != nil {
		return nil, f.previewErr
	}
	if f.preview != nil {
		return f.preview, nil
	}
	return &EvictPreview{Scope: scope, Value: value, Candidates: 1, Bytes: 10,
		Paths: []string{"a.txt"}}, nil
}

func (f *fakeCacheAPI) Evict(context.Context, string, string, string) (*EvictResult, error) {
	if f.evictErr != nil {
		return nil, f.evictErr
	}
	return &EvictResult{Evicted: 1, FreedBytes: 10, Skipped: 0}, nil
}

func (f *fakeCacheAPI) Hydrate(context.Context, string) (*TaskState, error) {
	if f.hydrateErr != nil {
		return nil, f.hydrateErr
	}
	return &TaskState{TaskID: "t1", State: "running", Progress: 0, Size: 10}, nil
}

func (f *fakeCacheAPI) Release(_ context.Context, paths []string) (*ReleaseResult, error) {
	f.lastPaths = paths
	if f.releaseErr != nil {
		return nil, f.releaseErr
	}
	return &ReleaseResult{Paths: paths, FreedBytes: 10, Failed: []string{}}, nil
}

func (f *fakeCacheAPI) Pin(_ context.Context, paths []string, expireAtMs int64) (*PinResult, error) {
	f.lastPaths = paths
	f.lastPinMs = expireAtMs
	if f.pinErr != nil {
		return nil, f.pinErr
	}
	return &PinResult{Pinned: paths, Failed: []string{}}, nil
}

func (f *fakeCacheAPI) Unpin(_ context.Context, path string) (int64, error) {
	f.lastUnpin = path
	if f.unpinErr != nil {
		return 0, f.unpinErr
	}
	return 10, nil
}

type fakeMountsAPI struct {
	listErr    error
	createErr  error
	lettersErr error
	patchErr   error
	deleteErr  error
	mountErr   error
	unmountErr error
	createdReq MountCreateReq
	lastID     string
	lastPurge  bool
}

func (f *fakeMountsAPI) List(context.Context) ([]model.Mount, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return []model.Mount{}, nil
}

func (f *fakeMountsAPI) Create(_ context.Context, req MountCreateReq) (*model.Mount, error) {
	f.createdReq = req
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &model.Mount{ID: "m1", AccountID: req.AccountID, DriveLetter: req.DriveLetter}, nil
}

func (f *fakeMountsAPI) Letters(context.Context) (*LetterView, error) {
	if f.lettersErr != nil {
		return nil, f.lettersErr
	}
	return &LetterView{Used: []string{"C"}, Available: []string{"D"}}, nil
}

func (f *fakeMountsAPI) Patch(_ context.Context, id string, _ MountPatchReq) (*model.Mount, error) {
	f.lastID = id
	if f.patchErr != nil {
		return nil, f.patchErr
	}
	return &model.Mount{ID: id, State: model.MountMounted}, nil
}

func (f *fakeMountsAPI) Delete(_ context.Context, id string, purge bool) (*MountDeleteResult, error) {
	f.lastID, f.lastPurge = id, purge
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	return &MountDeleteResult{ReleasedLetter: "Y", PurgeCache: purge}, nil
}

func (f *fakeMountsAPI) Mount(_ context.Context, id string) (*TaskState, error) {
	f.lastID = id
	if f.mountErr != nil {
		return nil, f.mountErr
	}
	return &TaskState{TaskID: "task-mount", State: "mounted"}, nil
}

func (f *fakeMountsAPI) Unmount(_ context.Context, id string) (*TaskState, error) {
	f.lastID = id
	if f.unmountErr != nil {
		return nil, f.unmountErr
	}
	return &TaskState{TaskID: "task-unmount", State: "unmounted"}, nil
}

// ---- 测试脚手架 ----

// m3Harness 装配注入假后端的 Server（不含 service 层，14 条端点自守卫）。
type m3Harness struct {
	t     *testing.T
	h     http.Handler
	cache *fakeCacheAPI
	mnts  *fakeMountsAPI
}

func newM3Harness(t *testing.T) *m3Harness {
	t.Helper()
	c, m := &fakeCacheAPI{}, &fakeMountsAPI{}
	s := New(Options{CacheAPI: c, MountsAPI: m})
	return &m3Harness{t: t, h: s.Handler(), cache: c, mnts: m}
}

// do 发一个 M3 请求：非 GET 自动带 CSRF 头；返回状态码与解析后的 Envelope。
func (h *m3Harness) do(method, target string, body any) (int, Envelope) {
	h.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-CSD-Request", "1")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	var env Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		h.t.Fatalf("%s %s 响应不是合法 Envelope: %v\nbody=%s", method, target, err, rec.Body.String())
	}
	return rec.Code, env
}

// assertErr 断言状态码 + envelope.code（空集合契约另有专门断言）。
func (h *m3Harness) assertErr(method, target string, body any, wantStatus int, wantCode model.Code) {
	h.t.Helper()
	status, env := h.do(method, target, body)
	if status != wantStatus {
		h.t.Fatalf("%s %s 状态码 = %d，期望 %d；body code=%v msg=%s",
			method, target, status, wantStatus, env.Code, env.Message)
	}
	if env.Code != string(wantCode) {
		h.t.Fatalf("%s %s code = %v，期望 %s", method, target, env.Code, wantCode)
	}
}

// assertOK 断言成功响应（code=0）。
func (h *m3Harness) assertOK(method, target string, body any, wantStatus int) Envelope {
	h.t.Helper()
	status, env := h.do(method, target, body)
	if status != wantStatus {
		h.t.Fatalf("%s %s 状态码 = %d，期望 %d；msg=%s", method, target, status, wantStatus, env.Message)
	}
	if env.Code != float64(SuccessCode) && env.Code != SuccessCode {
		h.t.Fatalf("%s %s 成功 code = %v，期望 0", method, target, env.Code)
	}
	return env
}

// ---- 14 条契约逐条测试 ----

// TestM3Contract1CacheEvictConfirm 契约 1：首次 403+挑战、重放 200、令牌错 409。
// 为什么需要：/cache/evict 是唯一带二次确认的缓存写，403/409 错误面必须原样保留。
func TestM3Contract1CacheEvictConfirm(t *testing.T) {
	h := newM3Harness(t)
	body := map[string]any{"scope": "all", "value": ""}
	status, env := h.do(http.MethodPost, "/api/v1/cache/evict", body)
	if status != http.StatusForbidden || env.Code != string(model.CodeSysConfirmRequired) {
		t.Fatalf("首次淘汰 = %d/%v，期望 403/SYS_CONFIRM_REQUIRED", status, env.Code)
	}
	raw, _ := json.Marshal(env.Data)
	var challenge confirmChallenge
	if err := json.Unmarshal(raw, &challenge); err != nil || challenge.ConfirmToken == "" {
		t.Fatalf("响应 data 缺 confirmToken: %s", string(raw))
	}
	if len(challenge.Impact.Sample) == 0 || len(challenge.Impact.Sample) > challengeSampleLimit {
		t.Fatalf("影响面 sample 条数 = %d，应在 1..%d", len(challenge.Impact.Sample), challengeSampleLimit)
	}
	// STALE：令牌与当前影响面不符。
	h.assertErr(http.MethodPost, "/api/v1/cache/evict",
		map[string]any{"scope": "all", "value": "", "confirmToken": "wrong-token"},
		http.StatusConflict, model.CodeSysConfirmStale)
	// 合法重放：200。
	h.assertOK(http.MethodPost, "/api/v1/cache/evict",
		map[string]any{"scope": "all", "value": "", "confirmToken": challenge.ConfirmToken},
		http.StatusOK)
}

// TestM3Contract2CacheHydrate 契约 2：POST /cache/hydrate → 200 + TaskState。
// 为什么需要：回源是双路径核心入口，空 path 必须 400 而非静默回源根目录。
func TestM3Contract2CacheHydrate(t *testing.T) {
	h := newM3Harness(t)
	env := h.assertOK(http.MethodPost, "/api/v1/cache/hydrate", map[string]any{"path": "/a/b.txt"}, http.StatusOK)
	data, _ := json.Marshal(env.Data)
	if !strings.Contains(string(data), "task-mount") && !strings.Contains(string(data), "t1") {
		t.Fatalf("hydrate 未返回任务状态: %s", string(data))
	}
	h.assertErr(http.MethodPost, "/api/v1/cache/hydrate", map[string]any{"path": "  "},
		http.StatusBadRequest, model.CodeParamInvalid)
}

// TestM3Contract3CachePins 契约 3：POST /cache/pins → 200；paths 空 400。
// 为什么需要：批量钉住是 pin/unpin 双路径写入面；wire 字段是契约的 expireAt
// （缺省=永久），响应 data 是 BatchResult + pinExpireAt（0 = 永久）。
func TestM3Contract3CachePins(t *testing.T) {
	h := newM3Harness(t)
	env := h.assertOK(http.MethodPost, "/api/v1/cache/pins",
		map[string]any{"paths": []string{"/a.txt"}}, http.StatusOK)
	if len(h.cache.lastPaths) != 1 {
		t.Fatalf("后端收到 paths = %v", h.cache.lastPaths)
	}
	// 缺省 expireAt = 永久：后端拿内部哨兵 -1，wire 回 0。
	if h.cache.lastPinMs != permanentPinExpireAtMs {
		t.Fatalf("后端收到 expireAtMs = %d，期望永久哨兵 %d", h.cache.lastPinMs, permanentPinExpireAtMs)
	}
	raw, _ := json.Marshal(env.Data)
	for _, key := range []string{`"succeeded":["/a.txt"]`, `"failed":[]`, `"pinExpireAt":0`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("pins 响应缺 %s（契约 BatchResult + pinExpireAt）: %s", key, string(raw))
		}
	}

	// 显式 expireAt 必须原样传到后端，并由 pinExpireAt 回显。
	env = h.assertOK(http.MethodPost, "/api/v1/cache/pins",
		map[string]any{"paths": []string{"/b.txt"}, "expireAt": int64(1700000000000)}, http.StatusOK)
	if h.cache.lastPinMs != 1700000000000 {
		t.Fatalf("后端收到 expireAtMs = %d，期望 1700000000000", h.cache.lastPinMs)
	}
	raw, _ = json.Marshal(env.Data)
	if !strings.Contains(string(raw), `"pinExpireAt":1700000000000`) {
		t.Fatalf("pinExpireAt 未回显 expireAt: %s", string(raw))
	}

	h.assertErr(http.MethodPost, "/api/v1/cache/pins", map[string]any{"paths": []string{}},
		http.StatusBadRequest, model.CodeParamInvalid)
}

// TestM3Contract4CacheUnpinPathEscape 契约 4：DELETE /cache/pins/{path} 的 %XX 解码。
// 为什么需要：唯一带 path 参数的端点；r.PathValue 已按 RFC 3986 解码，
// 再解一次会把 `100%25.txt` 变成 400、把 `a%2520b.txt` 解到错误路径；
// 且 '+' 不是空格（不得用 QueryUnescape）。响应 data 是 {"removed": <整数>}。
func TestM3Contract4CacheUnpinPathEscape(t *testing.T) {
	h := newM3Harness(t)
	h.assertOK(http.MethodDelete, "/api/v1/cache/pins/%2Fdisk%2Fa+b.txt", nil, http.StatusOK)
	if got := h.cache.lastUnpin; got != "/disk/a+b.txt" {
		t.Fatalf("path 解码 = %q，期望 /disk/a+b.txt（'+' 不得变空格）", got)
	}

	// 文件名含字面 '%'：PathValue 已解码，handler 不得再解一次。
	env := h.assertOK(http.MethodDelete, "/api/v1/cache/pins/100%25.txt", nil, http.StatusOK)
	if got := h.cache.lastUnpin; got != "100%.txt" {
		t.Fatalf("path 被重复解码 = %q，期望 100%%.txt", got)
	}
	// fake Unpin 返回 10 字节 → 真删了 1 条。
	raw, _ := json.Marshal(env.Data)
	if !strings.Contains(string(raw), `"removed":1`) {
		t.Fatalf("unpin 响应应是 {removed:1}: %s", string(raw))
	}
}

// TestM3Contract5CacheRelease 契约 5：POST /cache/release → 200 + 空集合 []。
// 为什么需要：脱水返回 Failed 必须是 [] 不是 null（QA V7 空集合口径）。
func TestM3Contract5CacheRelease(t *testing.T) {
	h := newM3Harness(t)
	env := h.assertOK(http.MethodPost, "/api/v1/cache/release",
		map[string]any{"paths": []string{"/a.txt"}}, http.StatusOK)
	raw, _ := json.Marshal(env.Data)
	// Failed 带 omitempty：空集合被省略是合法形态，关键是绝不出现 null。
	if strings.Contains(string(raw), `"failed":null`) || strings.Contains(string(raw), `"Failed":null`) {
		t.Fatalf("release 的 Failed 是 null 而非空集合: %s", string(raw))
	}
}

// TestM3Contract6CacheSettings 契约 6：PATCH /cache/settings → 200 + UpdatedAt 毫秒。
// 为什么需要：配置变更的时间口径必须 Unix 毫秒（历史秒/毫秒缺陷回归）。
func TestM3Contract6CacheSettings(t *testing.T) {
	h := newM3Harness(t)
	env := h.assertOK(http.MethodPatch, "/api/v1/cache/settings",
		map[string]any{"root": "C:\\cache", "limitBytes": int64(2 << 30), "policy": "lru", "weights": map[string]float64{}},
		http.StatusOK)
	if h.cache.lastLimit != 2<<30 {
		t.Fatalf("后端收到 limit = %d，期望 2GiB（契约字段 limitBytes）", h.cache.lastLimit)
	}
	raw, _ := json.Marshal(env.Data)
	if !strings.Contains(string(raw), "1700000000000") {
		t.Fatalf("UpdatedAt 不是 Unix 毫秒: %s", string(raw))
	}
	h.assertErr(http.MethodPatch, "/api/v1/cache/settings", map[string]any{"limitBytes": 0},
		http.StatusBadRequest, model.CodeParamOutOfRange)
	// 旧字段名仍被接受（兼容别名），但契约字段优先：两个都给时以 limitBytes 为准。
	h.assertOK(http.MethodPatch, "/api/v1/cache/settings",
		map[string]any{"limitBytes": int64(2 << 30), "limit": int64(1024)}, http.StatusOK)
	if h.cache.lastLimit != 2<<30 {
		t.Fatalf("旧字段 limit 覆盖了 limitBytes：后端收到 %d", h.cache.lastLimit)
	}
}

// TestM3Contract7CacheStatus 契约 7：GET /cache/status → 200 + 空集合 []。
// 为什么需要：status 的三段聚合数组必须 [];首次调用无后端时是 SYS_NOT_BUILT(500)。
func TestM3Contract7CacheStatus(t *testing.T) {
	h := newM3Harness(t)
	env := h.assertOK(http.MethodGet, "/api/v1/cache/status", nil, http.StatusOK)
	raw, _ := json.Marshal(env.Data)
	for _, key := range []string{`"perSyncRoot":[]`, `"topTypes":[]`, `"largest":[]`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("status %s 不是空数组: %s", key, string(raw))
		}
	}
	// 未装配后端可判定（500 SYS_NOT_BUILT，绝不 nil panic）。
	bare := New(Options{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/cache/status", nil)
	rec := httptest.NewRecorder()
	bare.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "SYS_NOT_BUILT") {
		t.Fatalf("未装配状态 = %d/%s", rec.Code, rec.Body.String())
	}
}

// TestM3Contract8ListMounts 契约 8：GET /mounts → 200 + 空集合 []。
// 为什么需要：列表契约的空表必须是 []（QA V7），不能是 null。
func TestM3Contract8ListMounts(t *testing.T) {
	h := newM3Harness(t)
	env := h.assertOK(http.MethodGet, "/api/v1/mounts", nil, http.StatusOK)
	raw, _ := json.Marshal(env.Data)
	if strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("GET /mounts 空表 = %s，期望 []", string(raw))
	}
}

// TestM3Contract9CreateMount 契约 9：POST /mounts → 201；424/400 错误面。
// 为什么需要：WinFsp 未装是 424（Q3 裁决），非 500；盘符占用/超 8 盘 400。
func TestM3Contract9CreateMount(t *testing.T) {
	h := newM3Harness(t)
	h.assertOK(http.MethodPost, "/api/v1/mounts",
		map[string]any{"accountId": "acc1", "cloudPath": "/aliyun/a", "driveLetter": "Y"},
		http.StatusCreated)
	h.assertErr(http.MethodPost, "/api/v1/mounts",
		map[string]any{"accountId": "acc1"},
		http.StatusBadRequest, model.CodeParamInvalid)
	// 424：未装 WinFsp（后端返回的 codeTable 决定 HTTP 状态）。
	h.mnts.createErr = model.E(model.CodeSysWinFspMissing, "未装 WinFsp")
	h.assertErr(http.MethodPost, "/api/v1/mounts",
		map[string]any{"accountId": "acc1", "cloudPath": "/aliyun/a"},
		424, model.CodeSysWinFspMissing)
	// 400：MAX_MOUNTS 已按 Q3 从 409 改为 400。
	h.mnts.createErr = model.E(model.CodeSysMaxMounts, "超过 8 盘")
	h.assertErr(http.MethodPost, "/api/v1/mounts",
		map[string]any{"accountId": "acc1", "cloudPath": "/aliyun/a"},
		http.StatusBadRequest, model.CodeSysMaxMounts)
}

// TestM3Contract10MountLetters 契约 10：GET /mounts/letters → 200（无 4xx 面）。
// 为什么需要：字面量段必须优先于 {mountId}，否则 letters 被当成 mountId 解析。
func TestM3Contract10MountLetters(t *testing.T) {
	h := newM3Harness(t)
	env := h.assertOK(http.MethodGet, "/api/v1/mounts/letters", nil, http.StatusOK)
	raw, _ := json.Marshal(env.Data)
	if !strings.Contains(string(raw), "D") || !strings.Contains(string(raw), "C") {
		t.Fatalf("letters 视图缺盘符: %s", string(raw))
	}
}

// TestM3Contract11PatchMount 契约 11：PATCH /mounts/{id} → 200。
// 为什么需要：切换 ≤2s 的入口；卸载卡死时 SYS_UNMOUNT_STUCK 保持 500（Q3）。
func TestM3Contract11PatchMount(t *testing.T) {
	h := newM3Harness(t)
	h.assertOK(http.MethodPatch, "/api/v1/mounts/m1", map[string]any{"mode": "ro"}, http.StatusOK)
	if h.mnts.lastID != "m1" {
		t.Fatalf("后端收到 id = %q", h.mnts.lastID)
	}
	h.mnts.patchErr = model.E(model.CodeSysUnmountStuck, "卸载超时")
	h.assertErr(http.MethodPatch, "/api/v1/mounts/m1", map[string]any{"mode": "rw"},
		http.StatusInternalServerError, model.CodeSysUnmountStuck)
}

// TestM3Contract12DeleteMount 契约 12：DELETE /mounts/{id}?purgeCache=true → 200。
// 为什么需要：purgeCache 布尔解析非法必须 400，不能静默当 false。
func TestM3Contract12DeleteMount(t *testing.T) {
	h := newM3Harness(t)
	h.assertOK(http.MethodDelete, "/api/v1/mounts/m1?purgeCache=true", nil, http.StatusOK)
	if !h.mnts.lastPurge {
		t.Fatal("purgeCache=true 未透传到后端")
	}
	h.assertErr(http.MethodDelete, "/api/v1/mounts/m1?purgeCache=notbool", nil,
		http.StatusBadRequest, model.CodeParamInvalid)
}

// TestM3Contract13Mount 契约 13：POST /mounts/{id}/mount → 200；424 错误面。
// 为什么需要：未装 WinFsp 时挂载动作也必须是 424（与契约 9 同口径）。
func TestM3Contract13Mount(t *testing.T) {
	h := newM3Harness(t)
	h.assertOK(http.MethodPost, "/api/v1/mounts/m1/mount", nil, http.StatusOK)
	h.mnts.mountErr = model.E(model.CodeSysWinFspMissing, "未装 WinFsp")
	h.assertErr(http.MethodPost, "/api/v1/mounts/m1/mount", nil,
		424, model.CodeSysWinFspMissing)
}

// TestM3Contract14Unmount 契约 14：POST /mounts/{id}/unmount → 200；503/500 错误面。
// 为什么需要：驱动暂不可用（503）与卸载超时（500）要区分，便于 UI 引导。
func TestM3Contract14Unmount(t *testing.T) {
	h := newM3Harness(t)
	h.assertOK(http.MethodPost, "/api/v1/mounts/m1/unmount", nil, http.StatusOK)
	h.mnts.unmountErr = model.E(model.CodeDriverUnsupported, "驱动暂不可用")
	h.assertErr(http.MethodPost, "/api/v1/mounts/m1/unmount", nil,
		http.StatusServiceUnavailable, model.CodeDriverUnsupported)
}

// TestM3AllRoutesRegistered 防漏注册：14 条路由逐条以"非 404"证明已注册。
// 为什么需要：漏注册时前端拿到 404 而不是 SYS_NOT_BUILT，难以定位。
func TestM3AllRoutesRegistered(t *testing.T) {
	h := newM3Harness(t)
	routes := []struct{ method, target string }{
		{http.MethodGet, "/api/v1/cache/status"},
		{http.MethodPatch, "/api/v1/cache/settings"},
		{http.MethodPost, "/api/v1/cache/evict"},
		{http.MethodPost, "/api/v1/cache/hydrate"},
		{http.MethodPost, "/api/v1/cache/release"},
		{http.MethodPost, "/api/v1/cache/pins"},
		{http.MethodDelete, "/api/v1/cache/pins/dummy"},
		{http.MethodGet, "/api/v1/mounts"},
		{http.MethodPost, "/api/v1/mounts"},
		{http.MethodGet, "/api/v1/mounts/letters"},
		{http.MethodPatch, "/api/v1/mounts/m1"},
		{http.MethodDelete, "/api/v1/mounts/m1"},
		{http.MethodPost, "/api/v1/mounts/m1/mount"},
		{http.MethodPost, "/api/v1/mounts/m1/unmount"},
	}
	if len(routes) != 14 {
		t.Fatalf("契约路由数 = %d，期望 14", len(routes))
	}
	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, rt.target, strings.NewReader("{}"))
		req.Header.Set("X-CSD-Request", "1")
		rec := httptest.NewRecorder()
		h.h.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound {
			t.Fatalf("路由未注册: %s %s", rt.method, rt.target)
		}
	}
}

// TestM3AdaptersNotBuilt 未装配时两个后端都返回可判定的 SYS_NOT_BUILT（500）。
// 为什么需要：QA 复核"适配器假设 Store 非 nil"——nil 注入必须可判定，不能 panic。
func TestM3AdaptersNotBuilt(t *testing.T) {
	s := New(Options{})
	cases := []struct{ method, target string }{
		{http.MethodGet, "/api/v1/cache/status"},
		{http.MethodGet, "/api/v1/mounts"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		var env Envelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s 响应非 Envelope: %v", tc.target, err)
		}
		if env.Code != string(model.CodeSysNotBuilt) {
			t.Fatalf("%s code = %v，期望 SYS_NOT_BUILT", tc.target, env.Code)
		}
	}
}

// 保证 fmt 被使用（测试消息中动态拼装 code 时用到）。
var _ = fmt.Sprintf
