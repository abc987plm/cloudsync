//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// binding_other.go —— 非 Windows 平台桩（保 GOOS=linux 编译；全部判定不可用）。
package cfapi

// LoadDLL 非 Windows 恒失败。
func LoadDLL() error { return ErrProviderUnavailable }

// RegisterSyncRoot 非 Windows 恒失败。
func RegisterSyncRoot(_ string, _ RegisterOptions) error { return ErrProviderUnavailable }

// TryRegisterSyncRoot 非 Windows 恒返回 E_ACCESSDENIED 形态失败。
func TryRegisterSyncRoot(_ string, _ RegisterOptions, _ uint32) uint32 {
	return HRCloudFileAccessDenied
}

// UnregisterSyncRoot 非 Windows 恒失败。
func UnregisterSyncRoot(_ string) error { return ErrProviderUnavailable }

// CreatePlaceholders 非 Windows 恒失败。
func CreatePlaceholders(_ string, _ []PlaceholderEntry) error { return ErrProviderUnavailable }

// NormalizeRootPath 非 Windows 仅做正斜杠统一。
func NormalizeRootPath(p string) string { return p }

// RealProvider 非 Windows 返回 nil（探测固定判不可用，生产不该走到原生路径）。
func RealProvider() Provider { return nil }
