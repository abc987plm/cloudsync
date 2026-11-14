//go:build windows && cgo

package winfsp

import (
	"context"
	"fmt"

	"github.com/cloudsync/drive/internal/model"
)

// 本文件是 **CGO_ENABLED=1 + MinGW** 构建下的挂载实现入口。
//
// 现状（M1）：构建环境没有 gcc，cgofuse 尚未进入 go.mod，因此这里**故意**只留
// 一个"未实现"的占位，保证 CGO_ENABLED=1 时工程仍然可编译（而不是因为缺依赖直接崩）。
//
// 落地计划（M2/M3 的挂载任务）：
//  1. go get github.com/winfsp/cgofuse@v1.5.0（锁定版本，见 SDD §3.1）；
//  2. 用 cgofuse.NewFileSystemHost + fsapi.FsProvider 实现 Getattr/Readdir/Open/Read/...；
//  3. Mount 里把 ReadOnly / ThreadCount 映射到 cgofuse 的挂载参数；
//  4. 回调内的 panic 必须 recover 并返回 -EIO（否则整个挂载点挂死，SDD §17.6）。
func init() {
	IsAvailable = func() bool { return true }
}

// Mount 在 cgo 构建下尚未实现（所属任务：M2/M3 的 WinFsp 挂载）。
//
// 这里用 panic 而不是静默返回 nil：静默返回会让上层以为挂载成功，
// 用户看到的是一个"空盘符"，排查成本极高。panic 会在 mount.Manager 的
// recover 里被转成 SYS_NOT_BUILT 并弹出明确提示。
func Mount(_ context.Context, opt MountOptions) (Handle, error) {
	panic(fmt.Sprintf(
		"not implemented: WinFsp 挂载（M2/M3 的 fs/winfsp 任务；本轮 T-01 仅预留 cgo 分区）drive=%s",
		opt.DriveLetter))
}

// Unmount 在 cgo 构建下尚未实现（同上）。
func Unmount(_ context.Context, driveLetter string) error {
	return model.E(model.CodeSysNotBuilt,
		"not implemented: WinFsp 卸载（M2/M3 的 fs/winfsp 任务），盘符 %s", driveLetter)
}
