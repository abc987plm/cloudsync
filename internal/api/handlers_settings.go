// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_settings.go —— GET/PATCH /settings（openapi §12.2 settings 组）。
//
// T-19 切换面：placeholder.mode（auto/cfapi/l1/winfsp_junction）+
// placeholder.probe（最近探测快照）+ placeholder.probe.reprobe（手动重探）。
// 模式切换即时生效（影响新会话的路径选择，不改动已有同步盘文件与索引），
// restartRequired 恒为空。后端由 app 注入（SettingsBackend），api 不依赖 config。
package api

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/cloudsync/drive/internal/model"
)

// SettingItem 是 openapi SettingItem 的响应体。
type SettingItem struct {
	Key             string   `json:"key"`
	Value           any      `json:"value"`
	Type            string   `json:"type"` // int|bool|string|enum|json
	Default         any      `json:"default,omitempty"`
	Enum            []string `json:"enum,omitempty"`
	Description     string   `json:"description,omitempty"`
	RequiresRestart bool     `json:"requiresRestart"`
	Scope           string   `json:"scope,omitempty"`
}

// SettingsBackend 是 /settings 的后端（app 注入实现，避免 api→config 依赖）。
type SettingsBackend interface {
	// Items 返回全量设置项（含默认值/取值范围/是否需重启）。
	Items(ctx context.Context) ([]SettingItem, error)
	// Patch 应用补丁，返回生效回显与需重启项。
	Patch(ctx context.Context, patch map[string]any) (applied map[string]any, restartRequired []string, err error)
}

// 设置项键名（T-19 占位面）。
const (
	SettingKeyPlaceholderMode  = "placeholder.mode"
	SettingKeyPlaceholderEff   = "placeholder.effective"
	SettingKeyPlaceholderProbe = "placeholder.probe"
	SettingKeyPlaceholderRetry = "placeholder.probe.reprobe"
	// SettingKeyInlineDownloadMaxMB 是 L1 阈值预下载上限（MB，默认 20，P0 十三轮）：
	// cloud_only 文件 ≤ 阈值 → 直接排队下载（不占位，双击可开）；> 阈值 → 保留占位。
	SettingKeyInlineDownloadMaxMB = "sync.l1.inline_download_max_mb"
	// SettingKeyUnbindPurgeLocal 是解绑时清空本地目录开关（P0 十五轮，默认 true）。
	SettingKeyUnbindPurgeLocal = "sync.unbind_purge_local"
	// SettingKeyRestoreTrashOnRebind 是"重绑同一云盘路径时恢复回收站快照"
	// 开关（P0 十七轮，默认 true）。关闭后重绑不动 .cloudsync-trash。
	SettingKeyRestoreTrashOnRebind = "sync.restore_trash_on_rebind"
	// SettingKeyPollIntervalSec 是全局同步周期（秒，P0 十六轮，默认 300）：
	// 建盘时未显式指定 pollInterval 的同步盘按该值周期对账（云端变化收敛；
	// 本地变化仍走 USN 实时通道）。改设置即时生效（调度器每轮重读）。
	SettingKeyPollIntervalSec = "sync.poll_interval_sec"
)

// DefaultInlineDownloadMaxMB 是阈值默认值（20MB）。
const DefaultInlineDownloadMaxMB = 20

// 全局同步周期（sync.poll_interval_sec）的取值范围与默认值。
//
// 下限 10s：低于此值周期对账会与实时通道打架（云端 List 风暴）；
// 上限 3600s：再长就等于"关闭云端收敛"。越界一律按默认处理（不报错）。
const (
	// MinPollIntervalSec 是允许的最小同步周期（秒）。
	MinPollIntervalSec = 10
	// MaxPollIntervalSec 是允许的最大同步周期（秒）。
	MaxPollIntervalSec = 3600
	// SettingDefaultPollIntervalSec 是设置项 sync.poll_interval_sec 的默认值
	// （90 秒，P0 十七轮用户裁决）。注意：它与 model.DefaultPollIntervalSec
	// （300s，DB/模型层旧默认）**不是同一个东西**——后者是历史常量，多处引用
	// 与测试断言依赖它，本次刻意不改；90 只用于"设置项未设置/非法"时的回落。
	SettingDefaultPollIntervalSec = 90
)

// handleGetSettings 实现 GET /settings：全量设置。
func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	if s.opt.Settings == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "settings 未装配"))
		return
	}
	items, err := s.opt.Settings.Items(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]any{"items": items})
}

// handlePatchSettings 实现 PATCH /settings：修改设置（返回生效回显与需重启项）。
func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	if s.opt.Settings == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "settings 未装配"))
		return
	}
	var patch map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&patch); err != nil {
		WriteError(w, r, model.E(model.CodeParamInvalid, "请求体不是合法 JSON 对象: %v", err))
		return
	}
	applied, restart, err := s.opt.Settings.Patch(r.Context(), patch)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// 只记键名（settings 可能含代理/路径等敏感值，绝不落值）。
	// 一个键都没生效时不写审计：空补丁/全是未知键不是"用户改了设置"，
	// 写一行 target="" 的空记录只会让审计表里长出无法解释的行。
	if keys := auditChangedKeys(applied); keys != "" {
		s.auditWrite(r, model.AuditSettingsUpdate, keys, "")
	}
	WriteOK(w, r, map[string]any{"applied": applied, "restartRequired": restart})
}
