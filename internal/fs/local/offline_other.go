//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// offline_other.go —— 非 Windows 平台无离线属性语义，恒 false。
package local

// offlineAttr 非 Windows 恒 false（占位识别仅 Windows L1 路径需要）。
func offlineAttr(string) bool { return false }

// IsOffline 非 Windows 恒 false（与 offlineAttr 同口径）。
func IsOffline(string) bool { return false }
