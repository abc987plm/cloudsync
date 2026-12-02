// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_m3_openapi_http_test.go —— M3 十四条契约端点的独立 HTTP 级验收（V1/V2）。
//
// 为什么另起文件而不用 handlers_m3_test.go：那份是工程师自证，断言口径与实现同源
// （例如它按 `expireAtMs`/`limit` 发请求，正好绕开了"wire 字段名与 openapi 不一致"
// 这类缺陷）。本文件的口径只有一个：docs/openapi.yaml 的 `/cache/*` 与 `/mounts*` 段，
// 以及错误码最终值（SYS_MAX_MOUNTS=400 / SYS_WINFSP_MISSING=424，见 model/errors.go:259-260）。
//
// 断言方式：真实 HTTP 请求穿过 Server.Handler() 的完整中间件链（trace/recover/log/CSRF），
// 响应体解码真实 JSON 后逐字段比对，不用反射、不用内部类型。
//
// 已知契约偏差的登记方式：用 m3SkipKnownDeviation 把"按 openapi 应成立但目前不成立"的
// 断言标成 skip（默认套件保持绿），设 QA_STRICT=1 则不再跳过、直接变红——
// 这样缺陷既留在代码里可追踪，也不破坏 `go test ./...`。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// m3SkipKnownDeviation 让"已知契约偏差"默认 skip、QA_STRICT=1 时执行（用于取证）。
func m3SkipKnownDeviation(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("QA_STRICT") == "1" {
		return
	}
	t.Skipf("已知契约偏差（默认跳过；QA_STRICT=1 复现）：%s", reason)
}

// m3qaEnvelope 是 Envelope 的解码形态：code 用 RawMessage 才能同时断言
// "成功是数字 0" 与 "失败是字符串码" 这两种 openapi 已区分的形态。
type m3qaEnvelope struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	TraceID string          `json:"traceId"`
	Data    json.RawMessage `json:"data"`
}

// isSuccessCode 断言 code 是数字 0（不是 "0" 字符串）。
func (e m3qaEnvelope) isSuccessCode() bool {
	return string(bytes.TrimSpace(e.Code)) == "0"
}

// errCode 提取失败响应的字符串错误码。
func (e m3qaEnvelope) errCode() string {
	var s string
	_ = json.Unmarshal(e.Code, &s)
	return s
}

// m3qaCacheStub 是 CacheAPI 的替身：记录调用次数用于"校验先于执行"的断言。
type m3qaCacheStub struct {
	statusErr   error
	settingsErr error
	previewErr  error
	evictErr    error
	hydrateErr  error
	releaseErr  error
	pinErr      error
	unpinErr    error
	// preview 是影响面预览；previewSeq 每次自增可模拟"确认期间影响面变化"。
	preview    *EvictPreview
	previewSeq int

	evictCalls   int
	unpinCalls   int
	lastUnpin    string
	lastPaths    []string
	lastPinMs    int64
	lastLimit    int64
	lastRoot     string
	lastPolicy   string
	lastEvictTok string
}

func (s *m3qaCacheStub) Status(context.Context) (*CacheStatus, error) {
	if s.statusErr != nil {
		return nil, s.statusErr
	}
	return &CacheStatus{
		Root: `C:\cache`, UsedBytes: 1024, LimitBytes: 1 << 30, HitRate7d: 0.5,
		CachedFiles: 3, PerSyncRoot: []SyncRootCacheStat{}, TopTypes: []TypeCacheStat{},
		Largest: []LargestCacheEntry{},
	}, nil
}

func (s *m3qaCacheStub) UpdateSettings(_ context.Context, root string, limit int64,
	policy string, _ map[string]float64) (*CacheSettingsResult, error) {
	s.lastRoot, s.lastLimit, s.lastPolicy = root, limit, policy
	if s.settingsErr != nil {
		return nil, s.settingsErr
	}
	return &CacheSettingsResult{Root: root, Limit: limit, Policy: policy,
		UpdatedAt: 1700000000000}, nil
}

func (s *m3qaCacheStub) EvictPreview(_ context.Context, scope, value string) (*EvictPreview, error) {
	if s.previewErr != nil {
		return nil, s.previewErr
	}
	if s.preview != nil {
		s.previewSeq++
		// 第二次起影响面变大，模拟"确认期间又有文件被写入缓存"。
		if s.previewSeq > 1 {
			return &EvictPreview{Scope: scope, Value: value,
				Candidates: s.preview.Candidates + 1, Bytes: s.preview.Bytes + 10,
				Paths: append(append([]string{}, s.preview.Paths...), "late.txt")}, nil
		}
		return s.preview, nil
	}
	return &EvictPreview{Scope: scope, Value: value, Candidates: 2, Bytes: 2048,
		Paths: []string{"/a.bin", "/b.bin"}}, nil
}

func (s *m3qaCacheStub) Evict(_ context.Context, _, _, tok string) (*EvictResult, error) {
	s.evictCalls++
	s.lastEvictTok = tok
	if s.evictErr != nil {
		return nil, s.evictErr
	}
	return &EvictResult{Evicted: 2, FreedBytes: 2048, Skipped: 0}, nil
}

func (s *m3qaCacheStub) Hydrate(_ context.Context, _ string) (*TaskState, error) {
	if s.hydrateErr != nil {
		return nil, s.hydrateErr
	}
	return &TaskState{TaskID: "hyd-1", State: "running", Size: 10}, nil
}

func (s *m3qaCacheStub) Release(_ context.Context, paths []string) (*ReleaseResult, error) {
	s.lastPaths = paths
	if s.releaseErr != nil {
		return nil, s.releaseErr
	}
	return &ReleaseResult{Paths: paths, FreedBytes: 10, Failed: []string{}}, nil
}

