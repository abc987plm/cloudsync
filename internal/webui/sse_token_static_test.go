// SPDX-License-Identifier: AGPL-3.0-or-later
// sse_token_static_test.go —— 前端令牌面的静态回归（SSE 收口）。
//
// 为什么需要：内嵌 UI 无构建期检查，"少发一个 X-CSD-Token"或"裸建 EventSource"
// 只会在浏览器里表现为 401 / 无限重连，grep 起来毫无手感。这里把三件事钉死：
//  1. 令牌的四个落点（sessionStorage / 全局请求头 / 签票端点 / resync 监听）都在；
//  2. 地址栏必须被清理（history.replaceState）；
//  3. **不存在**裸建连模式（EventSource 必须带签票后的 query）。
package webui

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestSSETokenFrontendWiring 断言 index.html 里的令牌面接线齐全。
func TestSSETokenFrontendWiring(t *testing.T) {
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("读取 index.html 失败: %v", err)
	}
	s := string(raw)
	for _, must := range []string{
		"X-CSD-Token",               // 全局请求头
		`"/events/token"`,           // 签票端点
		"streamToken",               // 票走 query（EventSource 不能带头）
		`addEventListener("resync"`, // 服务端丢过事件 → 全量重拉
		"history.replaceState",      // 令牌不留在地址栏/历史
		"sessionStorage",            // 令牌只活在本页签
		"absorbToken",
		"async function connectSSE()", // 签票是异步的（startSSE 本体保持同步，防止并发建连）
		"sseStarting",                 // 并发闸门：签票期间重复 startSSE 必须被挡掉
	} {
		if !strings.Contains(s, must) {
			t.Fatalf("index.html 缺少令牌面接线: %s", must)
		}
	}
}

// TestSSENoBareEventSource 断言不存在裸建连：`new EventSource(API + "/events")`
// 这种不带签票 query 的写法必须不匹配（否则启用访问令牌后必然 401 无限重连）。
func TestSSENoBareEventSource(t *testing.T) {
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("读取 index.html 失败: %v", err)
	}
	bare := regexp.MustCompile(`new EventSource\(API \+ "/events"\)`)
	if bare.MatchString(string(raw)) {
		t.Fatal("index.html 仍有裸建连 new EventSource(API + \"/events\")：必须带上签票后的 query")
	}
	// 正例兜底：确认确实存在带 query 的建连写法（避免"删掉整段"也算通过）。
	if !strings.Contains(string(raw), `new EventSource(API + "/events" + q)`) {
		t.Fatal("index.html 缺少带签票 query 的建连写法")
	}
}
