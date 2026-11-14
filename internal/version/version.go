// Package version 暴露程序的编译期版本信息。
//
// 这些变量通过 -ldflags "-X" 在构建时注入，缺省值均为 "dev"，
// 以便 `go run` 与本地调试时也能正常工作（不依赖构建脚本）。
package version

// 编译期注入点（构建命令示例见 scripts/build.ps1 / Makefile）：
//
//	go build -ldflags "-X github.com/cloudsync/drive/internal/version.Version=1.0.0 ..." ./cmd/cloudsync
var (
	// Version 是语义化版本号，如 "1.2.0"。
	Version = "dev"
	// Commit 是 Git 提交短哈希，如 "9f2c1a4"。
	Commit = "dev"
	// BuildTime 是构建时间（RFC3339），如 "2026-11-14T10:32:11+08:00"。
	BuildTime = "dev"
	// GitTree 标记工作区是否干净："clean" / "dirty" / "dev"。
	GitTree = "dev"
)

// Info 是可序列化的版本信息快照（供 /system/info 与诊断包使用）。
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"buildTime"`
	GitTree   string `json:"gitTree"`
}

// Get 返回当前构建的版本信息快照。
func Get() Info {
	return Info{
		Version:   Version,
		Commit:    Commit,
		BuildTime: BuildTime,
		GitTree:   GitTree,
	}
}

// String 返回 "版本 (提交, 构建时间)" 形式的单行描述，供 --version 输出。
func String() string {
	return Version + " (" + Commit + ", " + BuildTime + ")"
}