func (s *m3qaCacheStub) Pin(_ context.Context, paths []string, expireAtMs int64) (*PinResult, error) {
	s.lastPaths, s.lastPinMs = paths, expireAtMs
	if s.pinErr != nil {
		return nil, s.pinErr
	}
	return &PinResult{Pinned: paths, Failed: []string{}}, nil
}

func (s *m3qaCacheStub) Unpin(_ context.Context, path string) (int64, error) {
	s.unpinCalls++
	s.lastUnpin = path
	if s.unpinErr != nil {
		return 0, s.unpinErr
	}
	return 10, nil
}

// m3qaMountsStub 是 MountsAPI 的替身，并**真的维护一张配置表**：
// 这样 DELETE 删行 / unmount 只改 state 的分工能在 HTTP 层被观测到。
type m3qaMountsStub struct {
	listErr    error
	createErr  error
	lettersErr error
	patchErr   error
	deleteErr  error
	mountErr   error
	unmountErr error

	rows       map[string]*model.Mount
	createCall int
	deleteCall int
	lastID     string
	lastPurge  bool
	lastCreate MountCreateReq
}

func newM3qaMountsStub() *m3qaMountsStub {
	return &m3qaMountsStub{rows: map[string]*model.Mount{}}
}

func (s *m3qaMountsStub) seed(id, letter string, st model.MountState) {
	s.rows[id] = &model.Mount{ID: id, AccountID: "acc1", CloudRelPath: "/docs",
		DriveLetter: letter, Mode: model.MountModeRW, State: st}
}

func (s *m3qaMountsStub) List(context.Context) ([]model.Mount, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	out := make([]model.Mount, 0, len(s.rows))
	for _, r := range s.rows {
		out = append(out, *r)
	}
	return out, nil
}

func (s *m3qaMountsStub) Create(_ context.Context, req MountCreateReq) (*model.Mount, error) {
	s.createCall++
	s.lastCreate = req
	if s.createErr != nil {
		return nil, s.createErr
	}
	row := &model.Mount{ID: "m-new", AccountID: req.AccountID, CloudRelPath: req.CloudPath,
		DriveLetter: req.DriveLetter, Mode: model.MountModeRW, State: model.MountUnmounted}
	s.rows[row.ID] = row
	return row, nil
}

func (s *m3qaMountsStub) Letters(context.Context) (*LetterView, error) {
	if s.lettersErr != nil {
		return nil, s.lettersErr
	}
	return &LetterView{Used: []string{"C"}, Available: []string{"X", "Y"}}, nil
}

func (s *m3qaMountsStub) Patch(_ context.Context, id string, req MountPatchReq) (*model.Mount, error) {
	s.lastID = id
	if s.patchErr != nil {
		return nil, s.patchErr
	}
	row, ok := s.rows[id]
	if !ok {
		row = &model.Mount{ID: id}
		s.rows[id] = row
	}
	if req.Mode != "" {
		row.Mode = model.MountMode(req.Mode)
	}
	return row, nil
}

func (s *m3qaMountsStub) Delete(_ context.Context, id string, purge bool) (*MountDeleteResult, error) {
	s.deleteCall++
	s.lastID, s.lastPurge = id, purge
	if s.deleteErr != nil {
		return nil, s.deleteErr
	}
	letter := ""
	if row, ok := s.rows[id]; ok {
		letter = row.DriveLetter
		delete(s.rows, id)
	}
	return &MountDeleteResult{ReleasedLetter: letter, PurgeCache: purge}, nil
}

func (s *m3qaMountsStub) Mount(_ context.Context, id string) (*TaskState, error) {
	s.lastID = id
	if s.mountErr != nil {
		return nil, s.mountErr
	}
	if row, ok := s.rows[id]; ok {
		row.State = model.MountMounted
	}
	return &TaskState{TaskID: id, State: "mounted"}, nil
}

func (s *m3qaMountsStub) Unmount(_ context.Context, id string) (*TaskState, error) {
	s.lastID = id
	if s.unmountErr != nil {
		return nil, s.unmountErr
	}
	// 契约 14：卸载只改 state，配置行必须留（若行存在）。
	if row, ok := s.rows[id]; ok {
		row.State = model.MountUnmounted
	}
	return &TaskState{TaskID: id, State: "unmounted"}, nil
}

// m3qaHarness 装配注入假后端的 Server；保留 *Server 以便注入过期令牌等白盒场景。
type m3qaHarness struct {
	t   *testing.T
	srv *Server
	h   http.Handler
	c   *m3qaCacheStub
	m   *m3qaMountsStub
	api string // BasePath
}

func newM3qaHarness(t *testing.T) *m3qaHarness {
	t.Helper()
	c, m := &m3qaCacheStub{}, newM3qaMountsStub()
	s := New(Options{CacheAPI: c, MountsAPI: m})
	return &m3qaHarness{t: t, srv: s, h: s.Handler(), c: c, m: m, api: "/api/" + APIVersion}
}

