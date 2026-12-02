// Package winfsp 是 WinFsp 挂载层的**cgo 分区**入口。
//
// 为什么单独一个包：WinFsp 绑定（cgofuse）必须 cgo，而项目的核心层
// （model / store / transport / sync）禁止间接依赖任何 cgo 包，否则 CI 的
// Linux runner 跑不了单测，用户机器也必须先装 MinGW 才能编译（SDD §3.2）。
//
// 本轮（T-01～T-04）构建环境没有 gcc，因此：
//   - mount_cgo.go（//go:build windows && cgo）只留下接口与"未实现"占位，
//     真正的 cgofuse 绑定在 M2/M3（T-28 起的挂载任务）落地；
//   - mount_nocgo.go（//go:build !cgo）返回 model.ErrNotBuilt，
//     让"当前构建不含挂载能力"成为一个可判定的、可展示给用户的状态，
//     而不是编译失败或运行期空指针。
//
// 这样同一份代码在 CGO_ENABLED=0 与 1 下都能编译，装好 MinGW 后直接切构建开关即可。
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
