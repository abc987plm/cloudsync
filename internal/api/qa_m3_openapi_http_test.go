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
// 【M3 终验修订】上一轮登记为"已知契约偏差"的 6 条断言，其代码侧已全部修复
// （45bffab / 1101c7b / 866a867 / cc254f5），因此本文件的跳过逻辑已**整体删除**：
// 那 6 条现在是无条件硬断言。回归一旦出现，套件直接变红，不再有 QA_STRICT 这层
// "默认绿"的遮羞布可藏。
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
	// unpinFreed 是 Unpin 返回的释放字节数（>0 → removed=1，=0 → removed=0）。
	unpinFreed int64
	// pinFailed 是 Pin 回报的失败路径（用于断言 failed[] 的项形状）。
	pinFailed []string
	// FR-47 校验作业三条的注入错误与调用记录。
	verifyStartErr    error
	verifyProgressErr error
	verifyCancelErr   error
	lastVerifyMode    string
	lastJobID         string

	evictCalls   int
	unpinCalls   int
	lastUnpin    string
	lastPaths    []string
	lastPinMs    int64
	lastLimit    int64
	lastRoot     string
	lastPolicy   string
	lastWeights  map[string]float64
	lastEvictTok string
}

func (s *m3qaCacheStub) Status(context.Context) (*CacheStatus, error) {
	if s.statusErr != nil {
		return nil, s.statusErr
	}
	// 故意填满契约 CacheStatus 的每个字段（含 watermark/policy 与三个子结构），
	// 这样"字段在 wire 上丢了"才会被 TestQA_M3_V2_* 抓到，而不是被零值蒙过去。
	return &CacheStatus{
		Root: `C:\cache`, UsedBytes: 1024, LimitBytes: 1 << 30,
		Watermark: "normal", Policy: "hybrid", HitRate7d: 0.5, CachedFiles: 3,
		PerSyncRoot: []SyncRootCacheStat{{SyncRootID: "sr-1", UsedBytes: 512, LimitBytes: 1 << 20, Files: 2}},
		TopTypes:    []TypeCacheStat{{Ext: ".bin", Bytes: 1024, Count: 1}},
		Largest:     []LargestCacheEntry{{Path: "/a.bin", Bytes: 1024, LastAccessAt: 1700000000000}},
	}, nil
}

func (s *m3qaCacheStub) UpdateSettings(_ context.Context, root string, limit int64,
	policy string, weights map[string]float64) (*CacheSettingsResult, error) {
	s.lastRoot, s.lastLimit, s.lastPolicy, s.lastWeights = root, limit, policy, weights
	if s.settingsErr != nil {
		return nil, s.settingsErr
	}
	// Root/Policy/Weights/UpdatedAt 全部填上：契约 200 只声明 {used,limit,evictPreview}，
	// 这几个内部诊断字段若被序列化出去（json tag 掉了 `-`）就是"多吐"，必须变红。
	return &CacheSettingsResult{
		Used: 4096, Limit: limit,
		EvictPreview: SettingsEvictPreview{Bytes: 2048, Entries: 2},
		Root:         root, Policy: policy,
		Weights:   map[string]float64{"w1": 0.5, "w2": 0.3, "w3": 0.2},
		UpdatedAt: 1700000000000,
	}, nil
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
	return &PinResult{Pinned: paths, Failed: s.pinFailed}, nil
}

func (s *m3qaCacheStub) Unpin(_ context.Context, path string) (int64, error) {
	s.unpinCalls++
	s.lastUnpin = path
	if s.unpinErr != nil {
		return 0, s.unpinErr
	}
	return s.unpinFreed, nil
}

// ---- FR-47 校验作业三条（M5）----

func (s *m3qaCacheStub) VerifyStart(_ context.Context, mode string) (*VerifyJobView, error) {
	s.lastVerifyMode = mode
	if s.verifyStartErr != nil {
		return nil, s.verifyStartErr
	}
	return &VerifyJobView{JobID: "vf-1700000000000-1"}, nil
}

func (s *m3qaCacheStub) VerifyProgress(_ context.Context, jobID string) (*VerifyProgressView, error) {
	s.lastJobID = jobID
	if s.verifyProgressErr != nil {
		return nil, s.verifyProgressErr
	}
	// 四个字段都给非零值：零值会让"字段在 wire 上丢了"看不出来。
	return &VerifyProgressView{Phase: "running", Checked: 42, Inconsistent: 3, EtaMs: 1200}, nil
}

func (s *m3qaCacheStub) VerifyCancel(_ context.Context, jobID string) (*VerifyCancelView, error) {
	s.lastJobID = jobID
	if s.verifyCancelErr != nil {
		return nil, s.verifyCancelErr
	}
	return &VerifyCancelView{JobID: jobID, Phase: "canceled", Checked: 7, Inconsistent: 2}, nil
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
	lastPatch  MountPatchReq
}

func newM3qaMountsStub() *m3qaMountsStub {
	return &m3qaMountsStub{rows: map[string]*model.Mount{}}
}

// m3qaSeedCacheUsed / m3qaSeedCacheLimit 是播种行里的"缓存占用/上限"取值。
// 特意用非 0 且互不相同的数字：0 是零值，会让"字段没被序列化"与"字段值是 0"
// 这两种完全不同的缺陷在断言里长得一样。
const (
	m3qaSeedCacheUsed  int64 = 777
	m3qaSeedCacheLimit int64 = 131072
	m3qaCreateCacheUse int64 = 4242
)

