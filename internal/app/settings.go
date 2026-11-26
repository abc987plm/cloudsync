// SPDX-License-Identifier: AGPL-3.0-or-later
// settings.go —— /settings 后端（api.SettingsBackend 实现，包一层占位控制器）。
package app

import (
	"context"
	"log/slog"
	"strconv"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/config"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// settingsBackend 是占位面设置的 app 侧实现（api 不依赖 config 的依赖倒置）。
type settingsBackend struct {
	ctl *PlaceholderController
	// store 用于持久化 KV 类设置（如 L1 阈值预下载，P0 十三轮）。
	store store.Store
	// logger 记录设置项的容错回落（越界/非法值按默认处理时必须留痕）。
	logger *slog.Logger
}

// newSettingsBackend 构造。
func newSettingsBackend(ctl *PlaceholderController, st store.Store, logger *slog.Logger) *settingsBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &settingsBackend{ctl: ctl, store: st, logger: logger}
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
			Key:         api.SettingKeyUnbindPurgeLocal,
			Value:       s.unbindPurge(context.Background()),
			Type:        "bool",
			Default:     true,
			Description: "解绑同步盘时清空本地目录：受管文件删除、未跟踪文件移入 .cloudsync-trash、仅删空目录。关闭则解绑只删索引不碰本地。仅解绑触发；网络中断/认证失效/账号删除一律不清理。",
			Scope:       "global",
		},
		{
			Key:         api.SettingKeyInlineDownloadMaxMB,
			Value:       s.inlineMaxMB(context.Background()),
			Type:        "int",
			Default:     api.DefaultInlineDownloadMaxMB,
			Description: "L1 占位模式下按大小阈值预下载：≤ 该值（MB）的云端文件对账后直接下载（双击即可打开）；更大文件保持占位并需手动下载。0 = 全部占位。",
			Scope:       "global",
		},
		{
			Key:         api.SettingKeyRestoreTrashOnRebind,
			Value:       s.restoreTrashOnRebind(context.Background()),
			Type:        "bool",
			Default:     true,
			Description: "重绑同步盘时自动恢复回收站快照：仅当重绑到**同一云盘路径且同一账号**时，把上次解绑时移入 .cloudsync-trash 的未跟踪文件放回并随对账上传；云盘路径/账号不同一律不恢复（防数据污染）。关闭则该目录原地保留。",
			Scope:       "global",
		},
		{
			Key:         api.SettingKeyPollIntervalSec,
			Value:       s.pollIntervalSec(context.Background()),
			Type:        "int",
			Default:     api.SettingDefaultPollIntervalSec,
			Description: "全局同步周期（秒）：未单独指定 pollInterval 的同步盘按该周期与云端对账（本地变更另有实时监听，不受影响）。允许 10~3600，默认 90；越界按默认值处理。",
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
		case api.SettingKeyUnbindPurgeLocal:
			b, ok := v.(bool)
			if !ok {
				return nil, nil, model.E(model.CodeParamInvalid, "%s 必须是布尔值", k)
			}
			if s.store == nil || s.store.Settings() == nil {
				return nil, nil, model.E(model.CodeSysInternal, "settings 存储未装配")
			}
			if err := s.store.Settings().Set(ctx, k, "global", strconv.FormatBool(b)); err != nil {
				return nil, nil, err
			}
			applied[k] = b
		case api.SettingKeyInlineDownloadMaxMB:
			// JSON 数字解码为 float64；接受正整数（MB），0 = 关闭阈值预下载。
			n, ok := toIntValue(v)
			if !ok || n < 0 || n > 1024*1024 {
				return nil, nil, model.E(model.CodeParamInvalid,
					"%s 必须是 0~1048576 的整数（MB）", k)
			}
			if s.store == nil || s.store.Settings() == nil {
				return nil, nil, model.E(model.CodeSysInternal, "settings 存储未装配")
			}
			if err := s.store.Settings().Set(ctx, k, "global", strconv.Itoa(n)); err != nil {
				return nil, nil, err
			}
			applied[k] = n
		case api.SettingKeyPlaceholderRetry:
			b, ok := v.(bool)
			if !ok || !b {
				return nil, nil, model.E(model.CodeParamInvalid, "%s 必须为 true", k)
			}
			applied[k] = s.ctl.Reprobe(ctx) // 回显新探测结论
		case api.SettingKeyRestoreTrashOnRebind:
			// 重绑恢复开关（P0 十七轮）：KV 持久化，重绑时读（默认 true）。
			b, ok := v.(bool)
			if !ok {
				return nil, nil, model.E(model.CodeParamInvalid, "%s 必须是布尔值", k)
			}
			if s.store == nil || s.store.Settings() == nil {
				return nil, nil, model.E(model.CodeSysInternal, "settings 存储未装配")
			}
			if err := s.store.Settings().Set(ctx, k, "global", strconv.FormatBool(b)); err != nil {
				return nil, nil, err
			}
			applied[k] = b
		case api.SettingKeyPollIntervalSec:
			// 全局同步周期（秒）：必须是整数；越界（10~3600）按默认值保存并留痕，
			// 不让一个笔误把云端收敛彻底关掉（默认 90s 始终可用）。
			n, ok := toIntValue(v)
			if !ok {
				return nil, nil, model.E(model.CodeParamInvalid, "%s 必须是整数（秒）", k)
			}
			eff := n
			if n < api.MinPollIntervalSec || n > api.MaxPollIntervalSec {
				s.logger.Warn("settings.poll_interval.out_of_range",
					"key", k, "value", n,
					"min", api.MinPollIntervalSec, "max", api.MaxPollIntervalSec,
					"fallback", api.SettingDefaultPollIntervalSec)
				eff = api.SettingDefaultPollIntervalSec
			}
			if s.store == nil || s.store.Settings() == nil {
				return nil, nil, model.E(model.CodeSysInternal, "settings 存储未装配")
			}
			if err := s.store.Settings().Set(ctx, k, "global", strconv.Itoa(eff)); err != nil {
				return nil, nil, err
			}
			applied[k] = eff
		default:
			// 未知键忽略
		}
	}
	// 占位面切换即时生效（仅影响新会话路径选择），无重启项。
	return applied, []string{}, nil
}

