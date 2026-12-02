// SPDX-License-Identifier: AGPL-3.0-or-later
// patch_fallback_test.go —— PATCH /mounts/{id} 的 fallbackLetters 落库语义（M3 第三批）。
//
// 契约该请求体有 `fallbackLetters`（array of string），而 DB 列是逗号分隔串：
// 数组↔串的转换在 app 适配器完成，mount 包只认"nil = 不改 / 指向空串 = 清空"。
// 这里守住 mount 包这一侧的语义，避免以后有人把 nil 当作"清空"，
// 那会让"只改 mode 的 PATCH"顺手抹掉用户配置的回退盘符链。
package mount

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// seedMount 写入一行未挂载的映射盘，返回 id。
func seedMount(t *testing.T, st *fakeMountStore, fallback string) string {
	t.Helper()
	row := &model.Mount{
		ID: "m-fb", AccountID: "acc1", CloudRelPath: "docs", DriveLetter: "Y",
		Mode: model.MountModeRW, AutoMount: true, FallbackLetters: fallback,
		State: model.MountUnmounted, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := st.Upsert(context.Background(), row); err != nil {
		t.Fatalf("seed mount 失败: %v", err)
	}
	return row.ID
}

// TestPatchKeepsFallbackLettersWhenNil 未提供的 fallbackLetters 不得被改写。
func TestPatchKeepsFallbackLettersWhenNil(t *testing.T) {
	mgr, st, _ := newTestManager(t, true, 0)
	id := seedMount(t, st, "Y,Z")
	ctx := context.Background()

	row, err := mgr.Patch(ctx, id, PatchRequest{Mode: string(model.MountModeRO)})
	if err != nil {
		t.Fatalf("Patch 失败: %v", err)
	}
	if row.Mode != model.MountModeRO {
		t.Fatalf("mode 未更新: %q", row.Mode)
	}
	if row.FallbackLetters != "Y,Z" {
		t.Fatalf("未提供 fallbackLetters 时被改写成 %q，期望保持 Y,Z", row.FallbackLetters)
	}
}

// TestPatchSetsAndClearsFallbackLetters 赋值与清空两种显式意图都要能落地。
func TestPatchSetsAndClearsFallbackLetters(t *testing.T) {
	mgr, st, _ := newTestManager(t, true, 0)
	id := seedMount(t, st, "")
	ctx := context.Background()

	set := "Y,Z,W"
	row, err := mgr.Patch(ctx, id, PatchRequest{FallbackLetters: &set})
	if err != nil {
		t.Fatalf("Patch(set) 失败: %v", err)
	}
	if row.FallbackLetters != set {
		t.Fatalf("fallbackLetters 落库 = %q，期望 %q", row.FallbackLetters, set)
	}

	clear := ""
	row, err = mgr.Patch(ctx, id, PatchRequest{FallbackLetters: &clear})
	if err != nil {
		t.Fatalf("Patch(clear) 失败: %v", err)
	}
	if row.FallbackLetters != "" {
		t.Fatalf("清空失败，仍为 %q", row.FallbackLetters)
	}
}
