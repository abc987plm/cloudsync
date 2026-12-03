//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// provider_nocgo.go —— 非 Windows 平台的 Provider 桩（保证 app 装配可编译）。
// 文件名沿用历史：它原先的标签是 `!windows || !cgo`，第二十四轮放开 cgo 门后
// Windows 在 CGO_ENABLED=0 下也有真实实现（provider.go），故收窄为 `!windows`。
package winfsp

import (
	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
)

// NewProvider 在 CGO_ENABLED=0 / 非 Windows 下恒返回 ErrNotBuilt。
func NewProvider(ProviderOptions) (fsapi.FsProvider, error) {
	return nil, model.ErrNotBuilt.WithMsg("当前构建不含 WinFsp FsProvider")
}