func (s *m3qaMountsStub) seed(id, letter string, st model.MountState) {
	s.rows[id] = &model.Mount{ID: id, AccountID: "acc1", CloudRelPath: "docs",
		DriveLetter: letter, Mode: model.MountModeRW, State: st,
		CacheUsed: m3qaSeedCacheUsed, CacheLimit: m3qaSeedCacheLimit,
		AutoMount: true, LastOnlineAt: 1700000000000, CreatedAt: 1, UpdatedAt: 2}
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
	// 照 api.MountCreateReq 的 *bool / *int64 原样回填：断言"省略 autoMount 得到 true"、
	// "省略 cacheLimit 得到 -1"必须落在**响应**上，而不是只看请求侧。
	autoMount := true
	if req.AutoMount != nil {
		autoMount = *req.AutoMount
	}
	cacheLimit := int64(-1)
	if req.CacheLimit != nil {
		cacheLimit = *req.CacheLimit
	}
	row := &model.Mount{ID: "m-new", AccountID: req.AccountID, CloudRelPath: req.CloudPath,
		DriveLetter: req.DriveLetter, Mode: model.MountModeRW, State: model.MountUnmounted,
		AutoMount: autoMount, CacheLimit: cacheLimit,
		CacheUsed: m3qaCreateCacheUse, LastOnlineAt: 1700000000000,
		CreatedAt: 1, UpdatedAt: 1}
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
	s.lastPatch = req
	if s.patchErr != nil {
		return nil, s.patchErr
	}
	row, ok := s.rows[id]
	if !ok {
		row = &model.Mount{ID: id}
		s.rows[id] = row
	}
	// "nil 即不改"：只有非 nil 才落值，正是要被 V5 断言的语义。
	if req.Mode != "" {
		row.Mode = model.MountMode(req.Mode)
	}
	if req.AutoMount != nil {
		row.AutoMount = *req.AutoMount
	}
	if req.CacheLimit != nil {
		row.CacheLimit = *req.CacheLimit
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

// m3ObjectFields 把一个 JSON 对象片段解成字段名 → 值。
func m3ObjectFields(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("不是 JSON 对象: %v（原始 %s）", err, string(raw))
	}
	return m
}

// m3IntField 取出整数字段并**同时**断言类型是 JSON number（不是字符串/null）。
// 为什么强调类型：`"777"`（字符串）和 `777`（数字）在 JS 客户端里行为不同
// （后者可参与算术、前者会拼接），契约写的是 integer/format:int64。
func m3IntField(t *testing.T, obj map[string]json.RawMessage, name string) int64 {
	t.Helper()
	raw, ok := obj[name]
	if !ok {
		t.Fatalf("缺字段 %q（实际字段 %v）", name, m3KeysOf(obj))
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("字段 %q 不是 JSON 整数: %v（原始 %s）", name, err, string(raw))
	}
	return v
}

// m3AssertKeysExactly 断言对象的字段集合**精确等于** want（多吐与少吐都算违约）。
func m3AssertKeysExactly(t *testing.T, raw json.RawMessage, want ...string) {
	t.Helper()
	got := m3ObjectFields(t, raw)
	if len(got) != len(want) {
		t.Fatalf("字段集合 = %v，期望恰好 %v", m3KeysOf(got), want)
	}
	for _, w := range want {
		if _, ok := got[w]; !ok {
			t.Fatalf("缺字段 %q（实际字段 %v）", w, m3KeysOf(got))
		}
	}
}

// m3AssertHasKeys 断言对象至少含这些字段（用于契约里"允许扩充"的子结构）。
func m3AssertHasKeys(t *testing.T, raw json.RawMessage, want ...string) {
	t.Helper()
	got := m3ObjectFields(t, raw)
	for _, w := range want {
		if _, ok := got[w]; !ok {
			t.Fatalf("子结构缺字段 %q（实际字段 %v，原始 %s）", w, m3KeysOf(got), string(raw))
		}
	}
}

// ---- V1 之 A：14 条端点的正常路径（状态码 + code + 关键形状） ----

// m3TableRow 是 V4「14 条逐条表」的一行（由测试自己产出，避免报告与代码脱节）。
type m3TableRow struct {
	n        int
	endpoint string
	status   int
	code     string
	want     string
	verdict  string
}

// TestQA_M3_V1_FourteenEndpointsHappyPath 逐条验证 14 条契约端点的正常路径。
// 为什么逐条：路由注册不等于端点可用；必须证明"状态码 + 数字 0 + 形状"三件事同时成立。
//
// 本用例同时产出 V4 的 14 行表（-v 时可见），表里的 状态码/code 都是**真实响应**回填的，
// 不是手抄 openapi。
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
		// 契约字段 expireAt；响应是 BatchResult + pinExpireAt（硬断言，不再登记为偏差）。
		{3, "POST /cache/pins", http.MethodPost, "/cache/pins",
			map[string]any{"paths": []string{"/a.txt"}, "expireAt": int64(1700000000000)},
			http.StatusOK, []string{"succeeded", "failed", "pinExpireAt"}, false},
		{4, "DELETE /cache/pins/{path}", http.MethodDelete, "/cache/pins/%2Fa.txt",
			nil, http.StatusOK, []string{"removed"}, false},
		{5, "POST /cache/release", http.MethodPost, "/cache/release",
			map[string]any{"paths": []string{"/a.txt"}}, http.StatusOK,
			[]string{"freedBytes"}, false},
		// 契约请求字段是 limitBytes（不是 limit）；响应是 {used,limit,evictPreview}。
		{6, "PATCH /cache/settings", http.MethodPatch, "/cache/settings",
			map[string]any{"limitBytes": int64(2 << 30), "policy": "lru"}, http.StatusOK,
			[]string{"used", "limit", "evictPreview"}, false},
		{7, "GET /cache/status", http.MethodGet, "/cache/status", nil, http.StatusOK,
			[]string{"root", "usedBytes", "limitBytes", "watermark", "policy", "hitRate7d",
				"perSyncRoot", "topTypes", "largest"}, false},
		{8, "GET /mounts", http.MethodGet, "/mounts", nil, http.StatusOK, nil, true},
		// 契约 required 只有 [cloudPath, driveLetter]：这里只给这两项，
		// cloudPath 用完整虚拟路径（账号可从第二段推导）。见 V1 裁决 A。
		{9, "POST /mounts", http.MethodPost, "/mounts",
			map[string]any{"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y"},
			http.StatusCreated,
			[]string{"id", "driveLetter", "state", "cacheUsed", "cacheLimit", "lastOnlineAt"}, false},
		{10, "GET /mounts/letters", http.MethodGet, "/mounts/letters", nil, http.StatusOK,
			[]string{"used", "available"}, false},
		{11, "PATCH /mounts/{id}", http.MethodPatch, "/mounts/m1",
			map[string]any{"mode": "ro"}, http.StatusOK,
			[]string{"id", "mode", "cacheUsed", "cacheLimit"}, false},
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
	table := make([]m3TableRow, 0, len(cases))
	for _, tc := range cases {
		tc := tc
		var (
			gotStatus int
			gotCode   string
			verdict   = "PASS"
		)
		ok := t.Run(tc.name, func(t *testing.T) {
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
				gotStatus, gotCode = rec.Code, string(env.Code)
				if rec.Code != tc.status || !env.isSuccessCode() {
					t.Fatalf("重放后 = %d/%s，期望 %d/0", rec.Code, string(env.Code), tc.status)
				}
				return
			}
			rec, env := h.do(tc.method, h.api+tc.path, tc.body)
			gotStatus, gotCode = rec.Code, string(env.Code)
			if rec.Code != tc.status {
				t.Fatalf("%s %s 状态码 = %d，期望 %d（code=%s msg=%s）",
					tc.method, tc.path, rec.Code, tc.status, env.errCode(), env.Message)
			}
			if !env.isSuccessCode() {
				t.Fatalf("%s %s 成功响应的 code 必须是数字 0，实际 %s",
					tc.method, tc.path, string(env.Code))
			}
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
		if !ok {
			verdict = "FAIL"
		}
		table = append(table, m3TableRow{
			n: tc.n, endpoint: tc.method + " " + tc.path, status: gotStatus, code: gotCode,
			want: itoa(tc.status) + "/0", verdict: verdict,
		})
	}
	// V4 表：端点 | 实际状态码 | 实际 envelope.code | 期望 | 判定
	t.Log("| # | 端点 | 状态码 | envelope.code | 期望 | 判定 |")
	t.Log("|---|------|--------|---------------|------|------|")
	for _, r := range table {
		t.Logf("| %d | %s | %d | %s | %s | %s |", r.n, r.endpoint, r.status, r.code, r.want, r.verdict)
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
//
// 45bffab 已删除那次多余的双解码，本用例因此从"已知偏差（skip）"升级为硬断言。
func TestQA_M3_V1_UnpinPercentLiteral(t *testing.T) {
	h := newM3qaHarness(t)
	h.wantOK(http.MethodDelete, h.api+"/cache/pins/100%25.txt", nil, http.StatusOK)
	if h.c.lastUnpin != "100%.txt" {
		t.Fatalf("后端收到 %q，期望 %q", h.c.lastUnpin, "100%.txt")
	}

	// 双解码的另一个可见后果：`a%2520b.txt` 若被解两次会变成 `a b.txt`（错路径）。
	h2 := newM3qaHarness(t)
	h2.wantOK(http.MethodDelete, h2.api+"/cache/pins/a%2520b.txt", nil, http.StatusOK)
	if h2.c.lastUnpin != "a%20b.txt" {
		t.Fatalf("后端收到 %q，期望 %q（只解一次）", h2.c.lastUnpin, "a%20b.txt")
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
		// 允许的状态字面量只有两个**成功**码：201（资源已创建）与 202（异步作业已受理）。
		//
		// 为什么 202 可以出现：它不是错误码、不出自 codeTable，而是契约直接声明的
		// 成功响应（POST /cache/verify → 202；handlers_files.go / handlers_transfers.go
		// 早已按同一口径写 202）。本断言要防的是"错误状态被手写"——4xx/5xx 一个都不许。
		for _, tok := range m3StatusTokens(s) {
			if tok != "http.StatusCreated" && tok != "http.StatusAccepted" {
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

// ---- V2：原 6 条"已知偏差"改为无条件硬断言 ----
//
// 上一轮这 6 条被 m3SkipKnownDeviation 包着（默认绿）。代码侧现已修复，跳过层已删除：
// 下面每一条都是硬断言，回归即红。

// TestQA_M3_V2_ContractShapeHardAssertions 锁定 wire 形状与 openapi 一致。
// 为什么逐条独立：这 6 条曾经各自"静默通过"（字段名错 → 被忽略 → 后端收到零值），
// 只有把"请求真正送达后端的值"和"响应真正吐出的字段"分别断言，才能挡住同类回归。
func TestQA_M3_V2_ContractShapeHardAssertions(t *testing.T) {
	t.Run("POST /cache/pins 请求字段 expireAt 必须生效", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.wantOK(http.MethodPost, h.api+"/cache/pins",
			map[string]any{"paths": []string{"/a.txt"}, "expireAt": int64(1700000000000)},
			http.StatusOK)
		if h.c.lastPinMs != 1700000000000 {
			t.Fatalf("后端收到 expireAtMs=%d，期望 1700000000000（契约字段 expireAt）", h.c.lastPinMs)
		}
	})

	t.Run("POST /cache/pins 省略 expireAt → 后端收到永久哨兵 -1、响应 pinExpireAt=0", func(t *testing.T) {
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodPost, h.api+"/cache/pins",
			map[string]any{"paths": []string{"/a.txt"}}, http.StatusOK)
		if h.c.lastPinMs != permanentPinExpireAtMs {
			t.Fatalf("后端收到 %d，期望永久哨兵 %d", h.c.lastPinMs, permanentPinExpireAtMs)
		}
		m := m3DataFields(t, env)
		if got := m3IntField(t, m, "pinExpireAt"); got != 0 {
			t.Fatalf("pinExpireAt = %d，契约要求「0 = 永久」", got)
		}
	})

	t.Run("POST /cache/pins 200 必须是 BatchResult + pinExpireAt", func(t *testing.T) {
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodPost, h.api+"/cache/pins",
			map[string]any{"paths": []string{"/a.txt"}, "expireAt": int64(1700000000000)},
			http.StatusOK)
		// 字段集合必须精确等于契约（多吐 pinned/freedBytes 这类旧形状同样是违约）。
		m3AssertKeysExactly(t, env.Data, "succeeded", "failed", "pinExpireAt")
		m := m3DataFields(t, env)
		var succeeded []string
		if err := json.Unmarshal(m["succeeded"], &succeeded); err != nil {
			t.Fatalf("succeeded 不是字符串数组: %v（原始 %s）", err, string(m["succeeded"]))
		}
		if len(succeeded) != 1 || succeeded[0] != "/a.txt" {
			t.Fatalf("succeeded = %v，期望 [/a.txt]", succeeded)
		}
		// 空集合必须是 [] 而不是 null（契约 BatchResult 的两个数组都不是可空）。
		if string(bytes.TrimSpace(m["failed"])) != "[]" {
			t.Fatalf("failed 空值必须是 []，实际 %s", string(m["failed"]))
		}
		if got := m3IntField(t, m, "pinExpireAt"); got != 1700000000000 {
			t.Fatalf("pinExpireAt = %d，期望回显请求的 1700000000000", got)
		}
	})

	t.Run("POST /cache/pins 失败项必须带 path+code+msg", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.c.pinErr = nil
		// 让后端回报一条钉住失败：契约 failed[] 的项是 {path,code,msg}，不是裸字符串。
		h.c.pinFailed = []string{"/bad.bin"}
		env := h.wantOK(http.MethodPost, h.api+"/cache/pins",
			map[string]any{"paths": []string{"/bad.bin"}}, http.StatusOK)
		m := m3DataFields(t, env)
		var failed []json.RawMessage
		if err := json.Unmarshal(m["failed"], &failed); err != nil {
			t.Fatalf("failed 不是对象数组（契约 BatchItemError）: %v（原始 %s）",
				err, string(m["failed"]))
		}
		if len(failed) != 1 {
			t.Fatalf("failed 条数 = %d，期望 1", len(failed))
		}
		// 项必须是 {path,code,msg} 对象，不能是裸字符串。
		m3AssertKeysExactly(t, failed[0], "path", "code", "msg")
		item := m3ObjectFields(t, failed[0])
		var path, code, msg string
		_ = json.Unmarshal(item["path"], &path)
		_ = json.Unmarshal(item["code"], &code)
		_ = json.Unmarshal(item["msg"], &msg)
		if path != "/bad.bin" {
			t.Fatalf("failed[0].path = %q，期望 /bad.bin", path)
		}
		if code == "" || msg == "" {
			t.Fatalf("failed[0] 的 code/msg 不得为空（code=%q msg=%q）", code, msg)
		}
	})

	t.Run("DELETE /cache/pins/{path} 200 必须是 {removed}", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.c.unpinFreed = 10 // 释放了字节 → 真的删掉了 1 条
		env := h.wantOK(http.MethodDelete, h.api+"/cache/pins/%2Fa.txt", nil, http.StatusOK)
		m3AssertKeysExactly(t, env.Data, "removed")
		if got := m3IntField(t, m3DataFields(t, env), "removed"); got != 1 {
			t.Fatalf("removed = %d，期望 1（释放了 10 字节）", got)
		}

		h2 := newM3qaHarness(t)
		h2.c.unpinFreed = 0 // 本来没缓存 → 没删掉任何东西
		env2 := h2.wantOK(http.MethodDelete, h2.api+"/cache/pins/%2Fa.txt", nil, http.StatusOK)
		if got := m3IntField(t, m3DataFields(t, env2), "removed"); got != 0 {
			t.Fatalf("removed = %d，期望 0（未释放字节）", got)
		}
	})

	t.Run("PATCH /cache/settings 请求字段 limitBytes 必须生效", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.wantOK(http.MethodPatch, h.api+"/cache/settings",
			map[string]any{"limitBytes": int64(2 << 30), "policy": "lru"}, http.StatusOK)
		if h.c.lastLimit != 2<<30 {
			t.Fatalf("后端收到 limit=%d，期望 2GiB（来自契约字段 limitBytes）", h.c.lastLimit)
		}
		if h.c.lastPolicy != "lru" {
			t.Fatalf("后端收到 policy=%q，期望 lru", h.c.lastPolicy)
		}
	})

	t.Run("PATCH /cache/settings 旧字段名 limit 仍可用（兼容别名，不是唯一入口）", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.wantOK(http.MethodPatch, h.api+"/cache/settings",
			map[string]any{"limit": int64(1 << 30)}, http.StatusOK)
		if h.c.lastLimit != 1<<30 {
			t.Fatalf("后端收到 limit=%d，期望 1GiB（旧字段名兼容）", h.c.lastLimit)
		}
		// 两个都给时契约字段优先（不能出现"看运气"的字段优先级）。
		h2 := newM3qaHarness(t)
		h2.wantOK(http.MethodPatch, h2.api+"/cache/settings",
			map[string]any{"limitBytes": int64(3 << 30), "limit": int64(1 << 30)},
			http.StatusOK)
		if h2.c.lastLimit != 3<<30 {
			t.Fatalf("两个字段同时给时后端收到 %d，期望 limitBytes 的 3GiB", h2.c.lastLimit)
		}
	})

	t.Run("PATCH /cache/settings 缺 limitBytes 且缺 limit → 400 PARAM_OUT_OF_RANGE", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.wantError(http.MethodPatch, h.api+"/cache/settings",
			map[string]any{"policy": "lru"}, http.StatusBadRequest, model.CodeParamOutOfRange)
	})

	t.Run("GET /cache/status 必须含 watermark/policy 且三个子结构字段名对齐", func(t *testing.T) {
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodGet, h.api+"/cache/status", nil, http.StatusOK)
		m := m3DataFields(t, env)
		var watermark, policy string
		if err := json.Unmarshal(m["watermark"], &watermark); err != nil {
			t.Fatalf("watermark 缺失或不是字符串: %v（data=%s）", err, string(env.Data))
		}
		switch watermark {
		case "normal", "near_full", "full":
		default:
			t.Fatalf("watermark = %q，契约 enum 只有 normal|near_full|full", watermark)
		}
		if err := json.Unmarshal(m["policy"], &policy); err != nil {
			t.Fatalf("policy 缺失或不是字符串: %v", err)
		}
		switch policy {
		case "lru", "lfu", "hybrid":
		default:
			t.Fatalf("policy = %q，契约 enum 只有 lru|lfu|hybrid", policy)
		}
		// 子结构字段名：perSyncRoot 项是 {syncRootId,usedBytes,limitBytes}，
		// 不是早期的 {bytes,files}；topTypes/largest 同理。
		var perRoot []json.RawMessage
		if err := json.Unmarshal(m["perSyncRoot"], &perRoot); err != nil || len(perRoot) == 0 {
			t.Fatalf("perSyncRoot 不是非空数组: err=%v raw=%s", err, string(m["perSyncRoot"]))
		}
		m3AssertHasKeys(t, perRoot[0], "syncRootId", "usedBytes", "limitBytes")
		var topTypes []json.RawMessage
		if err := json.Unmarshal(m["topTypes"], &topTypes); err != nil || len(topTypes) == 0 {
			t.Fatalf("topTypes 不是非空数组: err=%v raw=%s", err, string(m["topTypes"]))
		}
		m3AssertHasKeys(t, topTypes[0], "ext", "bytes", "count")
		var largest []json.RawMessage
		if err := json.Unmarshal(m["largest"], &largest); err != nil || len(largest) == 0 {
			t.Fatalf("largest 不是非空数组: err=%v raw=%s", err, string(m["largest"]))
		}
		m3AssertHasKeys(t, largest[0], "path", "bytes", "lastAccessAt")
		if got := m3IntField(t, m, "usedBytes"); got != 1024 {
			t.Fatalf("usedBytes = %d，期望透传 1024", got)
		}
	})

	t.Run("POST /mounts 最小请求（只 cloudPath+driveLetter）必须 201", func(t *testing.T) {
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodPost, h.api+"/mounts",
			map[string]any{"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y"},
			http.StatusCreated)
		// 账号由虚拟路径第二段推导、cloudPath 落库为账号内相对路径。
		if h.m.lastCreate.AccountID != "acc1" {
			t.Fatalf("后端收到 accountId=%q，期望由虚拟路径推导出 acc1", h.m.lastCreate.AccountID)
		}
		if h.m.lastCreate.CloudPath != "docs" {
			t.Fatalf("后端收到 cloudPath=%q，期望账号内相对路径 docs", h.m.lastCreate.CloudPath)
		}
		m := m3DataFields(t, env)
		var accountID, cloudPath string
		_ = json.Unmarshal(m["accountId"], &accountID)
		_ = json.Unmarshal(m["cloudPath"], &cloudPath)
		if accountID != "acc1" || cloudPath != "docs" {
			t.Fatalf("响应 accountId/cloudPath = %q/%q，期望 acc1/docs", accountID, cloudPath)
		}
	})

	t.Run("POST /mounts 显式 accountId 与虚拟路径一致时也 201", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.wantOK(http.MethodPost, h.api+"/mounts",
			map[string]any{"accountId": "acc1", "cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y"},
			http.StatusCreated)
	})

	t.Run("POST /mounts 无账号段的 cloudPath 且未给 accountId → 400（裁决 A 锁定）", func(t *testing.T) {
		h := newM3qaHarness(t)
		// `/docs` 只有一段，推不出账号。契约 required 只写 cloudPath+driveLetter 是
		// **契约侧疏漏**（实现是超集：显式 accountId 或虚拟路径二者其一即可）。
		// 这里把"400 是正确行为"锁住，避免有人为了迎合契约把空 accountId 放行到后端。
		h.wantError(http.MethodPost, h.api+"/mounts",
			map[string]any{"cloudPath": "/docs", "driveLetter": "Y"},
			http.StatusBadRequest, model.CodeParamInvalid)
		if h.m.createCall != 0 {
			t.Fatalf("参数非法却调用了 %d 次后端 Create（校验必须先于执行）", h.m.createCall)
		}
	})

	t.Run("POST /mounts accountId 与路径账号冲突 → 400（不静默覆盖）", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.wantError(http.MethodPost, h.api+"/mounts",
			map[string]any{"accountId": "acc2", "cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y"},
			http.StatusBadRequest, model.CodeParamInvalid)
	})
}

