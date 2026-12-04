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

// --- startSSE / connectSSE 的并发与令牌探测（真缺陷回归） ---

// sseBlock 截取 index.html 中整段 SSE 建连逻辑（自包含：变量声明 + 全部函数）。
func sseBlock(t *testing.T, html string) string {
	t.Helper()
	return extractJS(t, html, "let sse = null, sseStarting = false", "\nasync function cancelTransfer")
}

// TestStartSSESingleConnection 锁住缺陷：`sse` 判空在 await 之前 → 并发两次调用
// 会各签一张票、各建一条 EventSource，前一条失去引用永不 close（白占服务端 4 个名额之一）。
func TestStartSSESingleConnection(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	blk := sseBlock(t, mustReadIndex(t))
	harness := `
const API = "/api/v1";
let pollTimer = null;
const applyEvent = () => {};
const loadTransfers = () => Promise.resolve();
const showToast = (m) => { globalThis.__toast = m; };

let created = 0, closed = 0, apiCalls = 0, urls = [];
class FakeES {
  constructor(u) { created++; urls.push(u); }
  close() { closed++; }
  addEventListener() {}
}
globalThis.EventSource = FakeES;

let pending = [];
const api = () => { apiCalls++; return new Promise((res) => { pending.push(res); }); };

` + blk + `

startSSE();
startSSE();          // 第二次必须被 sseStarting 挡掉
pending.forEach(function (res) { res({ streamToken: "t1", expiresAt: 1, ipBound: true }); });
setTimeout(function () {
  if (created !== 1) { console.error("并发 startSSE 建了 " + created + " 条 EventSource（应为 1）；多出的那条失去引用永不 close，白占服务端 4 个名额之一"); process.exit(1); }
  if (apiCalls !== 1) { console.error("并发 startSSE 触发了 " + apiCalls + " 次签票（应为 1）"); process.exit(1); }
  if (closed !== 0) { console.error("不该有连接被关闭: " + closed); process.exit(1); }
  if (urls[0].indexOf("?streamToken=t1") < 0) { console.error("建连 URL 未带票: " + urls[0]); process.exit(1); }
  console.log("OK");
  process.exit(0);
}, 20);
`
	runNode(t, "start_sse_single.js", harness)
}

// TestStartSSETicket401NoConnect 锁住缺陷后半：TOKEN 缺失/失效时签票 401，
// 必须**不建**一条必然 401 的事件流，并把准确提示交给用户。
func TestStartSSETicket401NoConnect(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	blk := sseBlock(t, mustReadIndex(t))
	harness := `
const API = "/api/v1";
let pollTimer = null;
const applyEvent = () => {};
const loadTransfers = () => Promise.resolve();
const showToast = (m) => { globalThis.__toast = m; };

let created = 0, closed = 0;
class FakeES { constructor() { created++; } close() { closed++; } addEventListener() {} }
globalThis.EventSource = FakeES;

const authErr = Object.assign(new Error("请用带 #token= 的地址打开"), { authFailed: true });
const api = () => Promise.reject(authErr);

` + blk + `

startSSE();
setTimeout(function () {
  if (created !== 0) { console.error("签票失败却仍建了 EventSource（必然 401 的连接）: " + created); process.exit(1); }
  if (globalThis.__toast !== authErr.message) { console.error("未给出令牌缺失提示: " + globalThis.__toast); process.exit(1); }
  clearInterval(pollTimer);
  console.log("OK");
  process.exit(0);
}, 20);
`
	runNode(t, "start_sse_401.js", harness)
}

// TestStartSSEStopDuringTicket 覆盖另一个泄漏出口：签票期间切走页签（stopSSE），
// 票回来后不得再建连（否则连接无人持有、永不 close）。
func TestStartSSEStopDuringTicket(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	blk := sseBlock(t, mustReadIndex(t))
	harness := `
const API = "/api/v1";
let pollTimer = null;
const applyEvent = () => {};
const loadTransfers = () => Promise.resolve();
const showToast = (m) => { globalThis.__toast = m; };

let created = 0, closed = 0;
class FakeES { constructor() { created++; } close() { closed++; } addEventListener() {} }
globalThis.EventSource = FakeES;

let resolveTicket = null;
const api = () => new Promise((res) => { resolveTicket = res; });

` + blk + `

startSSE();
stopSSE();                                  // 签票期间切走页签
resolveTicket({ streamToken: "t1", expiresAt: 1, ipBound: true });
setTimeout(function () {
  if (created !== 0) { console.error("stopSSE 后仍建了 EventSource（泄漏）: " + created); process.exit(1); }
  console.log("OK");
  process.exit(0);
}, 20);
`
	runNode(t, "start_sse_stop.js", harness)
}

