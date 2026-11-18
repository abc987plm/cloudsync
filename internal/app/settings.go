// SPDX-License-Identifier: AGPL-3.0-or-later
// settings.go —— /settings 后端（api.SettingsBackend 实现，包一层占位控制器）。
package app

import (
	"context"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/config"
	"github.com/cloudsync/drive/internal/model"
)

// settingsBackend 是占位面设置的 app 侧实现（api 不依赖 config 的依赖倒置）。
type settingsBackend struct {
	ctl *PlaceholderController
}

// newSettingsBackend 构造。
func newSettingsBackend(ctl *PlaceholderController) *settingsBackend {
	return &settingsBackend{ctl: ctl}
}

// Items 返回全量设置项（T-19 占位面）。
func (s *settingsBackend) Items(_ context.Context) ([]api.SettingItem, error) {
	if s.ctl == nil {
		return nil, model.E(model.CodeSysInternal, "占位控制器未装配")
	}
	ph := s.ctl.Snapshot()
	return []api.SettingItem{
		{
			Key:     api.SettingKeyPlaceholderMode,
			Value:   ph.Mode,
			Type:    "enum",
			Default: config.DefaultPlaceholderMode,
			Enum: []string{
				config.PlaceholderModeAuto,
				config.PlaceholderModeCFAPI,
				config.PlaceholderModeL1,
				config.PlaceholderModeWinFspJunction,
			},
			Description: "占位引擎模式：auto=启动探测自适应；cfapi/l1=强制；winfsp_junction=L2 兜底。切换即时生效（影响新会话）。",
			Scope:       "global",
		},
		{
			Key:         api.SettingKeyPlaceholderEff,
			Value:       s.ctl.Effective(),
			Type:        "string",
			Description: "当前实际生效路径（auto 模式下由最近探测决定）。",
			Scope:       "global",
		},
		{
			Key:         api.SettingKeyPlaceholderProbe,
			Value:       ph.Probe,
			Type:        "json",
			Description: "最近一次 CfAPI 能力探测结果（available/at/hresult/mode/reason）。",
			Scope:       "global",
		},
	}, nil
}

// Patch 应用补丁。已知键：placeholder.mode、placeholder.probe.reprobe。
// 未知键静默忽略（向前兼容，openapi PATCH body 为 additionalProperties）。
func (s *settingsBackend) Patch(ctx context.Context, patch map[string]any) (
	map[string]any, []string, error) {

	if s.ctl == nil {
		return nil, nil, model.E(model.CodeSysInternal, "占位控制器未装配")
	}
	applied := map[string]any{}
	for k, v := range patch {
		switch k {
		case api.SettingKeyPlaceholderMode:
			mode, ok := v.(string)
			if !ok {
				return nil, nil, model.E(model.CodeParamInvalid, "%s 必须是字符串", k)
			}
			eff, err := s.ctl.PatchMode(ctx, mode)
			if err != nil {
				return nil, nil, err
			}
			applied[k] = eff // 回显生效引擎（切换即时生效）
		case api.SettingKeyPlaceholderRetry:
			b, ok := v.(bool)
			if !ok || !b {
				return nil, nil, model.E(model.CodeParamInvalid, "%s 必须为 true", k)
			}
			applied[k] = s.ctl.Reprobe(ctx) // 回显新探测结论
		default:
			// 未知键忽略
		}
	}
	// 占位面切换即时生效（仅影响新会话路径选择），无重启项。
	return applied, []string{}, nil
}