// TestQA_M3_V2_MountCacheFields 对 `Mount` 的两个新字段做**字段级**硬断言。
// 为什么不能只断言"字段存在"：`cacheUsed` 是派生量、`cacheLimit` 有 -1 缺省语义，
// 存在但取错值（0 / 0 而不是 0 / -1）会让 UI 显示"占用 0 字节、上限 0"——
// 这比缺字段更难被发现。故下面同时断言 JSON 类型（number，不是字符串/null）与取值。
func TestQA_M3_V2_MountCacheFields(t *testing.T) {
	t.Run("GET /mounts 每行都必须带 cacheUsed/cacheLimit/lastOnlineAt 且取值正确", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.m.seed("m1", "Y", model.MountUnmounted)
		env := h.wantOK(http.MethodGet, h.api+"/mounts", nil, http.StatusOK)
		var rows []json.RawMessage
		if err := json.Unmarshal(env.Data, &rows); err != nil {
			t.Fatalf("data 不是数组: %v", err)
		}
		if len(rows) != 1 {
			t.Fatalf("行数 = %d，期望 1", len(rows))
		}
		m := m3ObjectFields(t, rows[0])
		if got := m3IntField(t, m, "cacheUsed"); got != m3qaSeedCacheUsed {
			t.Fatalf("cacheUsed = %d，期望 %d（该挂载盘的缓冲占用）", got, m3qaSeedCacheUsed)
		}
		if got := m3IntField(t, m, "cacheLimit"); got != m3qaSeedCacheLimit {
			t.Fatalf("cacheLimit = %d，期望 %d", got, m3qaSeedCacheLimit)
		}
		if got := m3IntField(t, m, "lastOnlineAt"); got != 1700000000000 {
			t.Fatalf("lastOnlineAt = %d，期望 1700000000000（Unix 毫秒）", got)
		}
	})

	t.Run("POST /mounts 201 必须带 cacheUsed 且省略 cacheLimit → -1", func(t *testing.T) {
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodPost, h.api+"/mounts",
			map[string]any{"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y"},
			http.StatusCreated)
		m := m3DataFields(t, env)
		if got := m3IntField(t, m, "cacheUsed"); got != m3qaCreateCacheUse {
			t.Fatalf("cacheUsed = %d，期望 %d", got, m3qaCreateCacheUse)
		}
		// 契约 default: -1 = 跟随全局上限；0 会读成"一个字节都缓存不了"。
		if got := m3IntField(t, m, "cacheLimit"); got != -1 {
			t.Fatalf("省略 cacheLimit 时响应 cacheLimit = %d，契约 default 是 -1（跟随全局）", got)
		}
		if h.m.lastCreate.CacheLimit == nil || *h.m.lastCreate.CacheLimit != -1 {
			t.Fatalf("后端收到的 cacheLimit 指针 = %v，期望指向 -1（handler 必须归一）",
				h.m.lastCreate.CacheLimit)
		}
	})

	t.Run("POST /mounts 显式 cacheLimit 必须原样落地（不被缺省覆盖）", func(t *testing.T) {
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodPost, h.api+"/mounts",
			map[string]any{"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y",
				"cacheLimit": int64(1024)},
			http.StatusCreated)
		if got := m3IntField(t, m3DataFields(t, env), "cacheLimit"); got != 1024 {
			t.Fatalf("cacheLimit = %d，期望显式值 1024", got)
		}
	})

	t.Run("PATCH /mounts/{id} 200 必须带 cacheUsed 且不含 cacheLimit 时原值不变", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.m.seed("m1", "Y", model.MountUnmounted)
		env := h.wantOK(http.MethodPatch, h.api+"/mounts/m1",
			map[string]any{"mode": "ro"}, http.StatusOK)
		m := m3DataFields(t, env)
		if got := m3IntField(t, m, "cacheUsed"); got != m3qaSeedCacheUsed {
			t.Fatalf("cacheUsed = %d，期望 %d", got, m3qaSeedCacheUsed)
		}
		if got := m3IntField(t, m, "cacheLimit"); got != m3qaSeedCacheLimit {
			t.Fatalf("未提供 cacheLimit 的 PATCH 把上限改成了 %d，期望保持 %d",
				got, m3qaSeedCacheLimit)
		}
		// 请求侧同样必须是 nil（nil = 不改），否则"不改"语义在传到后端时就丢了。
		if h.m.lastPatch.CacheLimit != nil {
			t.Fatalf("PATCH 未提供 cacheLimit，后端却收到 %d", *h.m.lastPatch.CacheLimit)
		}
	})
}

