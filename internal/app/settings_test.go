// SPDX-License-Identifier: AGPL-3.0-or-later
// settings_test.go —— /settings 后端的 KV 类设置往返（P0 十六轮：
// 全局同步周期 sync.poll_interval_sec）。
package app

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/config"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// newSettingsTestBackend 构造带真 sqlite 的 settings 后端（不启 HTTP）。
func newSettingsTestBackend(t *testing.T) (*settingsBackend, store.Store) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctl := NewPlaceholderController(config.Placeholder{}, "", "test-provider", nil)
	backend := newSettingsBackend(ctl, db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return backend, db
}

// settingItem 在 Items 结果里按键取项。
func settingItem(t *testing.T, items []api.SettingItem, key string) api.SettingItem {
	t.Helper()
	for _, it := range items {
		if it.Key == key {
			return it
		}
	}
	t.Fatalf("设置项缺失: %s", key)
	return api.SettingItem{}
}

// TestPollIntervalSettingRoundTrip 全局同步周期：默认值 → PATCH 往返 →
// 越界按默认保存 → Items 回显与落库一致。
func TestPollIntervalSettingRoundTrip(t *testing.T) {
	ctx := context.Background()
	backend, db := newSettingsTestBackend(t)

	// ① 未设置：Items 回显默认 90（int 类型、global 域）。
	// 同时锁死用户裁决：设置默认 90，而 model.DefaultPollIntervalSec 保持 300。
	if api.SettingDefaultPollIntervalSec != 90 {
		t.Fatalf("设置项默认应为 90（用户裁决），got %d", api.SettingDefaultPollIntervalSec)
	}
	if model.DefaultPollIntervalSec != 300 {
		t.Fatalf("model.DefaultPollIntervalSec 不应被改动（应保持 300），got %d",
			model.DefaultPollIntervalSec)
	}
	items, err := backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}
	item := settingItem(t, items, api.SettingKeyPollIntervalSec)
	if item.Type != "int" || item.Scope != "global" {
		t.Fatalf("设置项元数据不符: type=%s scope=%s", item.Type, item.Scope)
	}
	if v, ok := item.Value.(int); !ok || v != api.SettingDefaultPollIntervalSec {
		t.Fatalf("默认值应为 %d，got %#v", api.SettingDefaultPollIntervalSec, item.Value)
	}
	if d, ok := item.Default.(int); !ok || d != api.SettingDefaultPollIntervalSec {
		t.Fatalf("Default 字段应为 %d，got %#v", api.SettingDefaultPollIntervalSec, item.Default)
	}

	// ② PATCH 合法值 → 回显生效 + 落库。
	applied, restart, err := backend.Patch(ctx, map[string]any{
		api.SettingKeyPollIntervalSec: float64(120), // JSON 数字解码形态
	})
	if err != nil {
		t.Fatalf("PATCH 失败: %v", err)
	}
	if v, ok := applied[api.SettingKeyPollIntervalSec].(int); !ok || v != 120 {
		t.Fatalf("applied 应回显 120，got %#v", applied[api.SettingKeyPollIntervalSec])
	}
	if len(restart) != 0 {
		t.Fatalf("同步周期热生效，不应要求重启: %v", restart)
	}
	raw, err := db.Settings().Get(ctx, api.SettingKeyPollIntervalSec, "global")
	if err != nil || raw != "120" {
		t.Fatalf("落库值应为 120，got %q err=%v", raw, err)
	}
	items, err = backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}
	if v, _ := settingItem(t, items, api.SettingKeyPollIntervalSec).Value.(int); v != 120 {
		t.Fatalf("Items 应回显 120，got %d", v)
	}

	// ③ 越界（5s）→ 按默认值保存（不阻断，但留痕 WARN）。
	applied, _, err = backend.Patch(ctx, map[string]any{api.SettingKeyPollIntervalSec: 5})
	if err != nil {
		t.Fatalf("越界值不应报错（按默认保存）: %v", err)
	}
	if v, ok := applied[api.SettingKeyPollIntervalSec].(int); !ok || v != api.SettingDefaultPollIntervalSec {
		t.Fatalf("越界应回显默认 %d，got %#v", api.SettingDefaultPollIntervalSec, applied[api.SettingKeyPollIntervalSec])
	}
	if raw, _ := db.Settings().Get(ctx, api.SettingKeyPollIntervalSec, "global"); raw != "90" {
		t.Fatalf("越界应落库默认 90，got %q", raw)
	}

	// ④ 上限越界（99999s）→ 同样回落默认。
	if _, _, err := backend.Patch(ctx, map[string]any{api.SettingKeyPollIntervalSec: 99999}); err != nil {
		t.Fatalf("上限越界不应报错: %v", err)
	}
	if raw, _ := db.Settings().Get(ctx, api.SettingKeyPollIntervalSec, "global"); raw != "90" {
		t.Fatalf("上限越界应落库 90，got %q", raw)
	}

	// ⑤ 非整数 → PARAM_INVALID（类型错误是真错，不静默）。
	if _, _, err := backend.Patch(ctx, map[string]any{
		api.SettingKeyPollIntervalSec: "abc",
	}); model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("非整数应 PARAM_INVALID，got %v", err)
	}
}