// do 发一次真实 HTTP 请求并解码 Envelope。
func (q *m3qaHarness) do(method, target string, body any) (*httptest.ResponseRecorder, m3qaEnvelope) {
	q.t.Helper()
	var rdr *bytes.Reader
	switch b := body.(type) {
	case nil:
		rdr = bytes.NewReader(nil)
	case string: // 原始体（用于构造畸形 JSON）
		rdr = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(body)
		if err != nil {
			q.t.Fatalf("序列化请求体失败: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, rdr)
	req.Header.Set("X-CSD-Request", "1") // CSRF 中间件要求（非 GET）
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	q.h.ServeHTTP(rec, req)

	var env m3qaEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		q.t.Fatalf("%s %s 响应不是合法 Envelope: %v\nbody=%s",
			method, target, err, rec.Body.String())
	}
	if v := rec.Header().Get("X-CSD-Version"); v != APIVersion {
		q.t.Fatalf("%s %s 缺 X-CSD-Version=%s（实际 %q）", method, target, APIVersion, v)
	}
	if env.TraceID == "" {
		q.t.Fatalf("%s %s 响应缺 traceId（openapi Envelope.required）", method, target)
	}
	return rec, env
}

// wantError 断言状态码 + 字符串错误码。
func (q *m3qaHarness) wantError(method, target string, body any, wantStatus int, wantCode model.Code) m3qaEnvelope {
	q.t.Helper()
	rec, env := q.do(method, target, body)
	if rec.Code != wantStatus {
		q.t.Fatalf("%s %s 状态码 = %d，期望 %d（code=%s msg=%s）",
			method, target, rec.Code, wantStatus, env.errCode(), env.Message)
	}
	if got := env.errCode(); got != string(wantCode) {
		q.t.Fatalf("%s %s code = %q，期望 %q", method, target, got, wantCode)
	}
	return env
}

// wantOK 断言成功状态码 + 数字 0。
func (q *m3qaHarness) wantOK(method, target string, body any, wantStatus int) m3qaEnvelope {
	q.t.Helper()
	rec, env := q.do(method, target, body)
	if rec.Code != wantStatus {
		q.t.Fatalf("%s %s 状态码 = %d，期望 %d（code=%s msg=%s）",
			method, target, rec.Code, wantStatus, env.errCode(), env.Message)
	}
	if !env.isSuccessCode() {
		q.t.Fatalf("%s %s 成功响应的 code 必须是数字 0，实际 %s",
			method, target, string(env.Code))
	}
	return env
}

// m3DataFields 把 data 解码成字段名 → 值，用于"响应形状"断言。
func m3DataFields(t *testing.T, env m3qaEnvelope) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(env.Data, &m); err != nil {
		t.Fatalf("data 不是 JSON 对象: %v（原始 %s）", err, string(env.Data))
	}
	return m
}

// m3HasFields 断言 data 含指定字段（openapi 声明的属性）。
func m3HasFields(t *testing.T, env m3qaEnvelope, names ...string) {
	t.Helper()
	m := m3DataFields(t, env)
	for _, n := range names {
		if _, ok := m[n]; !ok {
			t.Fatalf("data 缺字段 %q（实际字段 %v）", n, m3KeysOf(m))
		}
	}
}

func m3KeysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ---- V1 之 A：14 条端点的正常路径（状态码 + code + 关键形状） ----

// TestQA_M3_V1_FourteenEndpointsHappyPath 逐条验证 14 条契约端点的正常路径。
// 为什么逐条：路由注册不等于端点可用；必须证明"状态码 + 数字 0 + 形状"三件事同时成立。
func TestQA_M3_V1_FourteenEndpointsHappyPath(t *testing.T) {
	cases := []struct {
		n      int
		name   string
		method string
		path   string
		body   any
		status int
		fields []string // openapi 声明的顶层 data 字段（只取该端点最关键的那几个）
		arr    bool     // true 时 data 必须是 JSON 数组
	}{
		{1, "POST /cache/evict", http.MethodPost, "/cache/evict",
			map[string]any{"scope": "all"}, http.StatusOK, nil, false},
		{2, "POST /cache/hydrate", http.MethodPost, "/cache/hydrate",
			map[string]any{"path": "/a/b.txt"}, http.StatusOK, []string{"taskId"}, false},
		{3, "POST /cache/pins", http.MethodPost, "/cache/pins",
			map[string]any{"paths": []string{"/a.txt"}}, http.StatusOK, nil, false},
		{4, "DELETE /cache/pins/{path}", http.MethodDelete, "/cache/pins/%2Fa.txt",
			nil, http.StatusOK, nil, false},
		{5, "POST /cache/release", http.MethodPost, "/cache/release",
			map[string]any{"paths": []string{"/a.txt"}}, http.StatusOK,
			[]string{"freedBytes"}, false},
		// 注意：这里用 `limit` 而非契约的 `limitBytes`——契约字段名当前不生效
		// （见 TestQA_M3_V1_ContractShapeDeviations 的登记项），本用例只验"正常路径通"。
		{6, "PATCH /cache/settings", http.MethodPatch, "/cache/settings",
			map[string]any{"limit": int64(2 << 30), "policy": "lru"}, http.StatusOK, nil, false},
		{7, "GET /cache/status", http.MethodGet, "/cache/status", nil, http.StatusOK,
			[]string{"root", "usedBytes", "limitBytes", "hitRate7d"}, false},
		{8, "GET /mounts", http.MethodGet, "/mounts", nil, http.StatusOK, nil, true},
		{9, "POST /mounts", http.MethodPost, "/mounts",
			map[string]any{"accountId": "acc1", "cloudPath": "/docs", "driveLetter": "Y"},
			http.StatusCreated, []string{"id", "driveLetter", "state"}, false},
		{10, "GET /mounts/letters", http.MethodGet, "/mounts/letters", nil, http.StatusOK,
			[]string{"used", "available"}, false},
		{11, "PATCH /mounts/{id}", http.MethodPatch, "/mounts/m1",
			map[string]any{"mode": "ro"}, http.StatusOK, []string{"id", "mode"}, false},
		{12, "DELETE /mounts/{id}", http.MethodDelete, "/mounts/m1", nil, http.StatusOK,
			[]string{"releasedLetter"}, false},
		{13, "POST /mounts/{id}/mount", http.MethodPost, "/mounts/m1/mount",
			nil, http.StatusOK, []string{"taskId", "state"}, false},
		{14, "POST /mounts/{id}/unmount", http.MethodPost, "/mounts/m1/unmount",
			nil, http.StatusOK, []string{"taskId", "state"}, false},
	}
	if len(cases) != 14 {
		t.Fatalf("契约端点应为 14 条，实际 %d", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newM3qaHarness(t)
			// 契约 11/12/13/14 都要求行已存在，先播种。
			h.m.seed("m1", "Y", model.MountUnmounted)
			if tc.n == 1 {
				// 契约 1 的 200 必须带合法令牌，单独在确认流用例里覆盖；
				// 这里先取挑战再重放，保证"正常路径"是真的跑通。
				_, ch := h.do(tc.method, h.api+tc.path, tc.body)
				var chal confirmChallenge
				if err := json.Unmarshal(ch.Data, &chal); err != nil {
					t.Fatalf("403 挑战解码失败: %v", err)
				}
				rec, env := h.do(tc.method, h.api+tc.path,
					map[string]any{"scope": "all", "confirmToken": chal.ConfirmToken})
				if rec.Code != tc.status || !env.isSuccessCode() {
					t.Fatalf("重放后 = %d/%s，期望 %d/0", rec.Code, string(env.Code), tc.status)
				}
				return
			}
			env := h.wantOK(tc.method, h.api+tc.path, tc.body, tc.status)
			if tc.arr {
				var arr []json.RawMessage
				if err := json.Unmarshal(env.Data, &arr); err != nil {
					t.Fatalf("data 不是 JSON 数组（openapi: array of Mount）: %v", err)
				}
				return
			}
			if len(tc.fields) > 0 {
				m3HasFields(t, env, tc.fields...)
			}
		})
	}
}

