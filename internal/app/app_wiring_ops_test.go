// app_wiring_ops_test.go：运维端点在**真实装配**下的接线断言（B 组 T-41）。
//
// 为什么单开一个文件：api 包的用例用的是 `Options{LogLevel: fake}`，
// 只能证明"handler 会调接口"，证明不了"app 把真实的 *logx.Logger 注进去了"。
// 这里从 app.New 起一条完整的进程内 HTTP 链路，专门锁那几行 Options 装配——
// 把 app.go 里的 `LogLevel: a.log` 删掉，本用例必须变红。
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// doJSON 发一个带 JSON 体的请求（写操作必须带 CSRF 头，与 UI 一致）。
func doJSON(t *testing.T, method, url string, body any) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, rd)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-CSD-Request", "1")
	req.Header.Set("Origin", "http://localhost:5244")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s 失败: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("读取响应失败: %v", err)
	}
	return resp.StatusCode, string(raw)
}

// TestLogLevelEndpointReallyWired 断言 app 把真实 *logx.Logger 注进了
// api.Options.LogLevel：端点必须 200（不是 501），且进程内级别真的变了。
func TestLogLevelEndpointReallyWired(t *testing.T) {
	rec := &recorder{}
	a, err := New(context.Background(), Options{Paths: tempPaths(t), Port: 0}, fakeDeps(t, rec, &fakeStore{}))
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	defer func() { _ = a.Shutdown(context.Background()) }()

	url := "http://127.0.0.1:" + itoa(a.Port()) + "/api/v1/system/log-level"
	code, body := doJSON(t, http.MethodPatch, url, map[string]any{"level": "debug"})
	t.Logf("PATCH %s -> %d", url, code)
	if code != http.StatusOK {
		t.Fatalf("运行期切级别应 200，实际 %d: %s（app 未注入 LogLevel？）", code, body)
	}
	if !strings.Contains(body, `"level":"DEBUG"`) {
		t.Fatalf("响应未回显 DEBUG: %s", body)
	}
	if !strings.Contains(body, `"autoRevertMinutes":30`) {
		t.Fatalf("响应未暴露 30 分钟自动回落: %s", body)
	}
	// 真的接到进程日志器上：级别变了、回退时刻也被真实设置。
	if got := a.log.CurrentLevel(); got != "DEBUG" {
		t.Fatalf("进程日志级别 = %s，期望 DEBUG（LogLevel 注入没生效）", got)
	}
	if a.log.RevertAt().IsZero() {
		t.Fatal("进程日志器未设置 30 分钟自动回退（FR-85 未接线）")
	}

	// 切回 INFO：立刻生效且不再自动回退。
	code, body = doJSON(t, http.MethodPatch, url, map[string]any{"level": "info"})
	t.Logf("PATCH %s -> %d（切回 INFO）", url, code)
	if code != http.StatusOK {
		t.Fatalf("切回 INFO 应 200，实际 %d: %s", code, body)
	}
	if got := a.log.CurrentLevel(); got != "INFO" {
		t.Fatalf("切回后级别 = %s", got)
	}
	if !a.log.RevertAt().IsZero() {
		t.Fatal("INFO 不应保留自动回退时刻")
	}
}

// TestDiagnosticsEndpointReallyWired 断言诊断包在真实装配下能落盘并带上
// 真实的 DataDir/DBFile（这两项也是 app 注入的，漏注入就只剩空壳响应）。
func TestDiagnosticsEndpointReallyWired(t *testing.T) {
	rec := &recorder{}
	paths := tempPaths(t)
	a, err := New(context.Background(), Options{Paths: paths, Port: 0}, fakeDeps(t, rec, &fakeStore{}))
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	defer func() { _ = a.Shutdown(context.Background()) }()

	url := "http://127.0.0.1:" + itoa(a.Port()) + "/api/v1/system/diagnostics"
	code, body := doJSON(t, http.MethodPost, url, nil)
	t.Logf("POST %s -> %d", url, code)
	if code != http.StatusOK {
		t.Fatalf("诊断包应 200，实际 %d: %s", code, body)
	}
	var env struct {
		Data struct {
			ArchivePath string `json:"archivePath"`
			Report      struct {
				Paths  map[string]string `json:"paths"`
				Config map[string]string `json:"config"`
			} `json:"report"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("诊断响应不是合法 JSON: %v\n%s", err, body)
	}
	if env.Data.ArchivePath == "" {
		t.Fatal("archivePath 为空（DataDir 未注入？）")
	}
	if _, ok := env.Data.Report.Paths["dataDir"]; !ok {
		t.Fatalf("paths 缺 dataDir: %v（DataDir 未注入？）", env.Data.Report.Paths)
	}
	if _, ok := env.Data.Report.Paths["dbFile"]; !ok {
		t.Fatalf("paths 缺 dbFile: %v（DBPath 未注入？）", env.Data.Report.Paths)
	}
	// 默认档位：路径必须被打码（含 ***）。
	if p := env.Data.Report.Paths["dataDir"]; !strings.Contains(p, "***") {
		t.Fatalf("默认档位 dataDir 未打码: %q", p)
	}
	// 配置段来自 app.diagnosticConfig（真实配置序列化），不能是空的。
	if len(env.Data.Report.Config) == 0 {
		t.Fatal("config 段为空（DiagConfig 未注入？）")
	}
	// 敏感键必须被打码（配置里出现 password/token 之类时）。
	for k, v := range env.Data.Report.Config {
		lk := strings.ToLower(k)
		if (strings.Contains(lk, "password") || strings.Contains(lk, "token") || strings.Contains(lk, "secret")) &&
			v != "" && !strings.Contains(v, "***") {
			t.Fatalf("配置键 %s 未打码: %q", k, v)
		}
	}
}
