// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_settings_contract_test.go —— 独立回归验证：/settings 两个新设置项的契约面。
//
// 契约（CONTRACT-DELTA #16/#17 + openapi /settings 十七轮回写）：
//   - sync.poll_interval_sec：type=int、default=90、范围 10~3600、scope=global、
//     requiresRestart=false；PATCH 越界（<10 / >3600）**不报错**，按 90 保存并
//     在 applied 回显 90；类型不符才 PARAM_INVALID；
//   - sync.restore_trash_on_rebind：type=bool、default=true、scope=global；
//     PATCH 非布尔 → PARAM_INVALID；
//   - 两者 restartRequired 恒为空（热生效）。
//
// 重点打"30 秒不得被落库钳成 300"（cb7b210 的核心修复）在 PATCH→落库这条链上。
package app

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/model"
)

// TestQASettingsItemsContract 两个新设置项的形状（类型/默认/域/无需重启）。
func TestQASettingsItemsContract(t *testing.T) {
	ctx := context.Background()
	backend, _ := newSettingsTestBackend(t)

	items, err := backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}

	poll := settingItem(t, items, api.SettingKeyPollIntervalSec)
	if poll.Type != "int" {
		t.Fatalf("sync.poll_interval_sec 类型应为 int，got %q", poll.Type)
	}
	if v, ok := poll.Default.(int); !ok || v != 90 {
		t.Fatalf("default 应为 int(90)，got %#v", poll.Default)
	}
	if v, ok := poll.Value.(int); !ok || v != 90 {
		t.Fatalf("干净库回显值应为 int(90)，got %#v", poll.Value)
	}
	if poll.Scope != "global" {
		t.Fatalf("scope 应为 global，got %q", poll.Scope)
	}
	if poll.RequiresRestart {
		t.Fatal("同步周期热生效，requiresRestart 必须为 false")
	}
	if !strings.Contains(poll.Description, "10~3600") {
		t.Fatalf("说明应写明范围 10~3600（Agent/客户端据此提示），got %q", poll.Description)
	}

	trash := settingItem(t, items, api.SettingKeyRestoreTrashOnRebind)
	if trash.Type != "bool" {
		t.Fatalf("sync.restore_trash_on_rebind 类型应为 bool，got %q", trash.Type)
	}
	if v, ok := trash.Default.(bool); !ok || !v {
		t.Fatalf("default 应为 bool(true)，got %#v", trash.Default)
	}
	if v, ok := trash.Value.(bool); !ok || !v {
		t.Fatalf("干净库回显值应为 true，got %#v", trash.Value)
	}
	if trash.Scope != "global" {
		t.Fatalf("scope 应为 global，got %q", trash.Scope)
	}
	if trash.RequiresRestart {
		t.Fatal("重绑恢复开关热生效，requiresRestart 必须为 false")
	}
}

// TestQAPatchPollIntervalNeverSilentlyClamped PATCH→落库 链路不得把合法值
// 改写成 300；越界则按 90 保存（不 400）。
func TestQAPatchPollIntervalNeverSilentlyClamped(t *testing.T) {
	ctx := context.Background()
	backend, db := newSettingsTestBackend(t)
	key := api.SettingKeyPollIntervalSec

	patch := func(v any) map[string]any {
		t.Helper()
		applied, restart, err := backend.Patch(ctx, map[string]any{key: v})
		if err != nil {
			t.Fatalf("PATCH %v 失败: %v", v, err)
		}
		if len(restart) != 0 {
			t.Fatalf("同步周期热生效，restartRequired 应为空，got %v", restart)
		}
		return applied
	}
	stored := func() string {
		t.Helper()
		raw, err := db.Settings().Get(ctx, key, "global")
		if err != nil {
			t.Fatalf("读落库值失败: %v", err)
		}
		return raw
	}

	// 合法值原样落库（30 是原下限时代的牺牲品，必须不再被钳）。
	for _, v := range []int{10, 30, 59, 90, 120, 3600} {
		applied := patch(v)
		if got, _ := applied[key].(int); got != v {
			t.Fatalf("PATCH %d 回显应为 %d，got %#v", v, v, applied[key])
		}
		if raw := stored(); raw != strconv.Itoa(v) {
			t.Fatalf("PATCH %d 落库应为 %q，got %q", v, strconv.Itoa(v), raw)
		}
	}

	// 越界：不报错，按默认 90 保存并回显 90。
	for _, v := range []int{9, 5, 0, -1, 3601, 5000, 99999} {
		applied := patch(v)
		if got, _ := applied[key].(int); got != api.SettingDefaultPollIntervalSec {
			t.Fatalf("PATCH 越界 %d 应回显默认 %d，got %#v", v, api.SettingDefaultPollIntervalSec, applied[key])
		}
		if raw := stored(); raw != "90" {
			t.Fatalf("PATCH 越界 %d 落库应为 \"90\"，got %q", v, raw)
		}
	}

	// 类型不符才是真错：PARAM_INVALID。
	for _, v := range []any{"abc", true, 30.5} {
		if _, _, err := backend.Patch(ctx, map[string]any{key: v}); model.CodeOf(err) != model.CodeParamInvalid {
			t.Fatalf("PATCH 类型不符 %#v 应 PARAM_INVALID，got %v", v, err)
		}
	}
}

// TestQAPatchRestoreTrashOnRebind 布尔开关：PATCH 往返 + 类型校验。
func TestQAPatchRestoreTrashOnRebind(t *testing.T) {
	ctx := context.Background()
	backend, db := newSettingsTestBackend(t)
	key := api.SettingKeyRestoreTrashOnRebind

	applied, restart, err := backend.Patch(ctx, map[string]any{key: false})
	if err != nil {
		t.Fatalf("PATCH false 失败: %v", err)
	}
	if v, ok := applied[key].(bool); !ok || v {
		t.Fatalf("applied 应回显 false，got %#v", applied[key])
	}
	if len(restart) != 0 {
		t.Fatalf("restartRequired 应为空，got %v", restart)
	}
	if raw, _ := db.Settings().Get(ctx, key, "global"); raw != "false" {
		t.Fatalf("落库应为 \"false\"，got %q", raw)
	}
	items, err := backend.Items(ctx)
	if err != nil {
		t.Fatalf("Items 失败: %v", err)
	}
	if v, _ := settingItem(t, items, key).Value.(bool); v {
		t.Fatal("Items 应回显 false")
	}

	// 非布尔（含字符串 "false"）→ PARAM_INVALID（不做隐式解析）。
	for _, v := range []any{"false", "0", 0, 1.5} {
		if _, _, err := backend.Patch(ctx, map[string]any{key: v}); model.CodeOf(err) != model.CodeParamInvalid {
			t.Fatalf("PATCH %#v 应 PARAM_INVALID，got %v", v, err)
		}
	}
}
