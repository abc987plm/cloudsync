// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_m3_ui_wiring_test.go —— V6：缓存/挂载两页的接线取证（不是"文件存在"就算过）。
//
// 为什么需要独立的静态取证：内嵌 UI 零构建、无类型检查，`showTab` 按名字调用
// `m3OnTab`/`m3StopPolling`，拼错只会静默失效；而"引入 CDN 或打包器"这类架构
// 偏离也不会让任何 Go 编译失败。用源码断言把三条工程约束钉住：
// ① 两个页签真的能被 showTab 切到；② 图表是 canvas 且零外部依赖；
// ③ 没有引入任何构建工具链（零构建内嵌是既定架构，破坏即偏离）。
//
// 已知缺陷的登记方式与 api 包一致：默认 skip，QA_STRICT=1 时执行变红。
package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// m3UISkipKnownDeviation 让"已知缺陷"默认 skip、QA_STRICT=1 时执行（用于取证）。
func m3UISkipKnownDeviation(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("QA_STRICT") == "1" {
		return
	}
	t.Skipf("已知缺陷（默认跳过；QA_STRICT=1 复现）：%s", reason)
}

func m3UIRead(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("static", name))
	if err != nil {
		t.Fatalf("读取 static/%s 失败: %v", name, err)
	}
	return string(b)
}

// TestQA_M3_V6_TabsSwitchable 断言两个页签的完整链路：按钮 → showTab 分支 → 脚本。
// 为什么必须三处都验：只验按钮存在会漏掉"点了没反应"（缺 showTab 分支）。
func TestQA_M3_V6_TabsSwitchable(t *testing.T) {
	html := m3UIRead(t, "index.html")
	// ① 页签按钮真的在 DOM 里，且名字就是 showTab 的参数。
	for _, tab := range []string{"cache", "mounts"} {
		if !strings.Contains(html, `id="tab-`+tab+`"`) {
			t.Fatalf("index.html 缺页签按钮 id=tab-%s", tab)
		}
		if !strings.Contains(html, `showTab('`+tab+`')`) {
			t.Fatalf("index.html 的页签按钮没有调用 showTab('%s')", tab)
		}
	}
	// ② showTab 里确实有这两个 tab 的处理入口（否则点了是空白页）。
	if !strings.Contains(html, `["files", "accounts", "drivers", "sync", "transfers", "cache", "mounts", "about"]`) {
		t.Fatal("showTab 的页签白名单里没有 cache/mounts")
	}
	// ③ 脚本被真的加载（不是只写了函数没引入）。
	if !strings.Contains(html, `<script src="/app-m3.js"></script>`) {
		t.Fatal("index.html 没有加载 /app-m3.js")
	}
	js := m3UIRead(t, "app-m3.js")
	for _, must := range []string{
		"function m3OnTab(", "function m3StopPolling(",
		`if (tab === "cache")`, `if (tab === "mounts")`,
	} {
		if !strings.Contains(js, must) {
			t.Fatalf("app-m3.js 缺页签钩子: %s", must)
		}
	}
	// ④ 静态文件服务确实能给出 /app-m3.js（embed 打包进去了）。
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app-m3.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "m3OnTab") {
		t.Fatalf("GET /app-m3.js = %d，未返回脚本内容（embed 未包含？）", rec.Code)
	}
}

// TestQA_M3_V6_RateChartIsCanvasZeroDep 断言命中率图是 canvas 手绘、且整个文件零外部依赖。
// 为什么：引入任何 CDN/图表库都会破坏"离线可用 + 零构建"的既定约束（内网机器无外网）。
func TestQA_M3_V6_RateChartIsCanvasZeroDep(t *testing.T) {
	js := m3UIRead(t, "app-m3.js")

	if !strings.Contains(js, "function RateChart(") {
		t.Fatal("app-m3.js 缺 RateChart")
	}
	if !strings.Contains(js, `getContext("2d")`) {
		t.Fatal("RateChart 没有用 canvas 2d 上下文（改用了图片/库？）")
	}
	if !strings.Contains(js, "<canvas id=\"m3-rate\"") {
		t.Fatal("缓存页没有 canvas 元素（图表无处渲染）")
	}

	// 零外部依赖：不许有协议前缀的请求、ES module、CommonJS。
	for _, banned := range []string{"http://", "https://", "cdn.", "import ", "require(", "export default"} {
		if strings.Contains(js, banned) {
			t.Fatalf("app-m3.js 含 %q（零依赖/零构建约束被破坏）", banned)
		}
	}
}

