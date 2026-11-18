// SPDX-License-Identifier: AGPL-3.0-or-later
// placeholder_test.go —— 旧 engine 三值一次性迁移（SDD §4.1 ④）+ Mode 校验。
package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMigratePlaceholderEngineMapping 旧三值 → Mode 映射规则。
func TestMigratePlaceholderEngineMapping(t *testing.T) {
	cases := []struct {
		engine, wantMode string
	}{
		{"cfapi", PlaceholderModeCFAPI},
		{"hydrate_on_open", PlaceholderModeL1},
		{"winfsp_junction", PlaceholderModeWinFspJunction},
		{"", PlaceholderModeAuto},               // 缺省 → auto
		{"unknown_engine", PlaceholderModeAuto}, // 未知旧值 → auto 兜底
	}
	for _, tc := range cases {
		got := MigratePlaceholder(Placeholder{Engine: tc.engine})
		if got.Mode != tc.wantMode {
			t.Fatalf("engine=%q: mode=%q want=%q", tc.engine, got.Mode, tc.wantMode)
		}
	}
}

// TestMigratePlaceholderIdempotent 已有合法 Mode 不被 engine 迁移覆盖。
func TestMigratePlaceholderIdempotent(t *testing.T) {
	got := MigratePlaceholder(Placeholder{Engine: "hydrate_on_open", Mode: PlaceholderModeCFAPI})
	if got.Mode != PlaceholderModeCFAPI {
		t.Fatalf("合法 Mode 被覆盖: %s", got.Mode)
	}
	if got := MigratePlaceholder(Placeholder{Mode: "bogus"}); got.Mode != PlaceholderModeAuto {
		t.Fatalf("非法 Mode 应回退 auto: %s", got.Mode)
	}
}

// TestLoadMigrationRoundtrip 旧配置文件经 Load 一次性迁移并回存合法。
func TestLoadMigrationRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	old := `{"schema":1,"port":39065,"placeholder":{"engine":"hydrate_on_open","cfapiFallback":"winfsp_junction"}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Placeholder.Mode != PlaceholderModeL1 {
		t.Fatalf("旧 engine=hydrate_on_open 应迁移为 l1: %s", cfg.Placeholder.Mode)
	}
	// 回存后再次 Load 稳定（幂等迁移）。
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	cfg2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Placeholder.Mode != PlaceholderModeL1 {
		t.Fatalf("二次 Load 漂移: %s", cfg2.Placeholder.Mode)
	}
}

// TestValidatePlaceholderMode 非法 Mode 被校验拦截。
func TestValidatePlaceholderMode(t *testing.T) {
	cfg := Default()
	cfg.Placeholder.Mode = "force_l1" // 旧拼写不进枚举（auto/cfapi/l1/winfsp_junction）
	if err := cfg.Validate(); err == nil {
		t.Fatal("非法 Mode 应被 Validate 拦截")
	}
	cfg.Placeholder.Mode = PlaceholderModeL1
	if err := cfg.Validate(); err != nil {
		t.Fatalf("合法 Mode 被误拒: %v", err)
	}
}
