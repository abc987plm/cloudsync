// SPDX-License-Identifier: AGPL-3.0-or-later
// pinstate.go —— 原生 CfAPI 的 pin / 脱水后端（M3 T-21）。
//
// 仅在 PlaceholderController.Effective()=="cfapi" 时由上层装配；
// 本文件不探测能力，不写 DB（DB 事实源由 hydrate.Manager 统一维护）。
package cfapi

import (
	"context"
	"os"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// CfapiPinBackend 是 pinstate.Backend 的原生实现。
type CfapiPinBackend struct{}

// Get 读 CfGetPlaceholderInfo(PinState)。
func (CfapiPinBackend) Get(ctx context.Context, ref pinstate.PathRef) (pinstate.State, error) {
	if ref.AbsPath == "" {
		return pinstate.State{}, model.E(model.CodeParamInvalid, "CfAPI pin 查询缺少本地路径")
	}
	st, err := getPlaceholderPin(ref.AbsPath)
	if err != nil {
		return pinstate.State{}, model.Wrap(model.CodeSysInternal, err,
			"CfGetPlaceholderInfo 失败: %s", ref.AbsPath)
	}
	return pinstate.State{
		Pinned: st == pinStatePinned, ExpireAtMs: 0, Source: "cfapi",
	}, nil
}

// Set 调 CfSetPinState（PINNED/UNPINNED）；到期时刻只写 DB，CfAPI 无此概念。
func (CfapiPinBackend) Set(ctx context.Context, ref pinstate.PathRef, s pinstate.State) error {
	if ref.AbsPath == "" {
		return model.E(model.CodeParamInvalid, "CfAPI pin 设置缺少本地路径")
	}
	target := pinStateUnpinned
	if s.Pinned {
		target = pinStatePinned
	}
	if err := setPlaceholderPin(ref.AbsPath, target); err != nil {
		return model.Wrap(model.CodeSysInternal, err, "CfSetPinState 失败: %s", ref.AbsPath)
	}
	return nil
}

// Clear 解除原生 pin（CfSetPinState UNPINNED）。
func (CfapiPinBackend) Clear(ctx context.Context, ref pinstate.PathRef) error {
	return CfapiPinBackend{}.Set(ctx, ref, pinstate.State{Source: "cfapi"})
}

// Dehydrate 原生脱水：CfRevertPlaceholder + CfUpdatePlaceholder(DEHYDRATE)。
// 返回 freed 是本地逻辑大小（真机应以实际物理占用复核）。
func Dehydrate(ctx context.Context, absPath string, size, mtimeMs int64) (int64, error) {
	if absPath == "" {
		return 0, model.E(model.CodeParamInvalid, "原生脱水缺少本地路径")
	}
	st, err := fileSize(absPath)
	if err != nil {
		return 0, err
	}
	if err := revertPlaceholder(absPath); err != nil {
		return 0, model.Wrap(model.CodeSysInternal, err, "CfRevertPlaceholder 失败: %s", absPath)
	}
	if err := dehydratePlaceholder(absPath, size, mtimeMs); err != nil {
		return 0, model.Wrap(model.CodeSysInternal, err, "CfUpdatePlaceholder 失败: %s", absPath)
	}
	return st, nil
}

// fileSize 用 os.Stat 取逻辑大小（跨平台；不解读 CfAPI 私有字段）。
func fileSize(absPath string) (int64, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "读取文件大小失败: %s", absPath)
	}
	return info.Size(), nil
}

// compile-time assertion
var _ pinstate.Backend = CfapiPinBackend{}
