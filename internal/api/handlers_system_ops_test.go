// handlers_system_ops_test.go：B 组 B1–B3 运行态运维三端点的 API 级验收。
//
// B1 PATCH /system/log-level   —— 用**真实** *logx.Logger，确保 30 分钟自动
// 回落这条 FR-85 语义真的被接通（fake 只能证明 handler 会调用，不能证明接线对）。
// B2 GET   /system/metrics     —— 断言的重点是"**没有**假数字"：不出现
// drives/perRoot/latency 这些没有数据源的段。
// B3 POST  /system/diagnostics —— 走真实落盘 + 真实脱敏器，并注入磁盘满断言 507。
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
)

// ---- B1 日志级别 ----

// fakeLogLevel 记录调用并回放预设结果（用于"handler 真的调了接口"这类断言）。
type fakeLogLevel struct {
	mu       sync.Mutex
	level    string
	revertAt time.Time
	calls    []string
}

func (f *fakeLogLevel) SetLevel(level string) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, level)
	f.level = level
	return f.revertAt, nil
}

func (f *fakeLogLevel) CurrentLevel() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.level
}

// TestLogLevelEndpoint 覆盖：未装配 → 501 / DEBUG 带 30 分钟回落 /
// INFO 不回退 / 非法级别与空值 → 400 / 真实 Logger 的级别确实被改。
func TestLogLevelEndpoint(t *testing.T) {
	// ① 未注入 LogLevel → 501 SYS_NOT_BUILT（"端点挂着但本构建没装配"）。
	bare := &apiHarness{t: t, h: New(Options{}).Handler()}
	path := "/api/v1/system/log-level"
	rec := bare.do(http.MethodPatch, path, map[string]any{"level": "debug"})
	trace(t, rec, http.MethodPatch, path)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("未装配 LogLevel 应 501，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if code := bare.dataCode(rec); code != string(model.CodeSysNotBuilt) {
		t.Fatalf("错误码 = %s，期望 SYS_NOT_BUILT", code)
	}

	// ② 真实 logx.Logger：DEBUG → 有 revertAt，且级别真的变成 DEBUG。
	lg, err := logx.New(logx.Options{Dir: t.TempDir(), Level: "info"})
	if err != nil {
		t.Fatalf("构造日志器失败: %v", err)
	}
	t.Cleanup(func() { _ = lg.Close() })
	h := &apiHarness{t: t, h: New(Options{LogLevel: lg}).Handler()}

	before := time.Now()
	rec = h.do(http.MethodPatch, path, map[string]any{"level": "debug"})
	trace(t, rec, http.MethodPatch, path)
	data := h.mustStatus(rec, http.StatusOK)
	var lv struct {
		Level             string `json:"level"`
		RevertAt          int64  `json:"revertAt"`
		AutoRevertMinutes int64  `json:"autoRevertMinutes"`
	}
	if err := json.Unmarshal(data, &lv); err != nil {
		t.Fatalf("响应解析失败: %v\n%s", err, data)
	}
	if lv.Level != "DEBUG" {
		t.Fatalf("level 归一化失败: %q", lv.Level)
	}
	if lv.RevertAt == 0 {
		t.Fatal("DEBUG 必须带 revertAt（否则用户看不到'30 分钟后自动回落'）")
	}
	if lv.AutoRevertMinutes != 30 {
		t.Fatalf("autoRevertMinutes = %d，期望 30（FR-85 的自动回落窗口）", lv.AutoRevertMinutes)
	}
	// revertAt 必须落在"现在 + 30 分钟"附近（真接线，不是常量）。
	wantRevert := before.Add(30 * time.Minute)
	if d := time.UnixMilli(lv.RevertAt).Sub(wantRevert); d < -time.Minute || d > time.Minute {
		t.Fatalf("revertAt 偏离 30 分钟窗口: %v", d)
	}
	if got := lg.CurrentLevel(); got != "DEBUG" {
		t.Fatalf("真实日志器级别 = %s，期望 DEBUG（接口接线断了）", got)
	}
	if lg.RevertAt().IsZero() {
		t.Fatal("真实日志器未设置自动回退时刻（FR-85 未接线）")
	}

	// ③ 切回 INFO → revertAt=0（不会自动回退），级别立刻生效。
	rec = h.do(http.MethodPatch, path, map[string]any{"level": "info"})
	trace(t, rec, http.MethodPatch, path)
	data = h.mustStatus(rec, http.StatusOK)
	if err := json.Unmarshal(data, &lv); err != nil {
		t.Fatalf("响应解析失败: %v\n%s", err, data)
	}
	if lv.RevertAt != 0 || lv.AutoRevertMinutes != 0 {
		t.Fatalf("INFO 不应带自动回退: %+v", lv)
	}
	if got := lg.CurrentLevel(); got != "INFO" {
		t.Fatalf("切回后级别 = %s，期望 INFO", got)
	}

	// ④ 非法级别（TRACE 不在契约枚举里）→ 400，且不影响当前级别。
	rec = h.do(http.MethodPatch, path, map[string]any{"level": "trace"})
	trace(t, rec, http.MethodPatch, path)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法级别应 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if code := h.dataCode(rec); code != string(model.CodeParamInvalid) {
		t.Fatalf("错误码 = %s，期望 PARAM_INVALID", code)
	}
	if got := lg.CurrentLevel(); got != "INFO" {
		t.Fatalf("非法请求不该改动级别，实际 %s", got)
	}

	// ⑤ 空体 → 400（decodeJSON 的既有口径）。
	rec = h.do(http.MethodPatch, path, nil)
	trace(t, rec, http.MethodPatch, path)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空请求体应 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// ---- B2 指标 ----

// fakeCacheMetrics 是注入用的缓存快照。
type fakeCacheMetrics struct{ snap CacheMetricsSnapshot }

func (f fakeCacheMetrics) CacheSnapshot() CacheMetricsSnapshot { return f.snap }

// TestMetricsEndpoint 覆盖：真实段都在 / 没有数据源的段**不出现** /
// 注入缓存后才有 cache 段且命中率自算。
func TestMetricsEndpoint(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	path := "/api/v1/system/metrics"
	rec := h.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	data := h.mustStatus(rec, http.StatusOK)

	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("指标响应解析失败: %v\n%s", err, data)
	}
	for _, want := range []string{"runtime", "transfer", "errors"} {
		if _, ok := m[want]; !ok {
			t.Fatalf("缺少真实存在的段 %q: %s", want, data)
		}
	}
	// 没有数据源的段必须缺席（缺席 = 前端不渲染；给 0 会被渲染成"延迟 0ms"）。
	for _, fake := range []string{"drives", "perRoot", "perRootViews", "latency", "hitRateHistory"} {
		if _, ok := m[fake]; ok {
			t.Fatalf("不该出现没有数据源的段 %q: %s", fake, data)
		}
	}
	// cache 段在生产装配下也不该出现（cache.Manager 尚未接入 app）。
	if _, ok := m["cache"]; ok {
		t.Fatalf("未注入 CacheMetrics 时不应出现 cache 段: %s", data)
	}

	// runtime 里的数字必须来自 runtime 包（非零/非负即可）。
	var rt struct {
		Goroutines int    `json:"goroutines"`
		GoVersion  string `json:"goVersion"`
	}
	if err := json.Unmarshal(m["runtime"], &rt); err != nil {
		t.Fatalf("runtime 段解析失败: %v", err)
	}
	if rt.Goroutines <= 0 || rt.GoVersion == "" {
		t.Fatalf("runtime 段异常: %+v", rt)
	}

	// 注入缓存后：出现 cache 段，且 hitRate = hits/(hits+misses)。
	withCache := &apiHarness{t: t, h: New(Options{
		Services: h.svc,
		CacheMetrics: fakeCacheMetrics{snap: CacheMetricsSnapshot{
			UsedBytes: 1024, LimitBytes: 4096, Hits: 3, Misses: 1, Evictions: 2,
		}},
	}).Handler()}
	rec = withCache.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	data = withCache.mustStatus(rec, http.StatusOK)
	var cm struct {
		Cache struct {
			Hits     int64   `json:"hits"`
			Misses   int64   `json:"misses"`
			HitRate  float64 `json:"hitRate"`
			UsedByte int64   `json:"usedBytes"`
		} `json:"cache"`
	}
	if err := json.Unmarshal(data, &cm); err != nil {
		t.Fatalf("cache 段解析失败: %v\n%s", err, data)
	}
	if cm.Cache.Hits != 3 || cm.Cache.Misses != 1 || cm.Cache.HitRate != 0.75 {
		t.Fatalf("cache 段数值错误: %+v", cm.Cache)
	}

	// 服务层完全未装配时，指标端点仍可用（只剩 runtime 段）——不能 500。
	solo := &apiHarness{t: t, h: New(Options{}).Handler()}
	rec = solo.do(http.MethodGet, path, nil)
	trace(t, rec, http.MethodGet, path)
	data = solo.mustStatus(rec, http.StatusOK)
	if !strings.Contains(string(data), `"runtime"`) {
		t.Fatalf("无服务层时也应给出 runtime 段: %s", data)
	}
	if strings.Contains(string(data), `"transfer"`) {
		t.Fatalf("无服务层时不应出现 transfer 段（假数字）: %s", data)
	}
}

