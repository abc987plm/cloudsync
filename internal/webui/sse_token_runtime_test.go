// SPDX-License-Identifier: AGPL-3.0-or-later
// sse_token_runtime_test.go —— 用 Node 真执行 absorbToken() 与 api() 的令牌段。
//
// 为什么不能只做静态 grep：absorbToken 的三条边界（有令牌 / 无令牌保留已存 /
// 空令牌显式清空）以及"空 TOKEN 不发空头"都是**运行时**行为，写错方向
// 在静态文本上完全看不出来。node 缺失时跳过（同 ui_runtime_test.go）。
package webui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestAbsorbTokenRuntime 覆盖 absorbToken 的三种环境。
func TestAbsorbTokenRuntime(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	html := mustReadIndex(t)
	fn := extractJS(t, html, "function absorbToken()", "\nlet TOKEN = absorbToken();")

	harness := `
var store = {};
var calls = [];
var location = { hash: "", pathname: "/", search: "" };
var history = { replaceState: function (a, b, url) { calls.push(String(url || "")); } };
var sessionStorage = {
  getItem: function (k) { return Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null; },
  setItem: function (k, v) { store[k] = String(v); },
  removeItem: function (k) { delete store[k]; }
};

` + fn + `

function reset(hash, initial) {
  store = {};
  if (initial) { for (var k in initial) store[k] = initial[k]; }
  calls = [];
  location.hash = hash;
  location.pathname = "/";
  location.search = "";
}

// ① #token=abc123：写入 sessionStorage、返回令牌、地址栏被清干净（不含令牌）。
reset("#token=abc123", null);
var t1 = absorbToken();
if (t1 !== "abc123") throw new Error("场景1 返回值 = " + t1);
if (store.csd_token !== "abc123") throw new Error("场景1 sessionStorage 未写入: " + store.csd_token);
if (calls.length !== 1) throw new Error("场景1 replaceState 调用次数 = " + calls.length);
if (calls[0].indexOf("abc123") >= 0) throw new Error("场景1 地址栏残留令牌: " + calls[0]);

// ② hash 为空：不得清掉已存的令牌。
reset("", { csd_token: "keep" });
var t2 = absorbToken();
if (t2 !== "keep") throw new Error("场景2 应返回已存令牌, 实际 = " + t2);
if (calls.length !== 0) throw new Error("场景2 无 fragment 时不该改地址栏");

// ③ #token=（空值）：显式清空。
reset("#token=", { csd_token: "old" });
var t3 = absorbToken();
if (t3 !== "") throw new Error("场景3 空令牌应返回空串, 实际 = " + t3);
if (store.csd_token !== undefined) throw new Error("场景3 应清空 sessionStorage, 实际 = " + store.csd_token);
if (calls.length !== 1) throw new Error("场景3 replaceState 调用次数 = " + calls.length);

console.log("OK");
`
	runNode(t, "absorb_token.js", harness)
}

// TestAPITokenHeaderRuntime 覆盖 api() 的令牌头：TOKEN 非空带 X-CSD-Token，
// 为空时**不发空头**（服务端会把空令牌当"不匹配"直接 401）。
func TestAPITokenHeaderRuntime(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	html := mustReadIndex(t)
	fn := extractJS(t, html, "async function api(method, path, body, raw) {", "\nfunction fmtSize")

	harness := `
const API = "/api/v1";
var TOKEN = "";
var lastHeaders = null;
async function fetch(url, opt) {
  lastHeaders = opt.headers;
  return {
    status: 200, ok: true,
    headers: { get: function () { return "application/json"; } },
    json: function () { return Promise.resolve({ code: "OK", data: { ok: 1 } }); }
  };
}

` + fn + `

(async function () {
  TOKEN = "abc";
  await api("GET", "/accounts");
  if (!lastHeaders || lastHeaders["X-CSD-Token"] !== "abc") {
    throw new Error("TOKEN 非空时未带 X-CSD-Token: " + JSON.stringify(lastHeaders));
  }
  TOKEN = "";
  await api("GET", "/accounts");
  if (lastHeaders && Object.prototype.hasOwnProperty.call(lastHeaders, "X-CSD-Token")) {
    throw new Error("TOKEN 为空时不该发空头: " + JSON.stringify(lastHeaders));
  }
  console.log("OK");
})().catch(function (e) { console.error(e); process.exit(1); });
`
	runNode(t, "api_token_header.js", harness)
}

// mustReadIndex 读取内嵌 UI。
func mustReadIndex(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("读取 index.html 失败: %v", err)
	}
	return string(raw)
}

// extractJS 截取 [start, end) 之间的源码（end 为终止标记的起始位置）。
func extractJS(t *testing.T, src, startMark, endMark string) string {
	t.Helper()
	start := strings.Index(src, startMark)
	if start < 0 {
		t.Fatalf("index.html 缺起始标记: %s", startMark)
	}
	end := strings.Index(src[start:], endMark)
	if end < 0 {
		t.Fatalf("index.html 缺终止标记: %s", endMark)
	}
	return src[start : start+end]
}

// runNode 把 harness 写到临时文件并执行，要求输出含 OK。
func runNode(t *testing.T, name, harness string) {
	t.Helper()
	js := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(js, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", js).CombinedOutput()
	if err != nil {
		t.Fatalf("%s 运行失败: %v\n输出: %s", name, err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("%s 未正常完成: %s", name, out)
	}
}
