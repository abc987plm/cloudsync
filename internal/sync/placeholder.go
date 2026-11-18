// SPDX-License-Identifier: AGPL-3.0-or-later
// placeholder.go —— 对账期占位创建钩子（T-19 占位双实现的注入点）。
//
// 分层：sync 不 import 任何 winfs 实现；生产由 app/api 按「运行时自适应」
// 决策注入 l1.Creator（降级 L1 稀疏）或 cfapi.Creator（原生占位）；
// nil = M2 形态（云端独有文件本地不出现）。
package sync

import "github.com/cloudsync/drive/internal/model"

// PlaceholderCreator 为仅云端条目建本地占位（L1 稀疏 / 原生 CfAPI）。
// 实现必须幂等：目标已存在时跳过，绝不覆盖用户内容。
type PlaceholderCreator interface {
	// CreateFilePlaceholder 为仅云端文件建占位（含父目录树）。
	CreateFilePlaceholder(root model.SyncRoot, rel string, size, mtimeMs int64) error
	// CreateDirPlaceholder 为仅云端目录建本地目录树。
	CreateDirPlaceholder(root model.SyncRoot, rel string) error
}
