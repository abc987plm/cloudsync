//go:build windows && cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// driveletter_windows.go —— GetLogicalDrives 平台实现（M3 T-22）。
package mount

import "golang.org/x/sys/windows"

// logicalDrives 返回系统逻辑盘位掩码。
func logicalDrives() (uint32, error) { return windows.GetLogicalDrives() }
