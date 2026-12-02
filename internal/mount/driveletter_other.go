//go:build !windows || !cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// driveletter_other.go —— 非 Windows 的盘符桩：只认为 C: 存在，便于逻辑测试。
package mount

// logicalDrives 返回只有 C: 的掩码。
func logicalDrives() (uint32, error) { return 1 << 2, nil }