// TestQA_M3_V6_EvictDialogReplaysChallenge 断言二次确认流真的会带 challenge 重放。
// 为什么：403 只弹个提示不重放，等于"清理缓存"功能不可用（用户永远点不下去）。
func TestQA_M3_V6_EvictDialogReplaysChallenge(t *testing.T) {
	js := m3UIRead(t, "app-m3.js")

	// ① 先取 challenge（403 + data.confirmToken）。
	for _, must := range []string{
		`res.status !== 403`,
		`env.data.confirmToken`,
		`m3Evict.token = env.data.confirmToken`,
		`dlg.showModal()`,
	} {
		if !strings.Contains(js, must) {
			t.Fatalf("二次确认缺环节: %s", must)
		}
	}
	// ② 影响面要展示给用户（files/bytes/sample 三样）。
	for _, must := range []string{`impact.files`, `impact.bytes`, `impact.sample`} {
		if !strings.Contains(js, must) {
			t.Fatalf("确认框没有展示 %s（用户看不到影响面就会盲点确认）", must)
		}
	}
	// ③ 重放必须真的带上令牌。
	if !strings.Contains(js, `confirmToken: m3Evict.token`) {
		t.Fatal("confirmM3Evict 没有带 confirmToken 重放（会被 403 再拦一次）")
	}
	// ④ 成功/失败都要有反馈，且错误码原样展示。
	if !strings.Contains(js, `m3Guide(env.code, env.message)`) {
		t.Fatal("失败时没有按 envelope.code 展示引导")
	}
}

// TestQA_M3_V6_NoBuildToolchain 断言仓库没有引入任何前端构建工具链。
// 为什么：工程风格是"零构建内嵌"（webui.go 的 go:embed static）；一旦出现
// package.json/vite/webpack，就变成"没装 node 就build不出 UI"，属于架构偏离。
func TestQA_M3_V6_NoBuildToolchain(t *testing.T) {
	root := filepath.Join("..", "..") // internal/webui → 仓库根
	banned := []string{
		"package.json", "package-lock.json", "pnpm-lock.yaml", "yarn.lock",
		"vite.config.js", "vite.config.ts", "webpack.config.js", "tsconfig.json",
	}
	for _, name := range banned {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			t.Fatalf("仓库根出现了 %s（引入了前端构建工具链）", name)
		}
	}
	// UI 目录里也不许有 node_modules / web 源码树。
	for _, dir := range []string{"node_modules", "web"} {
		if _, err := os.Stat(filepath.Join(root, dir)); err == nil {
			t.Fatalf("仓库根出现了 %s 目录（前端源码树/依赖树）", dir)
		}
	}
	// 静态目录只应有内嵌资源，且 index.html 只引用本地脚本。
	html := m3UIRead(t, "index.html")
	for _, bannedRef := range []string{`<script src="http`, `<link rel="stylesheet" href="http`, `@import url(http`} {
		if strings.Contains(html, bannedRef) {
			t.Fatalf("index.html 引用了外部资源: %s", bannedRef)
		}
	}
}

// TestQA_M3_V6_ShowTabStopsBeforeStarts 断言"先停旧轮询、再起新轮询"的顺序。
// 为什么：showTab 里若先 m3OnTab（启动 setInterval）再 m3StopPolling（清空定时器），
// 新起的定时器会被立刻清掉——页面数据只在切入瞬间加载一次，之后永不刷新。
func TestQA_M3_V6_ShowTabStopsBeforeStarts(t *testing.T) {
	m3UISkipKnownDeviation(t, "index.html:855,858 先调 m3OnTab(tab) 再调 m3StopPolling()："+
		"m3OnTab 里的 setInterval 立刻被 m3StopPolling 清空，缓存/挂载两页的 5s 自动刷新失效"+
		"（应改为先 stop 再 start）")

	html := m3UIRead(t, "index.html")
	stop := strings.Index(html, "m3StopPolling()")
	start := strings.Index(html, "m3OnTab(tab)")
	if stop < 0 || start < 0 {
		t.Fatalf("showTab 缺钩子调用: stop=%d start=%d", stop, start)
	}
	if stop > start {
		t.Fatalf("showTab 调用顺序错误：m3OnTab 在 %d、m3StopPolling 在 %d（应先停后起）", start, stop)
	}
}