// inlineMaxMB 读取阈值设置（未设置返回默认值）。
func (s *settingsBackend) inlineMaxMB(ctx context.Context) int {
	if s.store == nil || s.store.Settings() == nil {
		return api.DefaultInlineDownloadMaxMB
	}
	v, err := s.store.Settings().Get(ctx, api.SettingKeyInlineDownloadMaxMB, "global")
	if err != nil || v == "" {
		return api.DefaultInlineDownloadMaxMB
	}
	n, perr := strconv.Atoi(v)
	if perr != nil || n < 0 {
		return api.DefaultInlineDownloadMaxMB
	}
	return n
}

// pollIntervalSec 读取全局同步周期（秒；未设置/非法/越界返回默认 90）。
func (s *settingsBackend) pollIntervalSec(ctx context.Context) int {
	if s.store == nil || s.store.Settings() == nil {
		return api.SettingDefaultPollIntervalSec
	}
	v, err := s.store.Settings().Get(ctx, api.SettingKeyPollIntervalSec, "global")
	if err != nil || v == "" {
		return api.SettingDefaultPollIntervalSec
	}
	n, perr := strconv.Atoi(v)
	if perr != nil {
		s.logger.Warn("settings.poll_interval.invalid",
			"key", api.SettingKeyPollIntervalSec, "value", v, "err", perr.Error(),
			"fallback", api.SettingDefaultPollIntervalSec)
		return api.SettingDefaultPollIntervalSec
	}
	if n < api.MinPollIntervalSec || n > api.MaxPollIntervalSec {
		s.logger.Warn("settings.poll_interval.out_of_range",
			"key", api.SettingKeyPollIntervalSec, "value", n,
			"min", api.MinPollIntervalSec, "max", api.MaxPollIntervalSec,
			"fallback", api.SettingDefaultPollIntervalSec)
		return api.SettingDefaultPollIntervalSec
	}
	return n
}

// toIntValue 把 JSON 数字/字符串统一成 int（PATCH body 来自任意客户端）。
func toIntValue(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n != float64(int64(n)) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	case string:
		i, err := strconv.Atoi(n)
		if err != nil {
			return 0, false
		}
		return i, true
	}
	return 0, false
}

// restoreTrashOnRebind 读取"重绑恢复回收站快照"开关（默认 true）。
func (s *settingsBackend) restoreTrashOnRebind(ctx context.Context) bool {
	if s.store == nil || s.store.Settings() == nil {
		return true
	}
	v, err := s.store.Settings().Get(ctx, api.SettingKeyRestoreTrashOnRebind, "global")
	if err != nil || v == "" {
		return true
	}
	b, perr := strconv.ParseBool(v)
	if perr != nil {
		return true
	}
	return b
}

// unbindPurge 读取解绑清理开关（默认 true）。
func (s *settingsBackend) unbindPurge(ctx context.Context) bool {
	if s.store == nil || s.store.Settings() == nil {
		return true
	}
	v, err := s.store.Settings().Get(ctx, api.SettingKeyUnbindPurgeLocal, "global")
	if err != nil || v == "" {
		return true
	}
	b, perr := strconv.ParseBool(v)
	if perr != nil {
		return true
	}
	return b
}
