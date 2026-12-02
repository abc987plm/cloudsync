//go:build !windows || !cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// provider_nocgo.go —— 非 cgo 构建的 Provider 桩（保证 app 装配可编译）。
package winfsp

import (
	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
)

// NewProvider 在 CGO_ENABLED=0 / 非 Windows 下恒返回 ErrNotBuilt。
func NewProvider(ProviderOptions) (fsapi.FsProvider, error) {
	return nil, model.ErrNotBuilt.WithMsg("当前构建不含 WinFsp FsProvider")
}
