//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// provider_windows.go —— 生产 Provider（原生 CfAPI 占位引擎的真实绑定实现）。
package cfapi

// realProvider 是 Provider 接口的 syscall 实现。
type realProvider struct{}

// RealProvider 返回生产绑定（Windows）；配合 Available() 判定绑定层可用性。
func RealProvider() Provider { return realProvider{} }

func (realProvider) Available() bool { return true }

func (realProvider) RegisterSyncRoot(rootPath string, o RegisterOptions) error {
	return RegisterSyncRoot(rootPath, o)
}

func (realProvider) UnregisterSyncRoot(rootPath string) error {
	return UnregisterSyncRoot(rootPath)
}

func (realProvider) CreatePlaceholders(rootPath string, entries []PlaceholderEntry) error {
	return CreatePlaceholders(rootPath, entries)
}