// TestPollIntervalSettingHotRead 落库值即建盘默认（读路径与 PATCH 同源）：
// 直接写 KV 后 Items 立即可见（模拟 app 重启后读回）。
func TestPollIntervalSettingHotRead(t *testing.T) {
	ctx := context.Background()
	backend, db := newSettingsTestBackend(t)

	if err := db.Settings().Set(ctx, api.SettingKeyPollIntervalSec, "global", "600"); err != nil {
		t.Fatalf("写库失败: %v", err)
	}
	items, err := backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}
	if v, _ := settingItem(t, items, api.SettingKeyPollIntervalSec).Value.(int); v != 600 {
		t.Fatalf("Items 应读到库里的 600，got %d", v)
	}

	// 库里是坏值（历史脏数据）→ Items 回落默认，不 panic。
	if err := db.Settings().Set(ctx, api.SettingKeyPollIntervalSec, "global", "not-a-number"); err != nil {
		t.Fatalf("写库失败: %v", err)
	}
	items, err = backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}
	if v, _ := settingItem(t, items, api.SettingKeyPollIntervalSec).Value.(int); v != api.SettingDefaultPollIntervalSec {
		t.Fatalf("脏数据应回落默认 %d，got %d", api.SettingDefaultPollIntervalSec, v)
	}
}

// TestRestoreTrashSettingRoundTrip 重绑恢复开关（P0 十七轮）：默认 true，
// PATCH false 后落库并可回读（重绑时 service 层读同一个键）。
func TestRestoreTrashSettingRoundTrip(t *testing.T) {
	ctx := context.Background()
	backend, db := newSettingsTestBackend(t)

	items, err := backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}
	item := settingItem(t, items, api.SettingKeyRestoreTrashOnRebind)
	if item.Type != "bool" {
		t.Fatalf("类型应为 bool，got %s", item.Type)
	}
	if v, ok := item.Value.(bool); !ok || !v {
		t.Fatalf("默认应为 true，got %#v", item.Value)
	}

	applied, _, err := backend.Patch(ctx, map[string]any{
		api.SettingKeyRestoreTrashOnRebind: false,
	})
	if err != nil {
		t.Fatalf("PATCH 失败: %v", err)
	}
	if v, ok := applied[api.SettingKeyRestoreTrashOnRebind].(bool); !ok || v {
		t.Fatalf("applied 应回显 false，got %#v", applied[api.SettingKeyRestoreTrashOnRebind])
	}
	if raw, _ := db.Settings().Get(ctx, api.SettingKeyRestoreTrashOnRebind, "global"); raw != "false" {
		t.Fatalf("应落库 false，got %q", raw)
	}
	items, err = backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}
	if v, _ := settingItem(t, items, api.SettingKeyRestoreTrashOnRebind).Value.(bool); v {
		t.Fatal("Items 应回显 false")
	}

	// 非布尔 → PARAM_INVALID。
	if _, _, err := backend.Patch(ctx, map[string]any{
		api.SettingKeyRestoreTrashOnRebind: "yes",
	}); model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("非布尔应 PARAM_INVALID，got %v", err)
	}
}
