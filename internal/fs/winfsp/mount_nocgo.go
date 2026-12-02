//go:build !windows || !cgo

package winfsp

import (
	"context"

	"github.com/cloudsync/drive/internal/fsapi"

	"github.com/cloudsync/drive/internal/model"
)

// 本文件是 **CGO_ENABLED=0** 构建下的降级实现。
//
// 行为约定：Mount 返回 model.ErrNotBuilt（SYS_NOT_BUILT），
// 调用方（mount.Manager）据此把挂载功能标记为"当前构建不支持"，
// 并在 UI 上给出「此构建不含文件系统挂载能力」的提示——
// 这比"编译不过"或"运行期 panic"对用户友好得多。

func init() {
	IsAvailable = func() bool { return false }
}

// Mount 在无 cgo 的构建里永远返回 ErrNotBuilt。
func Mount(_ context.Context, opt MountOptions) (Handle, error) {
	return nil, model.ErrNotBuilt.WithMsg(
		"此构建不含文件系统挂载能力（CGO_ENABLED=0）；盘符 " + opt.DriveLetter + " 无法挂载")
}

// Unmount 在无 cgo 的构建里永远是空操作（本来也没挂上）。
func Unmount(_ context.Context, _ string) error { return nil }

// SetProviderFactory 无 cgo 构建下为空操作（不存在 FUSE Provider）。
func SetProviderFactory(func(MountOptions) (fsapi.FsProvider, error)) {}
