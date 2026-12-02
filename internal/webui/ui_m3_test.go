// SPDX-License-Identifier: AGPL-3.0-or-later
// ui_m3_test.go —— M3 缓存/挂载两页的静态回归（T-23）。
//
// 为什么需要：内嵌 UI 无构建期类型检查；少写一个 <script src> 或拼错钩子名
// 只会在浏览器运行时炸。这里用静态断言把"index.html 与 app-m3.js 的契约"
// 固定下来：页签按钮 → showTab 钩子 → app-m3.js 函数 → 二次确认弹窗。
package webui

import (
	"os"
	"strings"
	"testing"
)

// TestM3TabsWired 断言两个页签按钮、showTab 分支与外链脚本齐全。
func TestM3TabsWired(t *testing.T) {
	html, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("读取 index.html 失败: %v", err)
	}
	s := string(html)
	for _, must := range []string{
		`id="tab-cache"`, `id="tab-mounts"`,
		`showTab('cache')`, `showTab('mounts')`,
		`m3OnTab`, `m3StopPolling`, `<script src="/app-m3.js"></script>`,
	} {
		if !strings.Contains(s, must) {
			t.Fatalf("index.html 缺少 M3 接线: %s", must)
		}
	}
}

// TestM3ScriptExports 断言 app-m3.js 导出 hooks、RateChart 与 evict 二次确认。
// 为什么需要：m3OnTab 由主脚本按名调用，拼写错不会编译报错，只会静默失效。
func TestM3ScriptExports(t *testing.T) {
	js, err := os.ReadFile("static/app-m3.js")
	if err != nil {
		t.Fatalf("读取 app-m3.js 失败: %v", err)
	}
	s := string(js)
	for _, must := range []string{
		"function m3OnTab(", "function m3StopPolling(",
		"function RateChart(", "function openM3EvictDlg(",
		"function confirmM3Evict(", "SYS_WINFSP_MISSING", "SYS_MAX_MOUNTS",
		"/cache/evict", "/mounts/letters",
	} {
		if !strings.Contains(s, must) {
			t.Fatalf("app-m3.js 缺少导出/端点: %s", must)
		}
	}
}
