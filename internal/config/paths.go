package config

import (
	"os"
	"path/filepath"
	"runtime"
)

// AppDirName 是程序在用户目录下使用的子目录名（SDD §13.1）。
const AppDirName = "CloudSyncDrive"

// Paths 汇总程序运行期需要的全部目录与文件位置（SDD §13.1）。
//
// 为什么 config 放 APPDATA 而 index.db 放 LOCALAPPDATA：
// APPDATA 会随漫游配置文件同步到域服务器，几 GB 的索引绝不能漫游；
// 而 config.json 需要跟着用户走。
type Paths struct {
	// ConfigDir 是引导配置目录（%APPDATA%\CloudSyncDrive）。
	ConfigDir string
	// DataDir 是本地数据目录（%LOCALAPPDATA%\CloudSyncDrive）。
	DataDir string
	// LogDir 是 JSON 行日志目录。
	LogDir string
	// CacheDir 是内容缓存根目录。
	CacheDir string
	// CrashDir 是崩溃转储目录。
	CrashDir string
	// ConfigFile 是 config.json 的完整路径。
	ConfigFile string
	// SecretsFile 是加密凭证文件 secrets.dat 的完整路径。
	SecretsFile string
	// DBFile 是 SQLite 索引库的完整路径。
	DBFile string
}

// DefaultPaths 依据当前用户环境变量推导默认目录，不做任何磁盘副作用。
//
// 非 Windows 平台（CI 的 Linux runner 跑纯 Go 单测）退化为 XDG 风格目录，
// 保证 internal/app、internal/store 的测试在 Linux 上也能编译并运行。
func DefaultPaths() Paths {
	cfgDir := userDir("APPDATA", ".config")
	dataDir := userDir("LOCALAPPDATA", filepath.Join(".local", "share"))
	root := filepath.Join(dataDir, AppDirName)
	cfgRoot := filepath.Join(cfgDir, AppDirName)
	return Paths{
		ConfigDir:   cfgRoot,
		DataDir:     root,
		LogDir:      filepath.Join(root, "logs"),
		CacheDir:    filepath.Join(root, "cache"),
		CrashDir:    filepath.Join(root, "crashes"),
		ConfigFile:  filepath.Join(cfgRoot, "config.json"),
		SecretsFile: filepath.Join(cfgRoot, "secrets.dat"),
		DBFile:      filepath.Join(root, "index.db"),
	}
}

// Ensure 创建 Paths 中声明的全部目录（幂等）。
func (p Paths) Ensure() error {
	for _, dir := range []string{p.ConfigDir, p.DataDir, p.LogDir, p.CacheDir, p.CrashDir} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	return nil
}

// userDir 读取环境变量指向的用户目录，缺失时回退到 home 下的相对目录。
func userDir(envKey, fallbackRel string) string {
	if v := os.Getenv(envKey); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		// 极端情况下（无 HOME 的服务账户）退化为当前工作目录，保证进程可启动。
		if runtime.GOOS == "windows" {
			return `C:\ProgramData`
		}
		return "/var/tmp"
	}
	return filepath.Join(home, fallbackRel)
}
