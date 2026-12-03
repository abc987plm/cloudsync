//go:build !windows

package winfsp

import (
	"context"

	"github.com/cloudsync/drive/internal/fsapi"

	"github.com/cloudsync/drive/internal/model"
)

// 本文件是**非 Windows** 平台的降级实现。
//
// 文件名里的 "nocgo" 是历史遗留：它原先的标签是 `!windows || !cgo`，用来在
// 「Windows 但没装 MinGW」时返回 ErrNotBuilt。第二十四轮放开了 cgo 门后，
// Windows 在 CGO_ENABLED=0 下也能真实挂载（cgofuse 有 !cgo,windows 变体），
// 所以这里只剩非 Windows 语义，标签收窄为 `!windows`。
//
// 行为约定：Mount 返回 model.ErrNotBuilt（SYS_NOT_BUILT），
// 调用方（mount.Manager）据此把挂载功能标记为"当前平台不支持"，
// 并在 UI 上给出提示——这比"编译不过"或"运行期 panic"对用户友好得多。
// 注意：Windows 上"装了 WinFsp 但版本/位数不对"是另一条路径（424 SYS_WINFSP_MISSING），
// 由 internal/mount 的注册表探测负责，不要与本文件的 ErrNotBuilt 混用。

func init() {
	IsAvailable = func() bool { return false }
}

// Mount 在非 Windows 平台永远返回 ErrNotBuilt。
func Mount(_ context.Context, opt MountOptions) (Handle, error) {
	return nil, model.ErrNotBuilt.WithMsg(
		"当前平台不含文件系统挂载能力；盘符 " + opt.DriveLetter + " 无法挂载")
}

// Unmount 在无 cgo 的构建里永远是空操作（本来也没挂上）。
func Unmount(_ context.Context, _ string) error { return nil }

// SetProviderFactory 无 cgo 构建下为空操作（不存在 FUSE Provider）。
func SetProviderFactory(func(MountOptions) (fsapi.FsProvider, error)) {}
