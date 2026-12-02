//go:build windows && cgo

package winfsp

import (
	"context"

	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
)

// 本文件是 **CGO_ENABLED=1 + MinGW** 构建下的挂载实现入口（M3 T-22）。
//
// 依赖 github.com/winfsp/cgofuse@v1.5.0，仅 windows&&cgo 文件引用；
// 默认 CGO_ENABLED=0 构建走 mount_nocgo.go → ErrNotBuilt。
// 回调 panic 统一在 handlers.go 的 errc/errcFH 中兜成 -EIO。
func init() {
	IsAvailable = func() bool { return true }
}

// ProviderFactory 由 app 注入（用 driver/cache/hydrate 构造 fsapi.FsProvider）。
var ProviderFactory func(MountOptions) (fsapi.FsProvider, error)

// SetProviderFactory 注入 Provider 工厂（生产装配在 app 层；测试可替换）。
func SetProviderFactory(f func(MountOptions) (fsapi.FsProvider, error)) { ProviderFactory = f }

// Mount 在 cgo 构建下创建并启动真实 WinFsp 宿主。
func Mount(ctx context.Context, opt MountOptions) (Handle, error) {
	provider := opt.Provider
	if provider == nil && ProviderFactory != nil {
		p, err := ProviderFactory(opt)
		if err != nil {
			return nil, err
		}
		provider = p
	}
	host, err := NewHost(HostOptions{
		DriveLetter: opt.DriveLetter, VolumeLabel: opt.VolumeLabel,
		CacheRoot: opt.CacheRoot, AccountID: opt.AccountID,
		CloudRelPath: opt.CloudRelPath, ReadOnly: opt.ReadOnly,
		Threads: opt.ThreadCount, Provider: provider,
	})
	if err != nil {
		return nil, err
	}
	if err := host.Mount(ctx); err != nil {
		return nil, err
	}
	registerHost(host)
	return host, nil
}

// Unmount 按盘符反查已挂载宿主并卸载（5s 预算由 ctx 控制）。
func Unmount(ctx context.Context, driveLetter string) error {
	hostRegistry.mu.Lock()
	h := hostRegistry.hosts[driveLetter]
	hostRegistry.mu.Unlock()
	if h == nil {
		return model.E(model.CodeSysInvalidState, "盘符 %s 未挂载", driveLetter)
	}
	if err := h.Unmount(ctx); err != nil {
		return err
	}
	unregisterHost(driveLetter)
	return nil
}
