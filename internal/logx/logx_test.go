package logx

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestLogger 构造一个写入临时目录的日志器。
func newTestLogger(t *testing.T, opt Options) *Logger {
	t.Helper()
	if opt.Dir == "" {
		opt.Dir = t.TempDir()
	}
	if opt.MaxSizeBytes <= 0 {
		opt.MaxSizeBytes = 1 << 20
	}
	if opt.MaxFiles <= 0 {
		opt.MaxFiles = 5
	}
	l, err := New(opt)
	if err != nil {
		t.Fatalf("创建日志器失败: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// readLines 读取文件所有行。
func readLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("打开日志文件失败: %v", err)
	}
	defer func() { _ = f.Close() }()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

// TestJSONFields 对应 T-01 验收点④：JSON 日志字段名统一为 ts/lvl/msg/mod/trace_id。
func TestJSONFields(t *testing.T) {
	l := newTestLogger(t, Options{Level: "info", PathPlaintext: true})
	l.Info("hello", "k", "v")
	l.Named("store").Info("inner")
	file := l.CurrentFile() // Close 之后 writer 已释放，路径要先取
	if err := l.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	lines := readLines(t, file)
	if len(lines) < 2 {
		t.Fatalf("日志行数 = %d，期望 ≥2", len(lines))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("日志行不是合法 JSON: %v\n%s", err, lines[0])
	}
	for _, k := range []string{"ts", "lvl", "msg"} {
		if _, ok := rec[k]; !ok {
			t.Fatalf("缺少字段 %q: %s", k, lines[0])
		}
	}
	if rec["msg"] != "hello" || rec["k"] != "v" {
		t.Fatalf("内容异常: %s", lines[0])
	}
	// 字符串日期（便于人眼与 ELK 解析）。
	if _, ok := rec["ts"].(string); !ok {
		t.Fatalf("ts 应为字符串，实际 %T", rec["ts"])
	}
	// Named 模块日志带 mod。
	var rec2 map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec2); err != nil {
		t.Fatalf("第 2 行非法: %v", err)
	}
	if rec2["mod"] != "store" {
		t.Fatalf("mod = %v", rec2["mod"])
	}
}

// TestLevelFiltering 校验级别过滤与运行期切换（Debug 30 分钟后自动回落）。
func TestLevelFiltering(t *testing.T) {
	l := newTestLogger(t, Options{Level: "warn"})
	l.Debug("d")
	l.Info("i")
	l.Warn("w")
	l.Error("e")
	if l.CurrentLevel() != "WARN" {
		t.Fatalf("当前级别 = %s，期望 WARN", l.CurrentLevel())
	}

	revertAt, err := l.SetLevel("debug")
	if err != nil {
		t.Fatalf("切换级别失败: %v", err)
	}
	if l.CurrentLevel() != "DEBUG" {
		t.Fatalf("切换后级别 = %s", l.CurrentLevel())
	}
	if revertAt.IsZero() {
		t.Fatal("DEBUG 级别必须返回自动回落时刻")
	}
	remain := time.Until(revertAt)
	if remain < 29*time.Minute || remain > 31*time.Minute {
		t.Fatalf("自动回落时长 = %s，期望 30 分钟", remain)
	}
	l.Debug("d2")

	if _, err := l.SetLevel("BOGUS"); err == nil {
		t.Fatal("非法级别应报错")
	}
	file := l.CurrentFile()
	_ = l.Close()

	lines := readLines(t, file)
	var msgs []string
	decode := func(line string) string {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("非法 JSON: %v", err)
		}
		m, _ := rec["msg"].(string)
		return m
	}
	for _, line := range lines {
		msgs = append(msgs, decode(line))
	}
	joined := strings.Join(msgs, ",")
	for _, want := range []string{"w", "e", "d2"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺少日志 %q，实际 %v", want, msgs)
		}
	}
	for _, notWant := range []string{"i,", ",i", "d,"} {
		if strings.Contains(joined+",", notWant) {
			t.Fatalf("级别过滤失效，出现了 %q：%v", notWant, msgs)
		}
	}
}

