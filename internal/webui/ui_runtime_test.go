package webui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestAccountsRenderNoReferenceError 用真实 JS 引擎执行 renderAccounts()，
// 抓住 `acc.paused` 这类「结构 grep 抓不到、只在运行时炸」的未定义变量。
// Node 缺失时跳过（不引入 Go 测试对 Node 的硬依赖）。
func TestAccountsRenderNoReferenceError(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归（CI 可装 Node 后启用）")
	}
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("读取 index.html 失败: %v", err)
	}
	html := string(raw)
	start := strings.Index(html, "function renderAccounts()")
	if start < 0 {
		t.Fatal("index.html 缺 renderAccounts 函数")
	}
	end := strings.Index(html[start:], "\nasync function openAccountDlg")
	if end < 0 {
		t.Fatal("renderAccounts 函数边界未找到")
	}
	fn := html[start : start+end]

	// 最小 DOM stub：$() 返回可写 innerHTML 的对象，esc 原样，状态注入 1 条
	// 账号（含 paused 字段）以覆盖状态徽标分支。
	harness := `	const state = { accounts: [{id:"x",alias:"a",driveId:"mock",status:"paused",
		paused:true,quotaTotal:1,quotaUsed:1,lastAuthProbeAt:1}] };
	const mainEl = { _html:"", set innerHTML(v){ this._html = v; }, get innerHTML(){ return this._html; } };
	const $ = () => mainEl;
	const esc = s => String(s);
	const accStatusLabel = s => s;
	const fmtSize = n => String(n);
	const fmtTime = n => String(n);
	` + fn + `
	renderAccounts();
	if (!/已暂停探测/.test($("")._html)) { throw new Error("paused 徽标未渲染"); }
	console.log("OK");
	`
	dir := t.TempDir()
	js := filepath.Join(dir, "render_accounts.js")
	if err := os.WriteFile(js, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", js).CombinedOutput()
	if err != nil {
		t.Fatalf("renderAccounts 运行时错误（可能又是未定义变量）: %v\n输出: %s", err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("renderAccounts 未正常完成: %s", out)
	}
}

// TestAuthAreaRenderByAuthKinds 用 Node 真执行 renderAuthArea()，
// 断言四种授权方式渲染出正确控件且无 ReferenceError（零构建 UI 的运行时回归）。
func TestAuthAreaRenderByAuthKinds(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node 不在 PATH，跳过 JS 运行时回归")
	}
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	start := strings.Index(html, "function renderAuthArea()")
	end := strings.Index(html[start:], "\nasync function startQRAuth")
	if start < 0 || end < 0 {
		t.Fatal("renderAuthArea 函数边界未找到")
	}
	fn := html[start : start+end]

	harness := `	const nodes = {
		"#acc-drive": { value: "189" },
		"#acc-auth-area": { innerHTML: "" }
	};
	const state = { authDrivers: {
		"189": { authKinds: ["QRCode", "CookieString"] },
		"cookie": { authKinds: ["CookieString"] },
		"webdav": { authKinds: ["BasicAuth"] },
		"bearer": { authKinds: ["BearerToken"] }
	} };
	const $ = s => nodes[s];
	const esc = s => String(s);
	` + fn + `
	function check(id, expected) {
		nodes["#acc-drive"].value = id;
		renderAuthArea();
		const out = nodes["#acc-auth-area"].innerHTML;
		for (const e of expected) {
			if (!out.includes(e)) throw new Error(id + " 渲染缺 " + e + "： " + out);
		}
	}
	check("189", ["acc-qr-img", "发起扫码授权"]);
	check("cookie", ["acc-cookie", "粘贴 Cookie"]);
	check("webdav", ["acc-user", "acc-pass"]);
	check("bearer", ["acc-token", "服务地址"]);
	console.log("OK");
	`
	dir := t.TempDir()
	js := filepath.Join(dir, "auth_area.js")
	if err := os.WriteFile(js, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", js).CombinedOutput()
	if err != nil {
		t.Fatalf("renderAuthArea 运行时错误: %v\n输出: %s", err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("renderAuthArea 未正常完成: %s", out)
	}
}

// TestNoBareAccInAccountsRenderer 静态兜底：账号渲染函数里不允许出现
// 未声明的 acc. 引用（正确变量名是循环变量 a）。
func TestNoBareAccInAccountsRenderer(t *testing.T) {
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	start := strings.Index(html, "function renderAccounts()")
	end := strings.Index(html, "async function openAccountDlg")
	if start < 0 || end < start {
		t.Fatal("renderAccounts 函数边界未找到")
	}
	if strings.Contains(html[start:end], "${acc.") {
		t.Fatal("renderAccounts 内出现未声明的 acc. 引用（应为循环变量 a）")
	}
}