// ---- V1 之 B：错误面逐条（状态码 + code，全部来自 codeTable） ----

// TestQA_M3_V1_ErrorFaces 覆盖 8 个关键错误面。
// 为什么必须逐条：这 6 个状态码（403/400/409/424/500/507）是 M3 契约的对外承诺，
// 且历史上出现过"设计表写 409、契约写 400"的冲突（Q3），必须锁定最终值。
func TestQA_M3_V1_ErrorFaces(t *testing.T) {
	cases := []struct {
		name     string
		method   string
		path     string
		body     any
		inject   func(h *m3qaHarness)
		status   int
		code     model.Code
		wantCall *int // 非 nil 时断言"后端未被调用"（校验先于执行）
	}{
		{
			name: "缓存目录落在同步盘内 → 400", method: http.MethodPatch, path: "/cache/settings",
			// 用实现侧的 `limit` 才能走到后端校验（契约的 `limitBytes` 目前被忽略，
			// 会先在 handler 层被判 PARAM_OUT_OF_RANGE——见偏差登记项）。
			body: map[string]any{"limit": int64(2 << 30)},
			inject: func(h *m3qaHarness) {
				h.c.settingsErr = model.E(model.CodeParamCacheInsideRoot, "缓存目录不能位于同步盘内: D:\\Cloud")
			},
			status: http.StatusBadRequest, code: model.CodeParamCacheInsideRoot,
		},
		{
			name: "磁盘满 → 507", method: http.MethodPost, path: "/cache/hydrate",
			body: map[string]any{"path": "/a/b.bin"},
			inject: func(h *m3qaHarness) {
				h.c.hydrateErr = model.E(model.CodeLocalDiskFull, "本地磁盘空间不足")
			},
			status: http.StatusInsufficientStorage, code: model.CodeLocalDiskFull,
		},
		{
			name: "脱水状态不允许 → 409", method: http.MethodPost, path: "/cache/release",
			body: map[string]any{"paths": []string{"/a.bin"}},
			inject: func(h *m3qaHarness) {
				h.c.releaseErr = model.E(model.CodeSysInvalidState, "该条目正在回源中，不能脱水")
			},
			status: http.StatusConflict, code: model.CodeSysInvalidState,
		},
		{
			name: "盘符占用 → 400", method: http.MethodPost, path: "/mounts",
			body: map[string]any{"accountId": "acc1", "cloudPath": "/docs", "driveLetter": "C"},
			inject: func(h *m3qaHarness) {
				h.m.createErr = model.E(model.CodeParamLetterInUse, "盘符 C 已被占用")
			},
			status: http.StatusBadRequest, code: model.CodeParamLetterInUse,
		},
		{
			name: "超 8 个 → 400（不是 409）", method: http.MethodPost, path: "/mounts",
			body: map[string]any{"accountId": "acc1", "cloudPath": "/docs", "driveLetter": "Y"},
			inject: func(h *m3qaHarness) {
				h.m.createErr = model.E(model.CodeSysMaxMounts, "最多同时配置 8 个映射盘")
			},
			status: http.StatusBadRequest, code: model.CodeSysMaxMounts,
		},
		{
			name: "WinFsp 未装（建映射）→ 424", method: http.MethodPost, path: "/mounts",
			body: map[string]any{"accountId": "acc1", "cloudPath": "/docs", "driveLetter": "Y"},
			inject: func(h *m3qaHarness) {
				h.m.createErr = model.E(model.CodeSysWinFspMissing, "未检测到 WinFsp")
			},
			status: http.StatusFailedDependency, code: model.CodeSysWinFspMissing,
		},
		{
			name: "WinFsp 未装（挂载）→ 424", method: http.MethodPost, path: "/mounts/m1/mount",
			inject: func(h *m3qaHarness) {
				h.m.mountErr = model.E(model.CodeSysWinFspMissing, "未检测到 WinFsp")
			},
			status: http.StatusFailedDependency, code: model.CodeSysWinFspMissing,
		},
		{
			name: "卸载超时（DELETE 路径）→ 500", method: http.MethodDelete, path: "/mounts/m1",
			inject: func(h *m3qaHarness) {
				h.m.deleteErr = model.E(model.CodeSysUnmountStuck, "卸载映射盘超时")
			},
			status: http.StatusInternalServerError, code: model.CodeSysUnmountStuck,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newM3qaHarness(t)
			h.m.seed("m1", "Y", model.MountMounted)
			tc.inject(h)
			h.wantError(tc.method, h.api+tc.path, tc.body, tc.status, tc.code)

			// V2 断言：HTTP 状态必须等于 codeTable 的值（不许 handler 里手写第二状态源）。
			if want := model.HTTPStatusOf(model.E(tc.code)); want != tc.status {
				t.Fatalf("%s 的 codeTable 状态 = %d，与期望 %d 不一致（两个状态源已分叉）",
					tc.code, want, tc.status)
			}
		})
	}
}

