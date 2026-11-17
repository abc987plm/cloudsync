// SPDX-License-Identifier: AGPL-3.0-or-later
// Package alistadapter 把 vendored alist 驱动（third_party/alist）适配成本项目的
// driver.Driver v2 契约。本包是**唯一允许 import third_party/alist 的包**
// （SDD §3.8.1；CI 用 go list -deps 反向校验）。
//
// 本文件承载 conf 单例治理（SDD §3.9 三层防线）：
//   - L1 Freeze：sync.Once 把本项目实际消费的两个字段（TempDir / TlsInsecureSkipVerify）
//     注入 alist 的全局 conf.Conf，此后不再变化；
//   - L2 禁写守护：本包不暴露任何修改 conf 的入口（FreezeConf 之后的调用只是读快照）；
//   - L3 每账号注入：alist 派生驱动不支持每账号独立代理/TLS 配置
//     （Capability.PerAccountProxy=false），账号级网络策略走上层 httpclient 下载通道。
package alistadapter

import (
	"os"
	"sync"

	alistconf "github.com/cloudsync/drive/third_party/alist/core/conf"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	alistop "github.com/cloudsync/drive/third_party/alist/core/op"
)

// ConfSnapshot 是 Freeze 后的配置快照（诊断/UI 展示用）。
type ConfSnapshot struct {
	// TempDir 是 alist 驱动落临时文件的目录（CacheFullInTempFile 等消费）。
	TempDir string
	// TlsInsecureSkipVerify 是全局 TLS 校验开关（base.Client 消费；默认 false）。
	TlsInsecureSkipVerify bool
}

var (
	confOnce sync.Once
	frozen   ConfSnapshot
)

// FreezeConf 把配置注入 alist 的全局 conf 单例（幂等）。
//
// 首次调用生效；后续任何调用的参数被忽略，只返回首次快照 —— 这是 L2 禁写
// 守护的实现方式：不让"第二个账号的配置"悄悄覆盖全局单例。
// 注入的 Config 只填实测被消费的字段，其余保持零值（conf 冻结，见 PROVENANCE.yaml）。
func FreezeConf(tempDir string, tlsInsecure bool) ConfSnapshot {
	confOnce.Do(func() {
		frozen = ConfSnapshot{TempDir: tempDir, TlsInsecureSkipVerify: tlsInsecure}
		alistconf.Conf = &alistconf.Config{
			TempDir:               tempDir,
			TlsInsecureSkipVerify: tlsInsecure,
		}
	})
	return frozen
}

// FrozenConf 返回当前快照（未 Freeze 过时返回零值）。
func FrozenConf() ConfSnapshot { return frozen }

// DefaultTempDir 返回默认临时目录（优先环境变量 TEMP/TMP，由 os.TempDir 决定）。
func DefaultTempDir() string { return os.TempDir() }

// InjectSettingItems 把设置项注入 op 的内存 map（op_minimal 的消费面）。
//
// 注入时机：进程启动后、任何驱动 Init 之前（setting.GetStr/GetInt/GetBool
// 读取的是这份快照）。重复调用会整体替换 —— 调用方保证只调一次。
func InjectSettingItems(items []alistmodel.SettingItem) {
	alistop.SetSettingItems(items)
}
