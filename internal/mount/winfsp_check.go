// SPDX-License-Identifier: AGPL-3.0-or-later
// winfsp_check.go —— WinFsp 安装检测的平台中立门面（M3 T-22）。
//
// 探测结果同时喂给 /system/info 的 winfsp 段与 424 SYS_WINFSP_MISSING 错误面。
// 真正的注册表/DLL 查询由 mount_windows.go 注入，无 cgo 平台恒判未安装。
package mount

import (
	"context"
	"log/slog"

	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// WinFspProbe 是安装检测函数签名。
type WinFspProbe func() (installed bool, version string, err error)

// platformWinFspProbe 由 build tag 文件在 init 中绑定（避免平台中立文件 import syscall）。
var platformWinFspProbe WinFspProbe

// checkerImpl 实现 WinFspChecker。
type checkerImpl struct{ fn WinFspProbe }

// Installed 实现 WinFspChecker。
func (c checkerImpl) Installed() (bool, string, error) {
	if c.fn == nil {
		return false, "", nil
	}
	return c.fn()
}

// NewWinFspChecker 构造检查器（测试可注入假探测）。
func NewWinFspChecker(fn WinFspProbe) WinFspChecker { return checkerImpl{fn: fn} }

// CheckInstalled 返回安装状态（供 /system/info）。
func CheckInstalled() (bool, string, error) {
	fn := platformWinFspProbe
	if fn == nil {
		return false, "", nil
	}
	return fn()
}

// NewDefaultManager 用平台默认 factory/checker 构造管理器。
func NewDefaultManager(st store.MountStore, cacheRoot string,
	providerFor func(m *model.Mount) fsapi.FsProvider,
	purgeCache func(ctx context.Context, m *model.Mount) error,
	log *slog.Logger) (*Manager, error) {

	return NewManager(ManagerOptions{
		Store: st, Factory: defaultHostFactory,
		Checker: NewWinFspChecker(platformWinFspProbe), Built: hostBuilt,
		CacheRoot: cacheRoot, ProviderFor: providerFor, PurgeCache: purgeCache, Logger: log,
	})
}