// ---- B3 诊断包 ----

// TestDiagnosticsEndpoint 覆盖：默认脱敏（不含用户名）/ 落盘 / includePaths
// 原样 / includeConfig=false / 磁盘满 → 507。
func TestDiagnosticsEndpoint(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	dbPath := filepath.Join(dataDir, "index.db")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("建数据目录失败: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("0123456789"), 0o600); err != nil {
		t.Fatalf("写库文件失败: %v", err)
	}

	srv := New(Options{
		ProviderID: "prov-1",
		DataDir:    dataDir,
		DBPath:     dbPath,
		Info: func(ctx context.Context) (SystemInfo, error) {
			return SystemInfo{DBVersion: 6, LogLevel: "INFO", OS: "windows/amd64",
				CacheRoot: filepath.Join(dataDir, "cache"), LogFile: filepath.Join(dataDir, "app.log")}, nil
		},
		DiagConfig: func() (map[string]any, error) {
			return map[string]any{
				"password":  "hunter2secret",    // 敏感键 → 打码
				"dataDir":   dataDir,            // 非路径键 → 原样（见下方说明）
				"logPath":   "/var/log/app.txt", // 非 path 键 → 原样
				"debugMode": true,
				"poolSize":  8,
			}, nil
		},
	})
	h := &apiHarness{t: t, h: srv.Handler()}

	// ① 默认（无请求体）：includeConfig=true、includePaths=false。
	path := "/api/v1/system/diagnostics"
	rec := h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path)
	data := h.mustStatus(rec, http.StatusOK)
	var out struct {
		ArchivePath string `json:"archivePath"`
		SizeBytes   int64  `json:"sizeBytes"`
		Report      struct {
			Version struct {
				Version string `json:"version"`
			} `json:"version"`
			OS     string            `json:"os"`
			Paths  map[string]string `json:"paths"`
			Config map[string]string `json:"config"`
			Notes  []string          `json:"notes"`
		} `json:"report"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("诊断响应解析失败: %v\n%s", err, data)
	}
	// 落盘：文件真的存在且大小与报的一致。
	if out.ArchivePath == "" || strings.Contains(out.ArchivePath, "***") {
		t.Fatalf("archivePath 异常: %q（默认档位下也不该对用户隐藏归档位置）", out.ArchivePath)
	}
	if out.SizeBytes <= 0 {
		t.Fatalf("sizeBytes = %d", out.SizeBytes)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "diagnostics")); err != nil {
		t.Fatalf("诊断目录未创建: %v", err)
	}
	// 默认档位：路径打码，且**不含用户名**。
	if got := out.Report.Paths["dataDir"]; !strings.Contains(got, "***") {
		t.Fatalf("默认档位下 dataDir 未打码: %q", got)
	}
	if strings.Contains(data2Str(out.Report.Paths), filepath.Base(dir)) &&
		strings.Contains(data2Str(out.Report.Paths), "Users") {
		t.Fatalf("默认档位泄漏了完整路径: %v", out.Report.Paths)
	}
	// 末段名仍保留：用户能说清"哪个目录"，贴出去又不泄露用户名。
	if got := out.Report.Paths["dataDirBase"]; got != filepath.Base(dataDir) {
		t.Fatalf("dataDirBase = %q，期望 %q", got, filepath.Base(dataDir))
	}
	// 配置段：敏感键打码，非敏感键原样。
	if got := out.Report.Config["password"]; got != "hunt***" {
		t.Fatalf("password 未按敏感键规则打码: %q", got)
	}
	if out.Report.Config["debugMode"] != "true" || out.Report.Config["poolSize"] != "8" {
		t.Fatalf("非敏感配置应原样保留: %v", out.Report.Config)
	}
	// 凭证任何档位都不进包。
	if strings.Contains(string(data), "hunter2secret") {
		t.Fatalf("诊断包泄漏了凭证明文: %s", data)
	}
	if len(out.Report.Notes) == 0 || !strings.Contains(strings.Join(out.Report.Notes, "|"), "includePaths=false") {
		t.Fatalf("缺少脱敏说明: %v", out.Report.Notes)
	}

	// ② includePaths=true：原样给出绝对路径，且不再带 *Base 键。
	rec = h.do(http.MethodPost, path, map[string]any{"includePaths": true})
	trace(t, rec, http.MethodPost, path)
	data = h.mustStatus(rec, http.StatusOK)
	out.Report.Paths = nil
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("诊断响应解析失败: %v\n%s", err, data)
	}
	if got := out.Report.Paths["dataDir"]; got != dataDir {
		t.Fatalf("includePaths=true 时 dataDir = %q，期望 %q", got, dataDir)
	}
	if _, ok := out.Report.Paths["dataDirBase"]; ok {
		t.Fatal("includePaths=true 时不应再给 *Base 键")
	}
	if got := out.Report.Paths["dbSizeBytes"]; got != "10" {
		t.Fatalf("库体积 = %q，期望 10", got)
	}

	// ③ includeConfig=false：配置段整段不出现。
	rec = h.do(http.MethodPost, path, map[string]any{"includePaths": true, "includeConfig": false})
	trace(t, rec, http.MethodPost, path)
	data = h.mustStatus(rec, http.StatusOK)
	if strings.Contains(string(data), `"config"`) {
		t.Fatalf("includeConfig=false 仍出现 config 段: %s", data)
	}

	// ④ 磁盘满 → 507 LOCAL_DISK_FULL（Windows errno 112）。
	orig := writeDiagFile
	writeDiagFile = func(string, string, []byte) (string, error) {
		return "", syscall.Errno(112) // ERROR_DISK_FULL
	}
	t.Cleanup(func() { writeDiagFile = orig })
	rec = h.do(http.MethodPost, path, nil)
	trace(t, rec, http.MethodPost, path+"（磁盘满）")
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("磁盘满应 507，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if code := h.dataCode(rec); code != string(model.CodeLocalDiskFull) {
		t.Fatalf("错误码 = %s，期望 LOCAL_DISK_FULL", code)
	}
	writeDiagFile = orig
}

// data2Str 把 map 拼成可搜索的字符串（断言"是否泄漏某段文本"用）。
func data2Str(m map[string]string) string {
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ";")
}