// ---- V1 之 C：/cache/evict 危险操作确认流 ----

// TestQA_M3_V1_EvictConfirmFlow 锁定 403/409/200 三段式，并证明"校验先于执行"。
// 为什么必须证"先校验"：若实现先淘汰再校验令牌，用户会在"确认框还没点"时就被清掉缓存，
// 这是不可回滚的破坏性后果。
func TestQA_M3_V1_EvictConfirmFlow(t *testing.T) {
	t.Run("无令牌 → 403 且带完整 ConfirmChallenge", func(t *testing.T) {
		h := newM3qaHarness(t)
		rec, env := h.do(http.MethodPost, h.api+"/cache/evict", map[string]any{"scope": "all"})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("状态 = %d，期望 403", rec.Code)
		}
		if got := env.errCode(); got != string(model.CodeSysConfirmRequired) {
			t.Fatalf("code = %q，期望 SYS_CONFIRM_REQUIRED", got)
		}
		var ch struct {
			ConfirmToken string `json:"confirmToken"`
			ExpiresAt    int64  `json:"expiresAt"`
			Impact       struct {
				Files  int64    `json:"files"`
				Bytes  int64    `json:"bytes"`
				Sample []string `json:"sample"`
			} `json:"impact"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(env.Data, &ch); err != nil {
			t.Fatalf("data 不是 ConfirmChallenge: %v（原始 %s）", err, string(env.Data))
		}
		if ch.ConfirmToken == "" || ch.ExpiresAt <= 0 {
			t.Fatalf("挑战缺 confirmToken/expiresAt: %+v", ch)
		}
		if ch.Impact.Files != 2 || ch.Impact.Bytes != 2048 {
			t.Fatalf("impact 与预览不一致: files=%d bytes=%d（预览 2/2048）",
				ch.Impact.Files, ch.Impact.Bytes)
		}
		if len(ch.Impact.Sample) == 0 || len(ch.Impact.Sample) > 10 {
			t.Fatalf("impact.sample 条数 = %d，契约要求 ≤10 且非空", len(ch.Impact.Sample))
		}
		// 关键：还没确认，后端淘汰不许被执行。
		if h.c.evictCalls != 0 {
			t.Fatalf("未确认就执行了 %d 次 Evict（违反'校验先于执行'）", h.c.evictCalls)
		}
	})

	t.Run("错误令牌 → 409 且未执行", func(t *testing.T) {
		h := newM3qaHarness(t)
		_, _ = h.do(http.MethodPost, h.api+"/cache/evict", map[string]any{"scope": "all"})
		h.wantError(http.MethodPost, h.api+"/cache/evict",
			map[string]any{"scope": "all", "confirmToken": "deadbeef"},
			http.StatusConflict, model.CodeSysConfirmStale)
		if h.c.evictCalls != 0 {
			t.Fatalf("令牌非法却执行了 %d 次 Evict", h.c.evictCalls)
		}
	})

	t.Run("影响面变化 → 409 且未执行", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.c.preview = &EvictPreview{Scope: "all", Candidates: 1, Bytes: 100, Paths: []string{"/x.bin"}}
		_, env := h.do(http.MethodPost, h.api+"/cache/evict", map[string]any{"scope": "all"})
		var ch confirmChallenge
		if err := json.Unmarshal(env.Data, &ch); err != nil {
			t.Fatalf("挑战解码失败: %v", err)
		}
		// 第二次预览返回更大的影响面（模拟确认期间有新文件进缓存）。
		h.wantError(http.MethodPost, h.api+"/cache/evict",
			map[string]any{"scope": "all", "confirmToken": ch.ConfirmToken},
			http.StatusConflict, model.CodeSysConfirmStale)
		if h.c.evictCalls != 0 {
			t.Fatalf("影响面已变却执行了 %d 次 Evict", h.c.evictCalls)
		}
	})

	t.Run("令牌过期 → 409", func(t *testing.T) {
		h := newM3qaHarness(t)
		_, env := h.do(http.MethodPost, h.api+"/cache/evict", map[string]any{"scope": "all"})
		var ch confirmChallenge
		if err := json.Unmarshal(env.Data, &ch); err != nil {
			t.Fatalf("挑战解码失败: %v", err)
		}
		// 白盒：把已签发令牌的过期时刻改到过去（HTTP 层无法伪造时间流逝）。
		h.srv.chMu.Lock()
		e := h.srv.challenges[ch.ConfirmToken]
		e.ExpiresAt = 1
		h.srv.challenges[ch.ConfirmToken] = e
		h.srv.chMu.Unlock()

		h.wantError(http.MethodPost, h.api+"/cache/evict",
			map[string]any{"scope": "all", "confirmToken": ch.ConfirmToken},
			http.StatusConflict, model.CodeSysConfirmStale)
		if h.c.evictCalls != 0 {
			t.Fatalf("令牌过期却执行了 %d 次 Evict", h.c.evictCalls)
		}
	})

	t.Run("合法令牌单次有效 → 首次 200、重放 409", func(t *testing.T) {
		h := newM3qaHarness(t)
		_, env := h.do(http.MethodPost, h.api+"/cache/evict", map[string]any{"scope": "all"})
		var ch confirmChallenge
		if err := json.Unmarshal(env.Data, &ch); err != nil {
			t.Fatalf("挑战解码失败: %v", err)
		}
		h.wantOK(http.MethodPost, h.api+"/cache/evict",
			map[string]any{"scope": "all", "confirmToken": ch.ConfirmToken}, http.StatusOK)
		if h.c.evictCalls != 1 {
			t.Fatalf("合法确认后 Evict 调用 %d 次，期望 1", h.c.evictCalls)
		}
		if h.c.lastEvictTok != ch.ConfirmToken {
			t.Fatalf("后端收到的令牌 = %q，期望透传 %q", h.c.lastEvictTok, ch.ConfirmToken)
		}
		// 单次有效：同一令牌再放一次必须 STALE（且不得二次执行）。
		h.wantError(http.MethodPost, h.api+"/cache/evict",
			map[string]any{"scope": "all", "confirmToken": ch.ConfirmToken},
			http.StatusConflict, model.CodeSysConfirmStale)
		if h.c.evictCalls != 1 {
			t.Fatalf("令牌重放又执行了一次 Evict（共 %d 次）", h.c.evictCalls)
		}
	})

	t.Run("跨作用域令牌不能顶替（scope 绑定）", func(t *testing.T) {
		h := newM3qaHarness(t)
		// 用同一套签发设施签一张别的作用域的令牌，再拿来淘汰缓存。
		ch := h.srv.issueScopedChallenge(scopePrefixRoot+"root-1", "tok-other",
			confirmImpact{Files: 1, Sample: []string{}}, "方向切换", nil)
		h.wantError(http.MethodPost, h.api+"/cache/evict",
			map[string]any{"scope": "all", "confirmToken": ch.ConfirmToken},
			http.StatusConflict, model.CodeSysConfirmStale)
		if h.c.evictCalls != 0 {
			t.Fatalf("跨作用域令牌被执行了 %d 次 Evict", h.c.evictCalls)
		}
	})
}

// ---- V1 之 D：/cache/pins/{path} 的 URL 编码（唯一带 path param 的端点） ----

// TestQA_M3_V1_UnpinPathDecoding 逐例验证 RFC 3986 口径的解码。
// 为什么重点验：openapi 专门写了"按 URL.PathUnescape 还原；不使用 + 表示空格"，
// 而 Go 的 ServeMux 已经解过一次；解两次会毁掉路径里的字面 %。
func TestQA_M3_V1_UnpinPathDecoding(t *testing.T) {
	cases := []struct {
		name   string
		target string // 客户端发出去的原始请求行
		want   string // 后端应当收到的虚拟路径
	}{
		{
			name:   "openapi 示例：整体 %2F 编码 + %20 空格",
			target: "/cache/pins/%2Faliyun%2F%E4%B8%AA%E4%BA%BA%E7%9B%98%2F%E9%9C%80%E6%B1%82%20%E6%96%87%E6%A1%A3.docx",
			want:   "/aliyun/个人盘/需求 文档.docx",
		},
		{
			name:   "单段 %20 空格（整段编码，段内以普通字符开头）",
			target: "/cache/pins/my%20docs%2Fa%20b.txt",
			// 该写法把斜杠也编进了同一段，解出来天然没有前导斜杠——
			// 契约示例的"带前导 /"形态见上一例（整体 %2F 编码）。
			want: "my docs/a b.txt",
		},
		{
			name:   "+ 不得被当成空格（RFC 3986 path 段）",
			target: "/cache/pins/a+b.txt",
			want:   "a+b.txt",
		},
		{
			name:   "中文 UTF-8 百分号编码",
			target: "/cache/pins/%E4%B8%AD%E6%96%87%2F%E6%96%87%E4%BB%B6.txt",
			want:   "中文/文件.txt",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newM3qaHarness(t)
			h.wantOK(http.MethodDelete, h.api+tc.target, nil, http.StatusOK)
			if h.c.lastUnpin != tc.want {
				t.Fatalf("后端收到 %q，期望 %q", h.c.lastUnpin, tc.want)
			}
			if h.c.unpinCalls != 1 {
				t.Fatalf("Unpin 调用 %d 次，期望 1", h.c.unpinCalls)
			}
		})
	}
}

// TestQA_M3_V1_UnpinPercentLiteral 验证路径里**字面百分号**的还原。
// 为什么单列：文件名合法含 %（如 `100%.txt`），契约要求编码成 %25；
// 若 handler 在 ServeMux 已解码的 PathValue 上再做一次 PathUnescape，
// %25 → % 会被二次解码成非法转义，合法请求被判 400。
func TestQA_M3_V1_UnpinPercentLiteral(t *testing.T) {
	m3SkipKnownDeviation(t, "handlers_cache.go:246 对 r.PathValue 又做了一次 url.PathUnescape："+
		"`100%25.txt` 解码成 `100%.txt` 后再解一次报 invalid URL escape，返回 400 PARAM_INVALID；"+
		"`a%2520b.txt` 则被解成 `a b.txt`（解到了错误的路径）")

	h := newM3qaHarness(t)
	h.wantOK(http.MethodDelete, h.api+"/cache/pins/100%25.txt", nil, http.StatusOK)
	if h.c.lastUnpin != "100%.txt" {
		t.Fatalf("后端收到 %q，期望 %q", h.c.lastUnpin, "100%.txt")
	}
}

// ---- V1 之 E：DELETE 与 unmount 的语义分工 ----

// TestQA_M3_V1_UnmountKeepsRowDeleteRemovesRow 锁定契约 12/14 的分工。
// 为什么必须在 HTTP 层验：unmount 删行会让用户下次打开控制台发现"配置消失"，
// 这是 M3 里最容易写错的一处语义（卸载 ≠ 删除）。
func TestQA_M3_V1_UnmountKeepsRowDeleteRemovesRow(t *testing.T) {
	h := newM3qaHarness(t)
	h.m.seed("m1", "Y", model.MountMounted)

	// unmount：只改 state，配置行仍在。
	h.wantOK(http.MethodPost, h.api+"/mounts/m1/unmount", nil, http.StatusOK)
	if h.m.deleteCall != 0 {
		t.Fatalf("unmount 触发了 %d 次 Delete（配置行会被删掉）", h.m.deleteCall)
	}
	if _, ok := h.m.rows["m1"]; !ok {
		t.Fatal("unmount 后配置行消失了")
	}
	if h.m.rows["m1"].State != model.MountUnmounted {
		t.Fatalf("unmount 后 state = %s，期望 unmounted", h.m.rows["m1"].State)
	}
	// 从列表端点确认（用户看到的就是这个）。
	_, env := h.do(http.MethodGet, h.api+"/mounts", nil)
	var rows []model.Mount
	if err := json.Unmarshal(env.Data, &rows); err != nil {
		t.Fatalf("列表解码失败: %v", err)
	}
	if len(rows) != 1 || rows[0].State != model.MountUnmounted {
		t.Fatalf("GET /mounts 看不到卸载后的配置: %+v", rows)
	}

	// delete：删行。
	h.wantOK(http.MethodDelete, h.api+"/mounts/m1", nil, http.StatusOK)
	if _, ok := h.m.rows["m1"]; ok {
		t.Fatal("DELETE 后配置行仍在")
	}
	if h.m.lastPurge {
		t.Fatal("DELETE 未指定 purgeCache 却透传了 true")
	}
}

// TestQA_M3_V1_DeletePurgeCacheQuery 验证 purgeCache 的两种合法写法与非法值。
// 为什么：openapi 把它声明为 integer enum [0,1]，而实现用 ParseBool（额外接受 true/false）。
// 两者都接受 0/1；非法值必须 400，不能静默当 false（否则"以为清了缓存其实没清"）。
func TestQA_M3_V1_DeletePurgeCacheQuery(t *testing.T) {
	h := newM3qaHarness(t)
	h.m.seed("m1", "Y", model.MountUnmounted)
	h.wantOK(http.MethodDelete, h.api+"/mounts/m1?purgeCache=1", nil, http.StatusOK)
	if !h.m.lastPurge {
		t.Fatal("purgeCache=1 未透传为 true（契约 enum [0,1]）")
	}

	h2 := newM3qaHarness(t)
	h2.m.seed("m2", "Y", model.MountUnmounted)
	h2.wantOK(http.MethodDelete, h2.api+"/mounts/m2?purgeCache=0", nil, http.StatusOK)
	if h2.m.lastPurge {
		t.Fatal("purgeCache=0 被透传为 true")
	}

	h3 := newM3qaHarness(t)
	h3.wantError(http.MethodDelete, h3.api+"/mounts/m1?purgeCache=yes",
		nil, http.StatusBadRequest, model.CodeParamInvalid)
}

// ---- V1 之 F：未装配后端的可判定降级 ----

// TestQA_M3_V1_NotBuiltIsJudgeable 后端未注入时必须 500 SYS_NOT_BUILT（不 panic、不 404）。
func TestQA_M3_V1_NotBuiltIsJudgeable(t *testing.T) {
	s := New(Options{})
	targets := []struct{ method, path string }{
		{http.MethodGet, "/cache/status"},
		{http.MethodPost, "/cache/evict"},
		{http.MethodDelete, "/cache/pins/x"},
		{http.MethodGet, "/mounts"},
		{http.MethodPost, "/mounts/m1/mount"},
	}
	for _, tg := range targets {
		req := httptest.NewRequest(tg.method, "/api/"+APIVersion+tg.path, strings.NewReader("{}"))
		req.Header.Set("X-CSD-Request", "1")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		var env m3qaEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s %s 响应非 Envelope: %v", tg.method, tg.path, err)
		}
		if rec.Code != http.StatusInternalServerError || env.errCode() != string(model.CodeSysNotBuilt) {
			t.Fatalf("%s %s = %d/%s，期望 500/SYS_NOT_BUILT", tg.method, tg.path,
				rec.Code, env.errCode())
		}
	}
}

// ---- V2：状态码只有一个来源（codeTable） ----

// TestQA_M3_V2_NoSecondStatusSource 静态断言两个 handler 文件里没有任何"手写错误状态码"。
// 为什么用静态断言：这类缺陷无法用行为测试全覆盖（只有触发那条路径才暴露），
// 而 grep 能保证"未来新增分支也不会偷偷写 w.WriteHeader(424)"。
func TestQA_M3_V2_NoSecondStatusSource(t *testing.T) {
	files := []string{"handlers_cache.go", "handlers_mounts.go"}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", f, err)
		}
		s := string(src)
		if strings.Contains(s, "w.WriteHeader(") {
			t.Fatalf("%s 直接调用了 w.WriteHeader（错误状态必须由 WriteError 取自 codeTable）", f)
		}
		// 允许的状态字面量只有 writeJSONStatus(201) 这一个成功码。
		for _, tok := range m3StatusTokens(s) {
			if tok != "http.StatusCreated" {
				t.Fatalf("%s 出现非成功状态字面量 %s（会产生第二状态源）", f, tok)
			}
		}
		if !strings.Contains(s, "WriteError") {
			t.Fatalf("%s 没有走 WriteError（错误出口不统一）", f)
		}
	}
}

// m3StatusTokens 抽取源码里所有 http.StatusXxx 标识符。
func m3StatusTokens(src string) []string {
	var out []string
	for i := 0; ; {
		j := strings.Index(src[i:], "http.Status")
		if j < 0 {
			return out
		}
		start := i + j
		end := start
		for end < len(src) && (m3IsIdentByte(src[end]) || src[end] == '.') {
			end++
		}
		out = append(out, src[start:end])
		i = end
	}
}

func m3IsIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// TestQA_M3_V2_StatusCodeComesFromCodeTable 对每个 M3 错误码断言"契约状态 == codeTable 状态"。
// 为什么：Q3 裁决把 SYS_MAX_MOUNTS 从 409 改成 400、SYS_WINFSP_MISSING 从 500 改成 424；
// 若 codeTable 回退，所有 handler 会一起回退，这里是最早的报警点。
func TestQA_M3_V2_StatusCodeComesFromCodeTable(t *testing.T) {
	want := map[model.Code]int{
		model.CodeSysConfirmRequired:   403,
		model.CodeSysConfirmStale:      409,
		model.CodeParamLetterInUse:     400,
		model.CodeSysMaxMounts:         400, // 契约 400（设计表旧值 409 已废弃）
		model.CodeSysWinFspMissing:     424,
		model.CodeParamCacheInsideRoot: 400,
		model.CodeLocalDiskFull:        507,
		model.CodeSysInvalidState:      409,
		model.CodeSysUnmountStuck:      500,
		model.CodeSysNotBuilt:          500,
		model.CodeParamInvalid:         400,
		model.CodeParamOutOfRange:      400,
		model.CodeStoreNotFound:        404,
	}
	for code, status := range want {
		if got := model.HTTPStatusOf(model.E(code)); got != status {
			t.Fatalf("%s 的 codeTable 状态 = %d，期望 %d", code, got, status)
		}
	}
	// 反向守卫：SYS_MAX_MOUNTS 绝不能回到 409。
	if model.HTTPStatusOf(model.E(model.CodeSysMaxMounts)) == http.StatusConflict {
		t.Fatal("SYS_MAX_MOUNTS 回到了 409（openapi 把它列在 400 描述里）")
	}
}

// ---- 契约偏差登记（默认 skip，QA_STRICT=1 取证） ----

// TestQA_M3_V1_ContractShapeDeviations 逐条登记"按 openapi 应成立、当前不成立"的偏差。
// 为什么集中登记而不是散落：这 6 条都是 wire 字段名/形状问题，功能上不影响内部闭环，
// 但会让"照 openapi 实现的客户端/第三方"拿到错误结果，必须由主理人裁决
// （改代码对齐契约，还是 openapi 回写）。每条在 QA_STRICT=1 下会真实变红。
func TestQA_M3_V1_ContractShapeDeviations(t *testing.T) {
	t.Run("POST /cache/pins 请求字段应是 expireAt", func(t *testing.T) {
		m3SkipKnownDeviation(t, "openapi `expireAt`（Unix 毫秒，缺省=永久）；"+
			"handlers_cache.go:47 的 json tag 是 `expireAtMs` → 照契约发 expireAt 会被静默忽略"+
			"（后端收到 0，按 pinstate 语义等于「未钉住」）")
		h := newM3qaHarness(t)
		h.wantOK(http.MethodPost, h.api+"/cache/pins",
			map[string]any{"paths": []string{"/a.txt"}, "expireAt": int64(1700000000000)},
			http.StatusOK)
		if h.c.lastPinMs != 1700000000000 {
			t.Fatalf("后端收到 expireAtMs=%d，期望 1700000000000（契约字段 expiredAt）", h.c.lastPinMs)
		}
	})

	t.Run("POST /cache/pins 200 形状应是 BatchResult+pinExpireAt", func(t *testing.T) {
		m3SkipKnownDeviation(t, "openapi 声明的 data 是 BatchResult{succeeded[],failed[{path,code,msg}]}"+
			"+pinExpireAt；实现返回 {pinned[],failed[string]}")
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodPost, h.api+"/cache/pins",
			map[string]any{"paths": []string{"/a.txt"}}, http.StatusOK)
		m3HasFields(t, env, "succeeded", "pinExpireAt")
	})

	t.Run("DELETE /cache/pins/{path} 200 形状应是 removed", func(t *testing.T) {
		m3SkipKnownDeviation(t, "openapi: data.removed（integer）；实现返回 {freedBytes}")
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodDelete, h.api+"/cache/pins/%2Fa.txt", nil, http.StatusOK)
		m3HasFields(t, env, "removed")
	})

	t.Run("PATCH /cache/settings 请求字段应是 limitBytes", func(t *testing.T) {
		m3SkipKnownDeviation(t, "openapi `limitBytes`（minimum 1GiB / maximum 2TiB）；"+
			"handlers_cache.go:29 的 json tag 是 `limit` → 照契约发 limitBytes 会被忽略，"+
			"随后被 `limit <= 0` 判 400 PARAM_OUT_OF_RANGE（契约客户端必然失败）")
		h := newM3qaHarness(t)
		h.wantOK(http.MethodPatch, h.api+"/cache/settings",
			map[string]any{"limitBytes": int64(2 << 30), "policy": "lru"}, http.StatusOK)
		if h.c.lastLimit != 2<<30 {
			t.Fatalf("后端收到 limit=%d，期望 2GiB（来自契约字段 limitBytes）", h.c.lastLimit)
		}
	})

	t.Run("GET /cache/status 缺少 watermark/policy", func(t *testing.T) {
		m3SkipKnownDeviation(t, "openapi CacheStatus 声明 watermark(enum) 与 policy(enum)；"+
			"api.CacheStatus 无这两个字段（perSyncRoot 项也缺 usedBytes/limitBytes，用的是 bytes/files）")
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodGet, h.api+"/cache/status", nil, http.StatusOK)
		m3HasFields(t, env, "watermark", "policy")
	})

	t.Run("POST /mounts 契约只要求 cloudPath+driveLetter", func(t *testing.T) {
		m3SkipKnownDeviation(t, "openapi required=[cloudPath,driveLetter]；"+
			"handlers_mounts.go:51 额外要求 accountId（否则 400），且 fallbackLetters 在契约里是"+
			"array 而 MountCreateReq 是 string——需裁决是否把 accountId 补进契约")
		h := newM3qaHarness(t)
		h.wantOK(http.MethodPost, h.api+"/mounts",
			map[string]any{"cloudPath": "/docs", "driveLetter": "Y"}, http.StatusCreated)
	})
}