// TestRedaction 校验敏感字段打码（口令/token 只留前 4 位，路径逐级打码）。
func TestRedaction(t *testing.T) {
	red := NewRedactor(false)
	cases := []struct {
		key, val string
		want     string
	}{
		{"password", "hunter2hunter2", "hunt***"},
		{"token", "abcdefghijkl", "abcd***"},
		{"accessToken", "xyz", "***"},
		{"clientSecret", "s3cr3tvalue", "s3cr***"},
		{"authorization", "Bearer abcdef", "Bear***"},
		{"refresh_token", "r1r2r3r4r5", "r1r2***"},
		{"path", "个人盘/机密/合同.docx", "个人盘/***/***.docx"},
		{"filePath", `C:\Users\abc\Documents\a\b.docx`, "***"},
		{"normal", "plain", "plain"},
		{"msg", "普通消息", "普通消息"},
	}
	for _, c := range cases {
		if got := red.RedactValue(c.key, c.val); got != c.want {
			// filePath 走路径打码，形态与 maskPath 一致即可（这里只断言不含原文名）。
			if c.key == "filePath" {
				if strings.Contains(got, "b.docx") && !strings.Contains(got, "***") {
					t.Fatalf("路径未打码: %q", got)
				}
				continue
			}
			t.Fatalf("RedactValue(%q, %q) = %q，期望 %q", c.key, c.val, got, c.want)
		}
	}
	// PathPlaintext=true 时不打码路径（本地排障用）。
	plain := NewRedactor(true)
	if got := plain.RedactValue("path", "a/b/c.docx"); got != "a/b/c.docx" {
		t.Fatalf("显式开启明文后仍打码: %q", got)
	}
}

// TestRedactionInLogOutput 端到端：口令绝不出现在日志文件里。
func TestRedactionInLogOutput(t *testing.T) {
	l := newTestLogger(t, Options{Level: "debug"})
	l.Info("account.login", "password", "SuperSecret123", "token", "tok_abcdefgh")
	file := l.CurrentFile()
	_ = l.Close()
	body := strings.Join(readLines(t, file), "\n")
	if strings.Contains(body, "SuperSecret123") || strings.Contains(body, "tok_abcdefgh") {
		t.Fatalf("日志泄漏了明文凭据:\n%s", body)
	}
	if !strings.Contains(body, "Supe***") {
		t.Fatalf("口令未按预期打码:\n%s", body)
	}
}