// TestQA_M3_V5_Settings200ShapeExact 锁定 PATCH /cache/settings 的 200 形状。
// 为什么"多吐也算违约"：契约未声明的字段一旦被客户端缓存进模型，回写其它端点时
// 就会带上不该有的字段；而且 root/policy/weights 属内部诊断信息，泄露到 wire 上
// 会让"以后改内部结构"变成对外不兼容变更。
func TestQA_M3_V5_Settings200ShapeExact(t *testing.T) {
	h := newM3qaHarness(t)
	env := h.wantOK(http.MethodPatch, h.api+"/cache/settings",
		map[string]any{"root": `C:\cache`, "limitBytes": int64(2 << 30),
			"policy": "hybrid", "weights": map[string]float64{"w1": 0.5}},
		http.StatusOK)

	m3AssertKeysExactly(t, env.Data, "used", "limit", "evictPreview")
	m := m3DataFields(t, env)
	for _, forbidden := range []string{"root", "policy", "weights", "updatedAt"} {
		if _, ok := m[forbidden]; ok {
			t.Fatalf("200 响应多吐了契约未声明的字段 %q（实际字段 %v）", forbidden, m3KeysOf(m))
		}
	}
	if got := m3IntField(t, m, "used"); got != 4096 {
		t.Fatalf("used = %d，期望透传 4096", got)
	}
	if got := m3IntField(t, m, "limit"); got != 2<<30 {
		t.Fatalf("limit = %d，期望 2GiB", got)
	}
	m3AssertKeysExactly(t, m["evictPreview"], "bytes", "entries")
	preview := m3ObjectFields(t, m["evictPreview"])
	if got := m3IntField(t, preview, "bytes"); got != 2048 {
		t.Fatalf("evictPreview.bytes = %d，期望 2048", got)
	}
	if got := m3IntField(t, preview, "entries"); got != 2 {
		t.Fatalf("evictPreview.entries = %d，期望 2", got)
	}
	// 请求侧：root/policy/weights 必须真的送到后端（不是被 handler 丢掉）。
	if h.c.lastRoot != `C:\cache` || h.c.lastPolicy != "hybrid" {
		t.Fatalf("后端收到 root/policy = %q/%q，期望 C:\\cache/hybrid",
			h.c.lastRoot, h.c.lastPolicy)
	}
	if h.c.lastWeights["w1"] != 0.5 {
		t.Fatalf("后端收到 weights = %v，期望含 w1=0.5", h.c.lastWeights)
	}
}

