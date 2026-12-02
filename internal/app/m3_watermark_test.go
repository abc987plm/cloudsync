// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_watermark_test.go —— GET /cache/status 的 watermark 枚举边界（M3 契约 P5）。
//
// 阈值依据是《开发规格文档.md》§1.3「水位（Watermark）」：触发水位 95%、目标水位 90%，
// 与 cache.DefaultConfig 的 EvictTrigger/EvictTarget 同源。这里的用例盯的是**边界值**：
// 把 94.99% 判成 full 或把 95% 判成 near_full，都会让 UI 与淘汰器说法不一致。
package app

import (
	"testing"

	"github.com/cloudsync/drive/internal/cache"
)

// TestWatermarkTokenThresholds 逐档验证 normal / near_full / full 的边界。
func TestWatermarkTokenThresholds(t *testing.T) {
	const limit int64 = 1000
	cases := []struct {
		name string
		used int64
		want string
	}{
		{"空缓存", 0, "normal"},
		{"远未到水位", 500, "normal"},
		{"刚好错过 near_full", 899, "normal"},
		{"恰好 90%", 900, "near_full"},
		{"刚好错过 full", 949, "near_full"},
		{"恰好 95%", 950, "full"},
		{"超限", 1200, "full"},
	}
	for _, tc := range cases {
		if got := watermarkToken(tc.used, limit); got != tc.want {
			t.Fatalf("%s：watermarkToken(%d, %d) = %q，期望 %q",
				tc.name, tc.used, limit, got, tc.want)
		}
	}
	// 未配置上限（limit<=0）不得算出比例，更不得因负数判 full。
	for _, limit := range []int64{0, -1} {
		if got := watermarkToken(100, limit); got != "normal" {
			t.Fatalf("limit=%d 时 watermarkToken = %q，期望 normal", limit, got)
		}
	}
}

// TestWatermarkMatchesEvictorConfig 守住「UI 水位」与「淘汰器阈值」同源。
// 为什么必须守：两处各自硬编码 0.95/0.90，任一侧被改动都会出现
// 「status 显示 full、淘汰器却还没触发」的自相矛盾。
func TestWatermarkMatchesEvictorConfig(t *testing.T) {
	cfg := cache.DefaultConfig()
	if cfg.EvictTrigger != watermarkFullRatio {
		t.Fatalf("EvictTrigger = %v 与 watermark full 阈值 %v 不一致",
			cfg.EvictTrigger, watermarkFullRatio)
	}
	if cfg.EvictTarget != watermarkNearFullRatio {
		t.Fatalf("EvictTarget = %v 与 watermark near_full 阈值 %v 不一致",
			cfg.EvictTarget, watermarkNearFullRatio)
	}
}

// TestCachePolicyToken 守住 policy 取值域（openapi enum lru|lfu|hybrid）。
// 本期打分器是 recency+frequency+size 混合，必须报 hybrid——报 lru 是在骗 UI。
func TestCachePolicyToken(t *testing.T) {
	if cache.CachePolicyHybrid != "hybrid" {
		t.Fatalf("CachePolicyHybrid = %q，期望 hybrid（openapi enum）", cache.CachePolicyHybrid)
	}
	// Policy() 不读任何运行时状态，零值 Manager 即可验证 token 取值域。
	switch got := (&cache.Manager{}).Policy(); got {
	case "lru", "lfu", "hybrid":
	default:
		t.Fatalf("Policy() = %q 不在契约枚举内", got)
	}
}