// --- 连接生命周期：evicted 帧、重连对账、重试阈值、票代次、401 不轮询 ---

// ssePrelude 是所有 SSE 建连用例共用的桩环境（EventSource / api / 列表 / 提示）。
const ssePrelude = `
const API = "/api/v1";
let pollTimer = null;
let loadCalls = 0;
let created = 0, apiCalls = 0, lastES = null;
const urls = [];
const applyEvent = () => {};
const loadTransfers = () => { loadCalls++; return Promise.resolve(); };
const showToast = (m) => { globalThis.__toast = m; };
class FakeES {
  constructor(u) { created++; urls.push(u); this.url = u; this.listeners = {}; lastES = this; }
  close() { this.closed = true; }
  addEventListener(n, f) { this.listeners[n] = f; }
}
globalThis.EventSource = FakeES;
let api = () => Promise.resolve({ streamToken: "t1" });
async function flush() { for (let i = 0; i < 6; i++) await Promise.resolve(); }
function fail(msg) { console.error(msg); process.exit(1); }
`

// runSSEHarness 拼出"桩 + 截取的真实实现 + 用例体"，交给 node 真执行。
func runSSEHarness(t *testing.T, name, body string) {
	t.Helper()
	runNode(t, name, ssePrelude+sseBlock(t, mustReadIndex(t))+"\n"+body)
}

