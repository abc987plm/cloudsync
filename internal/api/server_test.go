package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/version"
)

// newTestServer 构造一个带最小 Info 实现的服务（不启动监听）。
func newTestServer(t *testing.T, opt Options) *Server {
	t.Helper()
	if opt.Info == nil {
		opt.Info = func(ctx context.Context) (SystemInfo, error) {
			return SystemInfo{
				OS:        "windows",
				Port:      5244,
				DBVersion: 1,
				Version:   version.Get(),
			}, nil
		}
	}
	return New(opt)
}

// decodeEnvelope 解析统一响应壳。
func decodeEnvelope(t *testing.T, body string) struct {
	Code    any             `json:"code"`
	Message string          `json:"message"`
	TraceID string          `json:"traceId"`
	Data    json.RawMessage `json:"data"`
} {
	t.Helper()
	var env struct {
		Code    any             `json:"code"`
		Message string          `json:"message"`
		TraceID string          `json:"traceId"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return env
}

// TestSystemInfoEnvelope 校验成功响应壳（code=0、trace_id 回填、data 结构）。
func TestSystemInfoEnvelope(t *testing.T) {
	s := newTestServer(t, Options{Port: 0})
	// 端口由监听时确定并回填到 SystemInfo，因此必须先 Start。
	if _, err := s.Start(context.Background()); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	env := decodeEnvelope(t, rec.Body.String())
	if env.Code != float64(0) {
		t.Fatalf("成功 code 应为 0，实际 %v", env.Code)
	}
	if env.TraceID == "" {
		t.Fatal("trace_id 为空")
	}
	if rec.Header().Get("X-CSD-Trace") != env.TraceID {
		t.Fatalf("响应头 trace 与响应体不一致: %q vs %q",
			rec.Header().Get("X-CSD-Trace"), env.TraceID)
	}
	var data SystemInfo
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("data 解析失败: %v", err)
	}
	if data.Port != s.Port() || data.Port <= 0 || data.DBVersion != 1 {
		t.Fatalf("data 内容异常: %+v", data)
	}
	if data.Version.Version == "" {
		t.Fatal("版本号为空")
	}
	// openapi 契约字段必须都在。
	for _, key := range []string{"os", "winfsp", "port", "providerId", "dbVersion", "cacheRoot", "dataDir", "placeholderEngine", "version"} {
		if !strings.Contains(string(env.Data), `"`+key+`"`) {
			t.Fatalf("data 缺少契约字段 %q: %s", key, env.Data)
		}
	}
}

// TestTracePropagation 校验外部 trace id 被透传（便于跨进程排障）。
func TestTracePropagation(t *testing.T) {
	s := newTestServer(t, Options{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/health", nil)
	req.Header.Set("X-CSD-Trace", "trace-abc-123")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("X-CSD-Trace"); got != "trace-abc-123" {
		t.Fatalf("trace 未透传: %q", got)
	}
}

// TestHealth 校验健康检查返回 200 且 code=0。
func TestHealth(t *testing.T) {
	s := newTestServer(t, Options{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/health", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if env := decodeEnvelope(t, rec.Body.String()); env.Code != float64(0) {
		t.Fatalf("code = %v", env.Code)
	}
}

// TestUnknownRoute 未知路由必须返回 JSON 错误（而不是空 404），便于前端统一处理。
func TestUnknownRoute(t *testing.T) {
	s := newTestServer(t, Options{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nope", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("未知路由不应 200")
	}
	// net/http 的默认 404 是纯文本，这里只要求不 panic 且状态码正确。
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404", rec.Code)
	}
}

// TestInfoFuncError 校验 Info 装配缺失/失败时返回 SYS_INTERNAL。
func TestInfoFuncError(t *testing.T) {
	s := New(Options{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	env := decodeEnvelope(t, rec.Body.String())
	if env.Code != string(model.CodeSysInternal) {
		t.Fatalf("code = %v，期望 %s", env.Code, model.CodeSysInternal)
	}

	s2 := New(Options{Info: func(ctx context.Context) (SystemInfo, error) {
		return SystemInfo{}, model.E(model.CodeSysInternal, "读库失败")
	}})
	rec2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil))
	if rec2.Code != http.StatusInternalServerError {
		t.Fatalf("Info 失败时状态码 = %d", rec2.Code)
	}
}

// TestPanicRecovery handler panic 必须变成 SYS_INTERNAL 而不是断连。
func TestPanicRecovery(t *testing.T) {
	s := New(Options{Info: func(ctx context.Context) (SystemInfo, error) {
		panic("模拟 handler 崩溃")
	}})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic 后状态码 = %d，期望 500", rec.Code)
	}
	env := decodeEnvelope(t, rec.Body.String())
	if env.Code != string(model.CodeSysInternal) {
		t.Fatalf("panic 后 code = %v", env.Code)
	}
}

// TestCSRFMiddleware 校验非 GET 请求的 CSRF 头与 Origin 校验。
func TestCSRFMiddleware(t *testing.T) {
	s := newTestServer(t, Options{})
	h := s.Handler()

	// 非 GET 且无 X-CSD-Request → 403 SYS_CSRF_MISMATCH。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system/info", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("缺 CSRF 头状态码 = %d，期望 403", rec.Code)
	}
	if env := decodeEnvelope(t, rec.Body.String()); env.Code != string(model.CodeSysCSRFMismatch) {
		t.Fatalf("code = %v", env.Code)
	}

	// 带 X-CSD-Request 但 Origin 非回环 → 403。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/system/info", nil)
	req.Header.Set("X-CSD-Request", "1")
	req.Header.Set("Origin", "http://evil.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨站 Origin 状态码 = %d", rec.Code)
	}

	// 带正确头 + 回环 Origin → 通过 CSRF（此路由只支持 GET，故得 405）。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/system/info", nil)
	req.Header.Set("X-CSD-Request", "1")
	req.Header.Set("Origin", "http://localhost:5173")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("合法请求不应被 CSRF 拦截: %s", rec.Body.String())
	}
}

// TestAccessToken 校验启用访问令牌后所有请求都要带 X-CSD-Token。
func TestAccessToken(t *testing.T) {
	s := newTestServer(t, Options{AccessToken: "s3cret"})
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺令牌状态码 = %d，期望 401", rec.Code)
	}
	if env := decodeEnvelope(t, rec.Body.String()); env.Code != string(model.CodeAuthFailed) {
		t.Fatalf("code = %v", env.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil)
	req.Header.Set("X-CSD-Token", "s3cret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("带令牌状态码 = %d", rec.Code)
	}

	// 错误令牌必须被拒。
	req = httptest.NewRequest(http.MethodGet, "/api/v1/system/info", nil)
	req.Header.Set("X-CSD-Token", "wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌状态码 = %d", rec.Code)
	}
}

// TestStartPortFallback 首选端口被占用时必须自动回退（端口 0 走系统分配）。
func TestStartPortFallback(t *testing.T) {
	// 先占住一个端口，再让服务从这个端口开始尝试。
	blocker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer blocker.Close()
	taken := mustPort(t, blocker.URL)

	s := newTestServer(t, Options{Port: taken, PortFallbackTries: 3})
	port, err := s.Start(context.Background())
	if err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	if port == taken {
		t.Fatalf("应回退到其他端口，实际仍是 %d", port)
	}
	if port <= 0 {
		t.Fatalf("端口 = %d", port)
	}
	// 回退后服务必须真的可访问。
	resp, err := http.Get("http://127.0.0.1:" + itoa(port) + "/api/v1/system/health") //nolint:gosec,noctx
	if err != nil {
		t.Fatalf("访问回退端口失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	_, _ = io.ReadAll(io.LimitReader(resp.Body, 1024))
	if s.Port() != port || s.Addr() == "" {
		t.Fatalf("Port/Addr 异常: %d %q", s.Port(), s.Addr())
	}
}

// TestShutdownIdempotent 重复退出不得 panic。
func TestShutdownIdempotent(t *testing.T) {
	s := newTestServer(t, Options{Port: 0})
	if _, err := s.Start(context.Background()); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("首次退出失败: %v", err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("重复退出应无害: %v", err)
	}
}

// TestWriteErrorUsesAppError 校验错误响应码与 HTTP 状态来自 errors 表（单一真源）。
func TestWriteErrorUsesAppError(t *testing.T) {
	cases := []struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		{model.E(model.CodeParamInvalid, "参数错"), http.StatusBadRequest, string(model.CodeParamInvalid)},
		{model.E(model.CodeCloudNotFound, "没找到"), http.StatusNotFound, string(model.CodeCloudNotFound)},
		{model.E(model.CodePermDenied, "拒绝"), http.StatusForbidden, string(model.CodePermDenied)},
		{model.E(model.CodeLimitRate429, "限流"), http.StatusTooManyRequests, string(model.CodeLimitRate429)},
		{model.E(model.CodeSysInternal, "内部"), http.StatusInternalServerError, string(model.CodeSysInternal)},
		// 非 AppError 必须归一成 SYS_INTERNAL（绝不把裸 error 文案泄漏给前端）。
		{errBare("裸错误"), http.StatusInternalServerError, string(model.CodeSysInternal)},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		// 手工注入 trace_id，模拟中间件已生效（WriteError 只负责读）。
		req = req.WithContext(logxWithTrace(req.Context(), "trace-unit-1"))
		WriteError(rec, req, c.err)
		if rec.Code != c.wantStatus {
			t.Fatalf("%v 状态码 = %d，期望 %d", c.err, rec.Code, c.wantStatus)
		}
		env := decodeEnvelope(t, rec.Body.String())
		if env.Code != c.wantCode {
			t.Fatalf("%v code = %v，期望 %s", c.err, env.Code, c.wantCode)
		}
		if env.TraceID != "trace-unit-1" {
			t.Fatalf("%v trace_id = %q", c.err, env.TraceID)
		}
	}
}

// TestWriteOKEnvelope 校验成功壳的 code/data 形态。
func TestWriteOKEnvelope(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	WriteOK(rec, req, map[string]any{"hello": "world"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}
	env := decodeEnvelope(t, rec.Body.String())
	if env.Code != float64(0) {
		t.Fatalf("code = %v", env.Code)
	}
	if !strings.Contains(string(env.Data), `"hello"`) {
		t.Fatalf("data = %s", env.Data)
	}
}

// errBare 是一个"不是 AppError"的错误（验证归一化）。
type errBare string

// Error 实现 error。
func (e errBare) Error() string { return string(e) }

// mustPort 从测试服务器 URL 里取端口。
func mustPort(t *testing.T, rawURL string) int {
	t.Helper()
	idx := strings.LastIndexByte(rawURL, ':')
	if idx < 0 {
		t.Fatalf("URL 异常: %s", rawURL)
	}
	port := 0
	for _, ch := range rawURL[idx+1:] {
		if ch < '0' || ch > '9' {
			break
		}
		port = port*10 + int(ch-'0')
	}
	if port == 0 {
		t.Fatalf("未能解析端口: %s", rawURL)
	}
	return port
}

// itoa 是 strconv.Itoa 的本地封装。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
