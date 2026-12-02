//go:build windows && cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// mount_windows.go —— Windows+cgo 下的真实宿主工厂与 WinFsp 安装探测。
package mount

import (
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/cloudsync/drive/internal/fs/winfsp"
)

// hostBuilt 表示当前构建包含 WinFsp 挂载能力。
const hostBuilt = true

func init() { platformWinFspProbe = queryWinFspInstalled }

// defaultHostFactory 把平台中立参数转成 fs/winfsp.HostOptions。
func defaultHostFactory(opt fsHostOptions) (Host, error) {
	return winfsp.NewHost(winfsp.HostOptions{
		DriveLetter: opt.DriveLetter, VolumeLabel: opt.VolumeLabel,
		CacheRoot: opt.CacheRoot, AccountID: opt.AccountID,
		CloudRelPath: opt.CloudRelPath, ReadOnly: opt.ReadOnly,
		Threads: opt.Threads, Provider: opt.Provider,
	})
}

// queryWinFspInstalled 查注册表安装信息并验证 winfsp.dll 可加载。
func queryWinFspInstalled() (bool, string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\WinFsp`, registry.QUERY_VALUE)
	if err != nil {
		return false, "", nil // 未安装不是错误，交给 424 错误面表达
	}
	defer func() { _ = key.Close() }()
	version, _, vErr := key.GetStringValue("Version")
	if vErr != nil {
		version = "unknown"
	}
	if _, err := windows.LoadDLL("winfsp.dll"); err != nil {
		return false, version, nil
	}
	return true, version, nil
}