// TestQA_M3_V5_MountDefaultsAndNilSemantics 覆盖三个"默认值 / nil 即不改"回归点。
// 为什么必须验：`*bool` / `*int64` 改造后，一旦有人把 nil 当零值处理，
// "省略 autoMount"就变成 false、"省略 cacheLimit"就变成 0——两者都与契约相反，
// 且不会有任何错误码提示，只能靠断言抓。
func TestQA_M3_V5_MountDefaultsAndNilSemantics(t *testing.T) {
	newPost := func(t *testing.T, body map[string]any) (*m3qaHarness, m3qaEnvelope) {
		t.Helper()
		h := newM3qaHarness(t)
		env := h.wantOK(http.MethodPost, h.api+"/mounts", body, http.StatusCreated)
		return h, env
	}
	boolField := func(t *testing.T, env m3qaEnvelope) bool {
		t.Helper()
		m := m3DataFields(t, env)
		raw, ok := m["autoMount"]
		if !ok {
			t.Fatalf("响应缺 autoMount（实际字段 %v）", m3KeysOf(m))
		}
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("autoMount 不是布尔值: %v（原始 %s）", err, string(raw))
		}
		return v
	}

	t.Run("autoMount 省略 → true", func(t *testing.T) {
		h, env := newPost(t, map[string]any{
			"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y"})
		if !boolField(t, env) {
			t.Fatal("省略 autoMount 的响应 autoMount=false，契约 default 是 true")
		}
		if h.m.lastCreate.AutoMount == nil || !*h.m.lastCreate.AutoMount {
			t.Fatalf("后端收到的 autoMount = %v，期望指向 true", h.m.lastCreate.AutoMount)
		}
	})

	t.Run("autoMount 显式 false → false（不被缺省改写）", func(t *testing.T) {
		h, env := newPost(t, map[string]any{
			"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y", "autoMount": false})
		if boolField(t, env) {
			t.Fatal("显式 autoMount=false 被改写成 true")
		}
		if h.m.lastCreate.AutoMount == nil || *h.m.lastCreate.AutoMount {
			t.Fatalf("后端收到的 autoMount = %v，期望指向 false", h.m.lastCreate.AutoMount)
		}
	})

	t.Run("cacheLimit 省略 → -1（跟随全局），显式 0 原样保留", func(t *testing.T) {
		h, env := newPost(t, map[string]any{
			"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y"})
		if got := m3IntField(t, m3DataFields(t, env), "cacheLimit"); got != -1 {
			t.Fatalf("省略 cacheLimit → 响应 %d，契约 default 是 -1", got)
		}
		if h.m.lastCreate.CacheLimit == nil || *h.m.lastCreate.CacheLimit != -1 {
			t.Fatalf("后端收到 %v，期望指向 -1", h.m.lastCreate.CacheLimit)
		}

		h2, env2 := newPost(t, map[string]any{
			"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y", "cacheLimit": int64(0)})
		if got := m3IntField(t, m3DataFields(t, env2), "cacheLimit"); got != 0 {
			t.Fatalf("显式 cacheLimit=0 → 响应 %d，显式值应原样保留（不被 -1 覆盖）", got)
		}
		if h2.m.lastCreate.CacheLimit == nil || *h2.m.lastCreate.CacheLimit != 0 {
			t.Fatalf("后端收到 %v，期望指向 0", h2.m.lastCreate.CacheLimit)
		}
	})

	t.Run("PATCH 不传时 autoMount/cacheLimit/volumeLabel/fallbackLetters 都不被改写", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.m.seed("m1", "Y", model.MountUnmounted)
		h.wantOK(http.MethodPatch, h.api+"/mounts/m1", map[string]any{}, http.StatusOK)
		p := h.m.lastPatch
		if p.AutoMount != nil {
			t.Fatalf("PATCH 未传 autoMount，后端却收到 %v", *p.AutoMount)
		}
		if p.CacheLimit != nil {
			t.Fatalf("PATCH 未传 cacheLimit，后端却收到 %d", *p.CacheLimit)
		}
		if p.VolumeLabel != nil {
			t.Fatalf("PATCH 未传 volumeLabel，后端却收到 %q", *p.VolumeLabel)
		}
		if p.FallbackLetters != nil {
			t.Fatalf("PATCH 未传 fallbackLetters，后端却收到 %v", *p.FallbackLetters)
		}
		// 行本身（含 cacheLimit / autoMount）必须保持播种值。
		row := h.m.rows["m1"]
		if row.CacheLimit != m3qaSeedCacheLimit || !row.AutoMount {
			t.Fatalf("空 PATCH 改动了行：cacheLimit=%d autoMount=%v", row.CacheLimit, row.AutoMount)
		}
	})

	t.Run("PATCH 传 fallbackLetters 数组 → 后端收到数组（契约是 array）", func(t *testing.T) {
		h := newM3qaHarness(t)
		h.m.seed("m1", "Y", model.MountUnmounted)
		h.wantOK(http.MethodPatch, h.api+"/mounts/m1",
			map[string]any{"fallbackLetters": []string{"Y", "Z"}}, http.StatusOK)
		got := h.m.lastPatch.FallbackLetters
		if got == nil {
			t.Fatal("PATCH 提供了 fallbackLetters，后端收到 nil（未透传）")
		}
		if len(*got) != 2 || (*got)[0] != "Y" || (*got)[1] != "Z" {
			t.Fatalf("后端收到 fallbackLetters = %v，期望 [Y Z]", *got)
		}
		// 显式空数组 = 清空，必须与"未提供"（nil）区分开。
		h2 := newM3qaHarness(t)
		h2.m.seed("m1", "Y", model.MountUnmounted)
		h2.wantOK(http.MethodPatch, h2.api+"/mounts/m1",
			map[string]any{"fallbackLetters": []string{}}, http.StatusOK)
		if h2.m.lastPatch.FallbackLetters == nil {
			t.Fatal("显式空数组被当成「未提供」：清空回退链的意图丢失")
		}
	})

	t.Run("POST 传 fallbackLetters 数组 → 后端收到数组（不是逗号串）", func(t *testing.T) {
		h, _ := newPost(t, map[string]any{
			"cloudPath": "/aliyun/acc1/docs", "driveLetter": "Y",
			"fallbackLetters": []string{"Y", "Z"}})
		got := h.m.lastCreate.FallbackLetters
		if len(got) != 2 || got[0] != "Y" || got[1] != "Z" {
			t.Fatalf("后端收到 fallbackLetters = %v，期望 [Y Z]（契约是 array）", got)
		}
	})
}