// TestSSEEvictedSwitchesToPoll 覆盖：收到 `event: evicted`（被并发上限挤掉，
// 不是网络故障）必须转轮询——继续重连只会再踢别人，形成每 500ms 一次的互踢。
func TestSSEEvictedSwitchesToPoll(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "sse_evicted.js", `
(async function () {
  startSSE();
  await flush();
  if (!lastES) fail("未建连");
  if (typeof lastES.listeners["evicted"] !== "function") fail("未注册 evicted 监听器");
  lastES.listeners["evicted"]();
  if (pollTimer === null) fail("收到 event: evicted 后未转轮询（会继续重连互踢）");
  if (sse !== null) fail("收到 event: evicted 后连接未关闭");
  clearInterval(pollTimer);
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// TestSSEOnOpenResyncs 覆盖：连接（重）建成功后必须全量拉一次列表——
// 断线/被踢的空窗里丢掉的 done/failed 只有列表接口知道。
func TestSSEOnOpenResyncs(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "sse_onopen.js", `
(async function () {
  startSSE();
  await flush();
  if (!lastES) fail("未建连");
  if (loadCalls !== 0) fail("建连阶段不该拉列表（基线应为 0），实际 " + loadCalls);
  lastES.onopen();
  await flush();
  if (loadCalls < 1) fail("onopen 未做全量对账（loadTransfers 调用 0 次）：空窗期丢的 done/failed 无人兜底");
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// TestSSERetryNotResetByOnOpen 覆盖"连上又被踢"的形态：onopen 不得清零重试计数。
//
// 不能靠内省读变量（那会把实现细节写死），改用行为断言：每轮「onopen → onerror →
// 跑掉重试定时器」，正确实现下第 4 次 onerror 必然降级轮询；若 onopen 清零，
// 计数永远停在 1，10 轮也不会降级。定时器用假实现手动驱动，不真等 500ms×3。
func TestSSERetryNotResetByOnOpen(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "sse_retry.js", `
let timerSeq = 0;
const timers = new Map();
globalThis.setTimeout = function (fn) { const id = ++timerSeq; timers.set(id, fn); return id; };
globalThis.clearTimeout = function (id) { timers.delete(id); };
function runNextTimer() {
  const it = timers.entries().next();
  if (it.done) return false;
  timers.delete(it.value[0]);
  it.value[1]();
  return true;
}
(async function () {
  startSSE();
  await flush();
  if (!lastES) fail("未建连");
  let rounds = 0;
  while (pollTimer === null && rounds < 10) {
    rounds++;
    lastES.onopen();   // 曾经连上：不得清零重试计数
    lastES.onerror();
    if (runNextTimer()) await flush();
  }
  if (pollTimer === null) fail("连续 onerror " + rounds + " 轮仍未降级轮询：onopen 把重试计数清零了");
  clearInterval(pollTimer);
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// TestSSEStopDuringTicketSingleConn 覆盖第二个泄漏出口：签票期间 stopSSE 再 startSSE，
// 第一代那张票回来时不得再建连（否则两条都建、前者失去引用永不 close）。
func TestSSEStopDuringTicketSingleConn(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "sse_epoch.js", `
const pending = [];
api = function () { apiCalls++; return new Promise(function (res) { pending.push({ res: res, n: apiCalls }); }); };
// 按发起顺序解析两张票。注：这里断言的重点是**用哪张票**——去掉票代次判断后，
// 第一代（已被 stopSSE 作废）的那条会抢先建连，第二代反而因为 sse 已被占而放弃，
// 于是"最终连接用的是上一代的票"，这正是代次要防的错配。
function resolveAll() { pending.forEach(function (p) { p.res({ streamToken: "t" + p.n }); }); }
(async function () {
  startSSE();
  stopSSE();
  startSSE();
  if (apiCalls !== 2) fail("应发起两次签票（第一代已作废），实际 " + apiCalls);
  resolveAll();
  await flush();
  if (created !== 1) fail("stopSSE→startSSE 建了 " + created + " 条 EventSource（应为 1，多出的那条永久泄漏）: " + JSON.stringify(urls));
  if (urls[0].indexOf("streamToken=t2") < 0) fail("建连用的不是第二代票: " + urls[0]);
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// TestSSEAuthFailedNoPoll 覆盖：令牌缺失/失效时不得启动 2s 轮询——
// 那只会每 2 秒发一个必然 401 的请求，永久持续，用户却只看到一次 toast。
func TestSSEAuthFailedNoPoll(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "sse_authfail.js", `
const authErr = Object.assign(new Error("请用带 #token= 的地址打开"), { authFailed: true });
api = function () { return Promise.reject(authErr); };
(async function () {
  startSSE();
  await flush();
  if (created !== 0) fail("签票 401 却仍建了 EventSource");
  if (globalThis.__toast !== authErr.message) fail("未给出令牌缺失提示: " + globalThis.__toast);
  if (pollTimer !== null) { clearInterval(pollTimer); fail("401 后启动了必然每 2s 失败的轮询"); }
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// --- 令牌失效后的单点裁决（showTab 的 2s 定时器绕过了 401 早退） ---

// TestMarkAuthBlockedClearsRunningPoll 锁住缺陷：`showTab` 先发请求、再同步起 2s 轮询，
// 401 回来时定时器早已设上——"以后不再起"不管用，必须把**已经起好的**清掉。
func TestMarkAuthBlockedClearsRunningPoll(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "auth_blocked_clear.js", `
// 记账式 stub 定时器：断言"还有几个待触发的 interval"，而不是看 pollTimer 指针。
// 只看指针等于让被测代码自己报告结果——删掉 clearInterval 后指针照样是 null，用例照样绿。
let intervalSeq = 0;
const pendingIntervals = new Map();
globalThis.setInterval = function (fn) { const id = ++intervalSeq; pendingIntervals.set(id, fn); return id; };
globalThis.clearInterval = function (id) { pendingIntervals.delete(id); };
(async function () {
  pollTimer = setInterval(function () {}, 2000); // 模拟 showTab 已经起好的轮询
  if (pendingIntervals.size !== 1) fail("前置失败：应恰有 1 个待触发 interval，实际 " + pendingIntervals.size);
  markAuthBlocked("令牌失效");
  if (pendingIntervals.size !== 0) fail("markAuthBlocked 未真正清掉 interval：剩余 " + pendingIntervals.size + " 个（会每 2s 打一个必然 401 的请求）");
  if (pollTimer !== null) fail("pollTimer 指针未置空");
  if (globalThis.__toast !== "令牌失效") fail("未提示: " + globalThis.__toast);
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// TestAuthBlockedStopsSSE 覆盖：令牌已判定失效后 startSSE 直接返回，不白签票。
func TestAuthBlockedStopsSSE(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "auth_blocked_sse.js", `
(async function () {
  markAuthBlocked("x");
  startSSE();
  await flush();
  if (apiCalls !== 0) fail("authBlocked 后仍发起了签票请求（" + apiCalls + " 次）");
  if (created !== 0) fail("authBlocked 后仍建了 EventSource（" + created + " 条）");
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// apiPrelude 供「api() 401 + SSE 块」联调用例：不含 api 桩（api 用 index.html 里的真实现）。
const apiPrelude = `
const API = "/api/v1";
let pollTimer = null;
let TOKEN = "";
let loadCalls = 0;
const applyEvent = () => {};
const loadTransfers = () => { loadCalls++; return Promise.resolve(); };
const showToast = (m) => { globalThis.__toast = m; globalThis.__toastCount = (globalThis.__toastCount || 0) + 1; };
class FakeES { constructor() {} close() {} addEventListener() {} }
globalThis.EventSource = FakeES;
async function flush() { for (let i = 0; i < 6; i++) await Promise.resolve(); }
function fail(msg) { console.error(msg); process.exit(1); }
async function fetch() {
  return {
    status: 401, ok: false,
    headers: { get: function () { return "application/json"; } },
    json: function () { return Promise.resolve({ code: "AUTH_FAILED", message: "访问令牌缺失或不匹配" }); }
  };
}
`

// TestAPI401BlocksAndToastsOnce 覆盖：api() 收到 401 时置 authBlocked、提示一次；
// 同一错误再交给 sseFallbackPoll 时**不得重复弹第二次**。
func TestAPI401BlocksAndToastsOnce(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	html := mustReadIndex(t)
	apiFn := extractJS(t, html, "async function api(method, path, body, raw) {", "\nfunction fmtSize")
	harness := apiPrelude + apiFn + "\n" + sseBlock(t, html) + `
(async function () {
  let err = null;
  try { await api("GET", "/accounts"); } catch (e) { err = e; }
  if (!err) fail("401 未抛错");
  if (!err.authFailed) fail("401 未标记 authFailed");
  if (authBlocked !== true) fail("api() 收到 401 未置 authBlocked");
  if (globalThis.__toastCount !== 1) fail("首次 401 应只提示一次，实际 " + globalThis.__toastCount + " 次");
  if (String(globalThis.__toast).indexOf("#token=") < 0) fail("提示未引导用户带 #token= 打开控制台: " + globalThis.__toast);
  sseFallbackPoll(err); // 同一个 err 对象再走一次降级路径
  if (globalThis.__toastCount !== 1) fail("同一个 401 被重复提示 " + globalThis.__toastCount + " 次");
  if (pollTimer !== null) { clearInterval(pollTimer); fail("401 后仍起了轮询"); }
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`
	runNode(t, "auth_blocked_api.js", harness)
}

// TestMarkAuthBlockedIdempotent 覆盖：401 会反复出现（10s 心跳 + 并发列表请求），
// 不能让每次 401 都弹一次提示——否则页面每 10 秒弹一次"令牌缺失"，永久。
func TestMarkAuthBlockedIdempotent(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	runSSEHarness(t, "auth_blocked_idem.js", `
let intervalSeq = 0;
const pendingIntervals = new Map();
globalThis.setInterval = function (fn) { const id = ++intervalSeq; pendingIntervals.set(id, fn); return id; };
globalThis.clearInterval = function (id) { pendingIntervals.delete(id); };
(async function () {
  pollTimer = setInterval(function () {}, 2000);
  markAuthBlocked("第一次");
  if (globalThis.__toast !== "第一次") fail("首次 401 未提示: " + globalThis.__toast);
  if (pendingIntervals.size !== 0) fail("首次 markAuthBlocked 未清 interval：剩余 " + pendingIntervals.size);
  globalThis.__toast = null;
  markAuthBlocked("第二次");
  if (globalThis.__toast !== null) fail("markAuthBlocked 不幂等：第二次 401 又弹了一次提示");
  if (authBlocked !== true) fail("authBlocked 未保持置位");
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`)
}

// loadSysPrelude 供 loadSys 用例：计数式 api + 最小 DOM 桩。
const loadSysPrelude = `
const API = "/api/v1";
let pollTimer = null;
let apiCalls = 0, loadCalls = 0;
const applyEvent = () => {};
const loadTransfers = () => { loadCalls++; return Promise.resolve(); };
const showToast = (m) => { globalThis.__toast = m; };
const nodes = { "#sysinfo": { textContent: "" } };
const $ = function (s) { return nodes[s]; };
const api = function () {
  apiCalls++;
  return Promise.resolve({ version: { version: "9.9.9" }, port: 1, winfsp: { installed: true } });
};
class FakeES { constructor() {} close() {} addEventListener() {} }
globalThis.EventSource = FakeES;
async function flush() { for (let i = 0; i < 6; i++) await Promise.resolve(); }
function fail(msg) { console.error(msg); process.exit(1); }
`

// TestLoadSysSkipsWhenAuthBlocked 覆盖：10s 系统信息心跳同样受 authBlocked 管，
// 令牌失效后不得再每 10 秒打一个必然 401 的请求。
func TestLoadSysSkipsWhenAuthBlocked(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	html := mustReadIndex(t)
	fn := extractJS(t, html, "async function loadSys()", "\n\n/* ---------- 账号")
	harness := loadSysPrelude + sseBlock(t, html) + "\n" + fn + `
(async function () {
  await loadSys();               // 正常路径：应该真的请求一次
  if (apiCalls !== 1) fail("未失效时 loadSys 应请求一次，实际 " + apiCalls);
  markAuthBlocked("令牌缺失");
  const before = apiCalls;
  await loadSys();               // 已失效：必须是 no-op
  await flush();
  if (apiCalls !== before) fail("authBlocked 后 loadSys 仍打了 /system/info（心跳每 10s 一个必然 401 的请求）");
  console.log("OK");
})().catch(function (e) { fail(e.message); });
`
	runNode(t, "loadsys_blocked.js", harness)
}
