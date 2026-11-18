// [CloudSync 本地补丁测试，2026-11-18，P0 三轮]
// login_cookie_test.go —— Addition.Cookie 消费路径（httptest，零真实网络）。
//
// 断言：
//   - Cookie 有效 → Init 成功、additionCookieUsed=true、**0 次 loginSubmit**（不走密码登录）；
//   - Cookie 无效且无账号密码 → 明确错误"Cookie 已失效或不完整"，且不进入密码流程；
//   - Cookie 串解析宽松容错。
package _189

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-resty/resty/v2"
)

// fakeLoginServer 模拟天翼登录面（P0 五轮：/web/main 是主判据）。
// webMainMode：main=正常页 / loginPage=200 但含 _uxt 登录页标记 / redirect=302 登录页。
type fakeLoginServer struct {
	srv         *httptest.Server
	loginSubmit atomic.Int32 // loginSubmit.do 命中数（密码登录路径）
	appConf     atomic.Int32
	webMain     atomic.Int32 // /web/main 命中数
	// webMainMode 控制 /web/main 响应：main（默认）/ loginPage / redirect。
	webMainMode atomic.Value // string
}

func newFakeLoginServer(t *testing.T, cookieValid bool) *fakeLoginServer {
	t.Helper()
	fs := &fakeLoginServer{}
	fs.webMainMode.Store("main")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/portal/loginUrl.action", func(w http.ResponseWriter, r *http.Request) {
		// 天翼现版本：无论是否登录都 302 到登录页（模拟真实行为）。
		http.Redirect(w, r, "/web/login?lt=LT1&reqId=R1&appId=APP1", http.StatusFound)
	})
	mux.HandleFunc("/web/main", func(w http.ResponseWriter, r *http.Request) {
		fs.webMain.Add(1)
		switch fs.webMainMode.Load() {
		case "redirect":
			http.Redirect(w, r, "/web/login", http.StatusFound)
			return
		case "loginPage":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><script>var _uxt = _uxt || [];</script>登录</html>"))
			return
		}
		// main：需要有效 cookie 才呈现登录态；无效 cookie 也回登录页（真实行为）。
		if cookieValid {
			if c, err := r.Cookie("SSON"); err == nil && c.Value != "" {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html><body>天翼云盘主页</body></html>"))
				return
			}
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><script>var _uxt = _uxt || [];</script>请登录</html>"))
	})
	mux.HandleFunc("/web/login", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><script>var _uxt = _uxt || [];</script>登录页</html>`))
	})
	mux.HandleFunc("/api/logbox/oauth2/appConf.do", func(w http.ResponseWriter, r *http.Request) {
		fs.appConf.Add(1)
		_, _ = w.Write([]byte(`{"result":"0","msg":"ok","data":{}}`))
	})
	mux.HandleFunc("/api/logbox/oauth2/loginSubmit.do", func(w http.ResponseWriter, r *http.Request) {
		fs.loginSubmit.Add(1)
		_, _ = w.Write([]byte(`{"result":0,"msg":"ok"}`))
	})
	fs.srv = httptest.NewServer(mux)
	t.Cleanup(fs.srv.Close)
	return fs
}

// withOverriddenBases 临时把登录面 base 指向 httptest。
func withOverriddenBases(fs *fakeLoginServer) func() {
	oldCloud, oldOpen := cloud189Base, open189Base
	cloud189Base, open189Base = fs.srv.URL, fs.srv.URL
	return func() { cloud189Base, open189Base = oldCloud, oldOpen }
}

// TestInitWithValidAdditionCookie Cookie 生效：Init 成功且零密码请求。
func TestInitWithValidAdditionCookie(t *testing.T) {
	fs := newFakeLoginServer(t, true)
	defer withOverriddenBases(fs)()

	d := &Cloud189{client: resty.New()} // 裸 resty（base.NewRestyClient 依赖全局 conf，测试不初始化）
	d.Addition.Cookie = "SSON=sson-abc; LT=lt-1; GUID=g-1"

	if err := d.newLogin(); err != nil {
		t.Fatalf("有效 Cookie 应直接登录成功: %v", err)
	}
	if !d.additionCookieUsed {
		t.Fatal("Addition.Cookie 未被消费（additionCookieUsed=false）")
	}
	if n := fs.loginSubmit.Load(); n != 0 {
		t.Fatalf("Cookie 登录不得触发 password loginSubmit: %d 次", n)
	}
	if n := fs.appConf.Load(); n != 0 {
		t.Fatalf("已登录后不应再走 appConf: %d 次", n)
	}
	if fs.webMain.Load() == 0 {
		t.Fatal("应以 /web/main 为主判据探测登录态")
	}
}

// TestInitWithInvalidAdditionCookie 无效 Cookie + 无账号密码 → 明确错误，不进密码流程。
func TestInitWithInvalidAdditionCookie(t *testing.T) {
	fs := newFakeLoginServer(t, false) // 永远跳登录页
	defer withOverriddenBases(fs)()

	d := &Cloud189{client: resty.New()} // 裸 resty（base.NewRestyClient 依赖全局 conf，测试不初始化）
	d.Addition.Cookie = "SSON=dead-cookie"

	err := d.newLogin()
	if err == nil {
		t.Fatal("无效 Cookie 必须报错")
	}
	msg := err.Error()
	// 可操作性 + 全套诊断（P0 四轮需求③：cookie 名/最终URL/HTTP/页面首段）。
	for _, want := range []string{"Cookie 已失效", "cookie_names=", "最终URL=", "HTTP=", "页面首200字="} {
		if !strings.Contains(msg, want) {
			t.Fatalf("错误缺诊断字段 %q: %v", want, msg)
		}
	}
	if fs.loginSubmit.Load() != 0 {
		t.Fatal("无账号密码时不得进入 loginSubmit")
	}
}

// TestParseCookieHeader 宽松解析（空段/无等号段跳过、键值去空白）。
func TestParseCookieHeader(t *testing.T) {
	got := parseCookieHeader(" SSON = s1 ; ; broken ; COOKIE_LOGIN_USER=u1; =empty ")
	if len(got) != 2 {
		t.Fatalf("解析数量错误: %d %+v", len(got), got)
	}
	if got[0].Name != "SSON" || got[0].Value != "s1" {
		t.Fatalf("首项解析错误: %+v", got[0])
	}
	if got[1].Name != "COOKIE_LOGIN_USER" || got[1].Value != "u1" {
		t.Fatalf("次项解析错误: %+v", got[1])
	}
}

// TestParseCookieHeaderEscapedPairing 与生产 SerializeCookieString（url.QueryEscape）
// 严格配对：%3B/%2C/'+'/%3D 必须还原为 ';' ',' ' ' '='。
func TestParseCookieHeaderEscapedPairing(t *testing.T) {
	raw := "SSON=abc%3Bdef%2Cghi+jkl%3Dmn; COOKIE_LOGIN_USER=u1"
	got := parseCookieHeader(raw)
	if len(got) != 2 {
		t.Fatalf("解析数量错误: %d %+v", len(got), got)
	}
	if got[0].Name != "SSON" || got[0].Value != "abc;def,ghi jkl=mn" {
		t.Fatalf("转义还原错误: %+v", got[0])
	}
	// 历史未编码串不受影响。
	if got[1].Value != "u1" {
		t.Fatalf("裸值回归: %+v", got[1])
	}
}

// TestWebMainLoginPageNotLoggedIn 200 但含 _uxt（登录页）→ 不判已登录，走兜底并报诊断错误。
func TestWebMainLoginPageNotLoggedIn(t *testing.T) {
	fs := newFakeLoginServer(t, true) // cookie 名对，但页面是登录页
	fs.webMainMode.Store("loginPage")
	defer withOverriddenBases(fs)()

	d := &Cloud189{client: resty.New()}
	d.Addition.Cookie = "SSON=sson-abc"
	err := d.newLogin()
	if err == nil || !strings.Contains(err.Error(), "Cookie 已失效") {
		t.Fatalf("登录页应判未登录并报诊断错误: %v", err)
	}
	if fs.loginSubmit.Load() != 0 {
		t.Fatal("无账号密码不得进入 loginSubmit")
	}
}

// TestWebMainRedirectNotLoggedIn 302 → 不判已登录，走兜底。
func TestWebMainRedirectNotLoggedIn(t *testing.T) {
	fs := newFakeLoginServer(t, true)
	fs.webMainMode.Store("redirect")
	defer withOverriddenBases(fs)()

	d := &Cloud189{client: resty.New()}
	d.Addition.Cookie = "SSON=sson-abc"
	if err := d.newLogin(); err == nil {
		t.Fatal("302 登录页不应判已登录")
	}
}

// TestIPBoundError 天翼 IP 绑定错误 → 可操作文案（含 cookiesIp/curIp 与建议）。
func TestIPBoundError(t *testing.T) {
	err := ipBoundError("check ip error - curIp=202.105.12.218, cookiesIp=202.105.12.222")
	msg := err.Error()
	for _, want := range []string{"登录 IP 绑定", "cookiesIp=202.105.12.222", "curIp=202.105.12.218",
		"关闭代理/VPN", "用户名密码"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("IP 绑定错误缺 %q: %v", want, msg)
		}
	}
}
