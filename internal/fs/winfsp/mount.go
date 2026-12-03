// Package winfsp 是 WinFsp 挂载层的平台分区入口（Windows）。
//
// 为什么单独一个包：WinFsp 绑定（cgofuse）与内核回调相关，而项目的核心层
// （model / store / transport / sync）不依赖它，只需依赖中立的 fsapi.FsProvider。
// 这样 CI 的 Linux runner 可以照常跑全部核心单测（SDD §3.2）。
//
// **cgo 不是分界线（第二十四轮修正）**：cgofuse v1.5.0 自带 `!cgo,windows` 变体
// （host_nocgo_windows.go / fsop_nocgo_windows.go），纯 Go 走 WinFsp Launcher 服务
// 加载 winfsp-x64.dll，因此本包在 CGO_ENABLED=0 下即可完整工作——不需要 gcc、
// 不需要 WinFsp SDK 头文件（inc/fuse 只有 cgo 分支才要），也不产出第二个 exe。
// 早前"必须 MinGW + 双产物"的结论是基于"cgofuse 必须 cgo"的错误假设，已作废。
//
// 现在的分区只按平台：
//   - mount_cgo.go（//go:build windows）：真实 WinFsp 宿主（文件名沿用历史，
//     与 cgo 无关），依赖缺失时通过 mount 包的注册表探测给出 SYS_WINFSP_MISSING；
//   - mount_nocgo.go（//go:build !windows）：返回 model.ErrNotBuilt，
//     让"当前平台不含挂载能力"成为一个可判定的状态，而不是编译失败或空指针。
//
// CGO_ENABLED 取 0 或 1 都能编译，且行为相同（都走 cgofuse 的 nocgo 变体，
// 因为 cgo 变体要求 WinFsp SDK 头文件，而这条路径不再需要）。
package winfsp

import (
	"context"
	"errors"

	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/hydrate"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// ProviderOptions 是 FsProvider 的依赖（平台中立，便于 app 在两种构建下装配）。
type ProviderOptions struct {
	Base     model.CloudPath
	Driver   driver.Driver
	Cache    *cache.Manager
	Hydrate  *hydrate.Manager
	Store    store.Store
	ReadOnly bool
}

// MountOptions 是挂载参数。
type MountOptions struct {
	// DriveLetter 是盘符（如 "Y"），不带冒号。
	DriveLetter string
	// VolumeLabel 是卷标（Explorer 里显示的名字）。
	VolumeLabel string
	// ReadOnly 为 true 时以只读方式挂载。
	ReadOnly bool
	// ThreadCount 是 FUSE 回调线程数（SDD §10.3 建议 12）。
	ThreadCount int
	// 以下三项供 T-22 的 Provider 构造使用；为空时由 SetProviderFactory 注入。
	AccountID    string
	CloudRelPath string
	CacheRoot    string
	Provider     fsapi.FsProvider
}

// Handle 是一个已挂载的卷句柄。
type Handle interface {
	// DriveLetter 返回盘符。
	DriveLetter() string
	// Unmount 卸载（预算 5s，超时强制卸载）。
	Unmount(ctx context.Context) error
}

// 编译期断言：两套实现都必须返回 ErrNotBuilt 或一个可用 Handle。
var errUnsupportedPlatform = errors.New("winfsp: 仅支持 Windows 平台")

// IsAvailable 报告当前构建是否具备挂载能力（供 /system/info 与 UI 判断）。
//
// 由 mount_cgo.go / mount_nocgo.go 分别实现。
var IsAvailable = func() bool { return false }

// 保证 model 包被引用（ErrNotBuilt 是能力缺失的统一错误码）。
var _ = model.ErrNotBuilt
