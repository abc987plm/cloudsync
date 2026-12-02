// SPDX-License-Identifier: AGPL-3.0-or-later
// dehydrate.go —— L1 稀疏占位脱水（M3 T-21）。
//
// 路径：删除已水合内容 → CreateSparse 复写稀疏占位（逻辑大小不变、物理 0、
// FILE_ATTRIBUTE_OFFLINE）。**绝不触发上传**：这个函数只改本地形态。
// 已知边界：非 Shell 进程正在读该文件时，删除/重建会失败并返回明确错误，
// 不会静默留下半水合文件。
package l1

import (
	"context"
	"os"

	"github.com/cloudsync/drive/internal/model"
)

// DehydrateFn 可注入的稀疏重建函数（生产 = CreateSparse）。
type DehydrateFn func(path string, size, mtimeMs int64) error

// Dehydrate 把 absPath 恢复为 L1 稀疏占位，返回释放的逻辑字节数。
func Dehydrate(ctx context.Context, absPath string, size, mtimeMs int64,
	recreate DehydrateFn) (int64, error) {

	if absPath == "" {
		return 0, model.E(model.CodeParamInvalid, "L1 脱水缺少本地路径")
	}
	if size < 0 {
		return 0, model.E(model.CodeParamInvalid, "L1 脱水大小不得为负")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "脱水前读取占位文件失败: %s", absPath)
	}
	freed := info.Size()
	if err := os.Remove(absPath); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "删除已水合内容失败: %s", absPath)
	}
	if recreate == nil {
		recreate = CreateSparse
	}
	mtime := mtimeMs
	if mtime <= 0 {
		mtime = info.ModTime().UnixMilli() // Unix 毫秒，禁止秒
	}
	if err := recreate(absPath, size, mtime); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "重建稀疏占位失败: %s", absPath)
	}
	return freed, nil
}
