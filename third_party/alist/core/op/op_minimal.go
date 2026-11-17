// SPDX-License-Identifier: AGPL-3.0-or-later
// 新增：op 最小裁剪（见 PROVENANCE.yaml kind: minimal_op）
//
// 上游 internal/op 的 setting.go / storage.go 依赖 internal/db（gorm + sqlite），
// 而 189/189pc 驱动只用到其中 3 个符号：RegisterDriver（driver.go，已保留）、
// GetSettingItemByKey 与 MustSaveDriverStorage。本项目不使用 alist 的 settings 表
// 与 storage 落库（storage 配置由 alistadapter/storage.go 在内存合成），因此：
//   - GetSettingItemByKey 从 alistadapter 注入的内存 map 读取（未命中返回 NotFound，
//     上游语义一致：setting 未配置时同样走 default 值）；
//   - MustSaveDriverStorage 为 no-op（上游行为是把驱动的 Addition 写回 DB，
//     本项目账号配置由自家 store 承载，回写无意义）。
//
// 上游若在后续版本把这两个符号挪进非 db 依赖的文件，同步脚本应删除本文件
// 并恢复上游实现（见 PROVENANCE.yaml 的 minimal_op 条目）。
package op

import (
	"fmt"
	"sync"

	"github.com/cloudsync/drive/third_party/alist/core/model"
)

// settingItems 是驱动可读的设置项内存快照（alistadapter/conf.go 在 Freeze 时注入）。
// 上游语义：GetSettingItemByKey 未命中返回 NotFound，调用方（setting.GetStr 等）
// 回落到 key 的 default 值。
var (
	settingMu    sync.RWMutex
	settingItems = map[string]model.SettingItem{}
)

// SetSettingItems 注入/替换设置项快照（仅 alistadapter/conf.go 调用一次）。
func SetSettingItems(items []model.SettingItem) {
	settingMu.Lock()
	defer settingMu.Unlock()
	settingItems = make(map[string]model.SettingItem, len(items))
	for _, it := range items {
		settingItems[it.Key] = it
	}
}

// GetSettingItemByKey 按 key 读取设置项（上游 setting.go 同名函数的最小实现，
// 签名与上游一致：返回 *model.SettingItem，未命中返回 (nil, err)）。
func GetSettingItemByKey(key string) (*model.SettingItem, error) {
	settingMu.RLock()
	defer settingMu.RUnlock()
	it, ok := settingItems[key]
	if !ok {
		return nil, fmt.Errorf("no setting item named: %s", key)
	}
	v := it
	return &v, nil
}

// MustSaveDriverStorage 保存驱动的 Addition 到存储（上游 storage.go 同名函数的最小实现）。
// 本项目不从 alist 侧持久化驱动配置，恒为 no-op。
func MustSaveDriverStorage(_ any) {}
