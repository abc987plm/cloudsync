//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// hydration_other.go —— 非 Windows 水合/pin 桩（保 GOOS=linux 的 CGO_ENABLED=0 构建）。
package cfapi

// connectSyncRoot 非 Windows 恒定不可用。
func connectSyncRoot(_ string, _ *callbackContext) (uint64, error) {
	return 0, ErrProviderUnavailable
}

// disconnectSyncRoot 非 Windows 空操作。
func disconnectSyncRoot(_ uint64) error { return ErrProviderUnavailable }

// reportProgress 非 Windows 空操作。
func reportProgress(_, _ uint64, _ int64) error { return ErrProviderUnavailable }

// getPlaceholderPin 非 Windows 返回不支持。
func getPlaceholderPin(_ string) (int32, error) { return 0, ErrProviderUnavailable }

// setPlaceholderPin 非 Windows 返回不支持。
func setPlaceholderPin(_ string, _ int32) error { return ErrProviderUnavailable }

// revertPlaceholder 非 Windows 返回不支持。
func revertPlaceholder(_ string) error { return ErrProviderUnavailable }

// dehydratePlaceholder 非 Windows 返回不支持。
func dehydratePlaceholder(_ string, _, _ int64) error { return ErrProviderUnavailable }
