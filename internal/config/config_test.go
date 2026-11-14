package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestDefaultIsValid 默认配置必须开箱可用（Validate 通过）。
func TestDefaultIsValid(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatalf("默认配置未通过校验: %v", err)
	}
	if c.Port != DefaultPort {
		t.Fatalf("默认端口 = %d，期望 %d", c.Port, DefaultPort)
	}
	if c.Log.Level == "" || c.Placeholder.Engine == "" || c.Cache.Policy == "" {
		t.Fatalf("默认值缺失: %+v", c)
	}
}

// TestLoadMissingReturnsDefault 配置文件不存在时必须回退默认值（首次启动）。
func TestLoadMissingReturnsDefault(t *testing.T) {
	dir := t.TempDir()
	c, err := Load(filepath.Join(dir, "nope.json"))
	if err != nil {
		t.Fatalf("缺失文件不应报错: %v", err)
	}
	if c.Port != DefaultPort || c.Schema != SchemaVersion {
		t.Fatalf("未回退默认值: %+v", c)
	}
}

// TestSaveLoadRoundTrip 校验原子写入 + 读回一致。
func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "config.json")
	c := Default()
	c.Port = 5599
	c.Log.Level = "debug"
	c.Cache.LimitBytes = 1 << 30
	if err := c.Save(path); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("临时文件应已被 rename 消费: %v", err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Port != 5599 || got.Log.Level != "debug" || got.Cache.LimitBytes != 1<<30 {
		t.Fatalf("读回内容不一致: %+v", got)
	}
	if got.LogLevelSlog() != "DEBUG" {
		t.Fatalf("LogLevelSlog = %q", got.LogLevelSlog())
	}
}

// TestLoadRejectsFutureSchema 高于本版本 schema 的配置必须拒绝（避免旧代码误改新配置）。
func TestLoadRejectsFutureSchema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"schema": 99, "port": 5244}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("未来 schema 应被拒绝")
	}
}

// TestLoadRejectsBrokenJSON 损坏的 JSON 必须报错而不是静默用默认值。
func TestLoadRejectsBrokenJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("损坏的 JSON 应报错")
	}
}

// TestMigrateFillsMissingFields 低版本 schema 的配置必须补齐缺省字段并升到当前版本。
func TestMigrateFillsMissingFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	// schema 缺失 + 仅给出端口。
	if err := os.WriteFile(path, []byte(`{"port": 6001}`), 0o600); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if c.Schema != SchemaVersion {
		t.Fatalf("schema 未升级: %d", c.Schema)
	}
	if c.Port != 6001 {
		t.Fatalf("用户值被覆盖: %d", c.Port)
	}
	if c.Log.Level == "" || c.Cache.Policy == "" {
		t.Fatalf("缺省字段未补齐: %+v", c)
	}
}

// TestValidateRejectsBadValues 覆盖各字段的边界校验。
func TestValidateRejectsBadValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"端口过小", func(c *Config) { c.Port = 0 }},
		{"端口过大", func(c *Config) { c.Port = 70000 }},
		{"回退次数为负", func(c *Config) { c.PortFallbackTries = -1 }},
		{"回退次数过大", func(c *Config) { c.PortFallbackTries = 101 }},
		{"日志级别非法", func(c *Config) { c.Log.Level = "trace" }},
		{"占位引擎非法", func(c *Config) { c.Placeholder.Engine = "magic" }},
		{"缓存策略非法", func(c *Config) { c.Cache.Policy = "fifo" }},
		{"缓存上限为负", func(c *Config) { c.Cache.LimitBytes = -1 }},
		{"schema 不匹配", func(c *Config) { c.Schema = 2 }},
	}
	for _, c := range cases {
		cfg := Default()
		c.mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s: 应校验失败", c.name)
		}
	}
}

// TestPathsDefault 校验目录布局落在 %APPDATA%/%LOCALAPPDATA% 下。
func TestPathsDefault(t *testing.T) {
	p := DefaultPaths()
	if runtime.GOOS == "windows" {
		base := filepath.Base(p.DataDir)
		if base != AppDirName {
			t.Fatalf("数据目录应以 %q 结尾，实际 %q", AppDirName, p.DataDir)
		}
		if p.LogDir == "" || p.DBFile == "" || p.ConfigFile == "" {
			t.Fatalf("路径字段缺失: %+v", p)
		}
		if filepath.Ext(p.DBFile) != ".db" {
			t.Fatalf("DB 文件名异常: %s", p.DBFile)
		}
		if filepath.Base(p.LogDir) != "logs" {
			t.Fatalf("日志目录名异常: %s", p.LogDir)
		}
	}
	// 日志与数据不应共享同一目录（清理缓存时不能误删日志）。
	if p.LogDir == p.CacheDir {
		t.Fatalf("日志目录与缓存目录相同: %s", p.LogDir)
	}
}

// TestPathsEnsureCreatesDirs Ensure 必须幂等地创建全部目录。
func TestPathsEnsureCreatesDirs(t *testing.T) {
	root := t.TempDir()
	p := Paths{
		ConfigDir: filepath.Join(root, "cfg"),
		DataDir:   filepath.Join(root, "data"),
		LogDir:    filepath.Join(root, "data", "logs"),
		CacheDir:  filepath.Join(root, "data", "cache"),
		CrashDir:  filepath.Join(root, "data", "crash"),
	}
	for i := 0; i < 2; i++ { // 第二次验证幂等
		if err := p.Ensure(); err != nil {
			t.Fatalf("第 %d 次 Ensure 失败: %v", i+1, err)
		}
	}
	for _, dir := range []string{p.ConfigDir, p.DataDir, p.LogDir, p.CacheDir, p.CrashDir} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("目录未创建: %s (%v)", dir, err)
		}
	}
}
