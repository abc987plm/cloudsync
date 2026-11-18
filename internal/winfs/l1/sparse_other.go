//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// sparse_other.go —— 非 Windows 稀疏占位桩（保 GOOS=linux 编译）。
package l1

import "errors"

// ErrNotSupported 非 Windows 平台不支持 L1 稀疏占位。
var ErrNotSupported = errors.New("l1: 本平台不支持稀疏占位（Windows NTFS 专属）")

// SparseInfo 非 Windows 平台零值。
type SparseInfo struct{}

// CreateSparse 非 Windows 恒失败。
func CreateSparse(_ string, _, _ int64) error { return ErrNotSupported }

// InspectSparse 非 Windows 恒失败。
func InspectSparse(_ string) (SparseInfo, error) { return SparseInfo{}, ErrNotSupported }