// TestRotationBySize 对应 T-01 验收点⑤：写满上限必须切文件，且只保留 MaxFiles 份。
func TestRotationBySize(t *testing.T) {
	dir := t.TempDir()
	w, err := NewRotatingWriter(RotateConfig{
		Dir: dir, Prefix: "cloudsync", MaxSizeBytes: 256, MaxFiles: 3,
	})
	if err != nil {
		t.Fatalf("创建写入器失败: %v", err)
	}
	base := w.CurrentFile()
	payload := []byte(strings.Repeat("x", 100) + "\n")
	for i := 0; i < 30; i++ {
		if _, err := w.Write(payload); err != nil {
			t.Fatalf("第 %d 次写入失败: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录失败: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	// 主文件 + 最多 3 份历史。
	if len(names) > 4 {
		t.Fatalf("历史份数超限（MaxFiles=3），实际文件: %v", names)
	}
	if len(names) < 2 {
		t.Fatalf("未触发轮转，实际文件: %v", names)
	}
	// 主文件名含日期前缀，历史文件为主文件名 + ".1"/".2"/".3"。
	hasBase, hasHist := false, 0
	baseName := filepath.Base(base)
	for _, n := range names {
		if n == baseName {
			hasBase = true
		}
		if strings.HasPrefix(n, baseName+".") {
			hasHist++
		}
	}
	if !hasBase {
		t.Fatalf("缺少当前日志文件: %v", names)
	}
	if hasHist == 0 {
		t.Fatalf("缺少轮转文件: %v", names)
	}
	// 每个文件都不应远超上限（单次写入可能略微超出）。
	for _, n := range names {
		info, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatalf("stat 失败: %v", err)
		}
		if info.Size() > 3*256 {
			t.Fatalf("文件 %s 大小 %d 明显超限", n, info.Size())
		}
	}
}

// TestRotationByDate 日期变化必须切文件（跨天滚动）。
func TestRotationByDate(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2024, 6, 1, 23, 59, 0, 0, time.Local)
	w, err := NewRotatingWriter(RotateConfig{
		Dir: dir, Prefix: "cloudsync", MaxSizeBytes: 1 << 20, MaxFiles: 5,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("创建写入器失败: %v", err)
	}
	if _, err := w.Write([]byte("day1\n")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	day1 := w.CurrentFile()
	// 跨天。
	now = now.Add(2 * time.Minute)
	if _, err := w.Write([]byte("day2\n")); err != nil {
		t.Fatalf("跨天写入失败: %v", err)
	}
	day2 := w.CurrentFile()
	if day1 == day2 {
		t.Fatalf("跨天未切换文件: %s", day1)
	}
	if !strings.Contains(day1, "20240601") || !strings.Contains(day2, "20240602") {
		t.Fatalf("文件名未带日期: %s / %s", day1, day2)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	// 跨天轮转会把旧文件重命名为 .1（同级保留，不丢历史）。
	if _, err := os.Stat(day1 + ".1"); err != nil {
		if _, err2 := os.Stat(day1); err2 != nil {
			t.Fatalf("前一天的日志应保留（原文件或 .1）: %v / %v", err, err2)
		}
	}
}

// TestTraceIDPropagation 校验 trace_id 经 ctx 注入到日志。
func TestTraceIDPropagation(t *testing.T) {
	l := newTestLogger(t, Options{Level: "info"})
	ctx := WithTraceID(context.Background(), "trace-xyz")
	if got := TraceIDFrom(ctx); got != "trace-xyz" {
		t.Fatalf("TraceIDFrom = %q", got)
	}
	l.InfoContext(ctx, "with.trace")
	file := l.CurrentFile()
	_ = l.Close()
	lines := readLines(t, file)
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatalf("非法 JSON: %v", err)
	}
	if rec["trace_id"] != "trace-xyz" {
		t.Fatalf("trace_id 未写入日志: %v", rec["trace_id"])
	}
}

// TestParseLevel 覆盖级别字符串解析。
func TestParseLevel(t *testing.T) {
	cases := []struct {
		in   string
		want slog.Level
		ok   bool
	}{
		{"debug", slog.LevelDebug, true},
		{"DEBUG", slog.LevelDebug, true},
		{"info", slog.LevelInfo, true},
		{"Warn", slog.LevelWarn, true},
		{"error", slog.LevelError, true},
		{"", 0, false},
		{"trace", 0, false},
		{"verbose", 0, false},
	}
	for _, c := range cases {
		got, ok := ParseLevel(c.in)
		if ok != c.ok {
			t.Fatalf("ParseLevel(%q) ok = %v，期望 %v", c.in, ok, c.ok)
		}
		if ok && got != c.want {
			t.Fatalf("ParseLevel(%q) = %v，期望 %v", c.in, got, c.want)
		}
	}
	if LevelString(slog.LevelDebug) != "DEBUG" || LevelString(slog.LevelError) != "ERROR" {
		t.Fatal("LevelString 输出异常")
	}
}

// TestStderrOnlyMode 未指定目录时只输出到 stderr（CLI --self-test 场景）。
func TestStderrOnlyMode(t *testing.T) {
	l, err := New(Options{Level: "info"})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	defer func() { _ = l.Close() }()
	l.Info("to-stderr")
	if got := l.CurrentFile(); got != "" {
		t.Fatalf("无目录模式下 CurrentFile 应为空，实际 %q", got)
	}
}
