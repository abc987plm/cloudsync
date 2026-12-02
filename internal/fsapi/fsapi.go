// Package fsapi 定义三路径（原生 CfAPI、L1 稀疏占位、WinFsp 映射盘）共用的最小数据面。
//
// 为什么不直接把 driver.Driver / cache.Manager 交给 FUSE 回调：
// 那会让平台层与云端驱动、缓存账目强耦合，假实现测试也无从注入（ADR-01，SDD:523）。
// 本包只定义窄接口，不含任何实现；空集合必须返回 []Attr{} 而不是 nil，
// 时间单位统一 Unix 毫秒（历史缺陷：alist 秒/毫秒混用）。
package fsapi

import "context"

// Attr 是文件/目录元数据（大小 = 云端真实大小；未知时 SizeKnown=false）。
type Attr struct {
	Name      string
	IsDir     bool
	Size      int64
	SizeKnown bool
	MtimeMs   int64 // Unix 毫秒，禁止秒
	CloudID   string
	Readonly  bool
	Offline   bool // L1 稀疏占位；FUSE 侧映射 FILE_ATTRIBUTE_OFFLINE
}

// FsProvider 是所有占位路径与映射盘共用的读取契约。
// 写方法由实现方的 ro Gate 决定拒绝；上层零分支。
type FsProvider interface {
	Stat(ctx context.Context, path string) (*Attr, error)
	Readdir(ctx context.Context, dir string) ([]Attr, error) // 空目录必须 []Attr{}，不得 nil
	Open(ctx context.Context, path string, flags uint32) (FileHandle, error)
	Mkdir(ctx context.Context, path string) error
	Unlink(ctx context.Context, path string) error
	Rmdir(ctx context.Context, path string) error
	Rename(ctx context.Context, from, to string) error
	Chmod(ctx context.Context, path string, readonly bool) error
}

// NormalizeAttrs 保证返回给调用方的属性切片永远非 nil。
//
// 为什么单列这个纯函数：FUSE Readdir 空目录若把 nil 交给 cgofuse，
// 在部分 WinFsp 版本上会变成 JSON null / 目录枚举失败；这里把
// "空集合必须 []" 的契约变成可在无 cgo 环境执行的实现级用例。
func NormalizeAttrs(in []Attr) []Attr {
	if len(in) == 0 {
		return []Attr{}
	}
	out := make([]Attr, len(in))
	copy(out, in)
	return out
}

// FileHandle 的一次 Read 只走「缓存命中 → hydrate 补全 → 区间读」，不直连驱动。
type FileHandle interface {
	Read(ctx context.Context, off int64, dst []byte) (int, error)
	Write(ctx context.Context, off int64, src []byte) (int, error)
	Flush(ctx context.Context) error
	Close() error
}
