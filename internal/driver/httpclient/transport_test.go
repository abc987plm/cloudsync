package httpclient

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestBuildTransportThreeProxyModes 对应 T-04 验收点⑤：三态代理必须真的落到 Transport 上。
func TestBuildTransportThreeProxyModes(t *testing.T) {
	t.Run("system 继承环境代理", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "http://proxy.local:8080")
		t.Setenv("http_proxy", "http://proxy.local:8080")
		tr, err := BuildTransport(Config{Mode: model.ProxySystem})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		if tr.Proxy == nil {
			t.Fatal("system 模式必须设置 ProxyFromEnvironment")
		}
		// 空 Mode 等价于 system。
		tr2, err := BuildTransport(Config{})
		if err != nil || tr2.Proxy == nil {
			t.Fatalf("空 Mode 应等价 system: %v", err)
		}
	})

	t.Run("direct 绕开代理", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "http://proxy.local:8080")
		tr, err := BuildTransport(Config{Mode: model.ProxyDirect})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		if tr.Proxy != nil {
			t.Fatal("direct 模式的 Proxy 必须为 nil（不受环境变量影响）")
		}
	})

	t.Run("custom http 代理", func(t *testing.T) {
		tr, err := BuildTransport(Config{Mode: model.ProxyCustom, ProxyURL: "http://user:pass@127.0.0.1:3128"})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		req, _ := http.NewRequest(http.MethodGet, "http://example.com/x", nil)
		u, err := tr.Proxy(req)
		if err != nil || u == nil {
			t.Fatalf("custom 代理未生效: %v", err)
		}
		if u.Host != "127.0.0.1:3128" || u.Scheme != "http" {
			t.Fatalf("代理地址错误: %s", u)
		}
		if u.User == nil || u.User.Username() != "user" {
			t.Fatalf("代理凭证丢失: %v", u.User)
		}
	})

	t.Run("custom socks5 代理", func(t *testing.T) {
		tr, err := BuildTransport(Config{Mode: model.ProxyCustom, ProxyURL: "socks5://127.0.0.1:1080"})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		req, _ := http.NewRequest(http.MethodGet, "http://example.com/x", nil)
		u, err := tr.Proxy(req)
		if err != nil || u == nil || u.Scheme != "socks5" {
			t.Fatalf("socks5 代理未生效: %v %v", u, err)
		}
		// 省略 scheme 时默认补 http://。
		tr2, err := BuildTransport(Config{Mode: model.ProxyCustom, ProxyURL: "127.0.0.1:8080"})
		if err != nil {
			t.Fatalf("无 scheme 的代理应被接受: %v", err)
		}
		u2, _ := tr2.Proxy(req)
		if u2 == nil || u2.Scheme != "http" {
			t.Fatalf("缺省 scheme 应为 http: %v", u2)
		}
	})

	t.Run("非法参数", func(t *testing.T) {
		if _, err := BuildTransport(Config{Mode: model.ProxyMode("bogus")}); err == nil {
			t.Fatal("非法代理模式应报错")
		}
		if _, err := BuildTransport(Config{Mode: model.ProxyCustom}); err == nil {
			t.Fatal("custom 模式缺 URL 应报错")
		}
		if _, err := BuildTransport(Config{Mode: model.ProxyCustom, ProxyURL: "ftp://x:1"}); err == nil {
			t.Fatal("不支持的代理协议应报错")
		}
		if _, err := BuildTransport(Config{Mode: model.ProxyCustom, ProxyURL: "http://"}); err == nil {
			t.Fatal("缺主机的代理应报错")
		}
	})

	t.Run("连接复用参数", func(t *testing.T) {
		tr, err := BuildTransport(Config{Mode: model.ProxyDirect})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		if tr.MaxIdleConnsPerHost != defaultMaxIdleConnsPerHost {
			t.Fatalf("MaxIdleConnsPerHost = %d，期望 %d", tr.MaxIdleConnsPerHost, defaultMaxIdleConnsPerHost)
		}
		if tr.MaxIdleConnsPerHost != 16 {
			t.Fatalf("SSD 要求每主机 16 条空闲连接，实际 %d", tr.MaxIdleConnsPerHost)
		}
		custom, err := BuildTransport(Config{Mode: model.ProxyDirect, MaxIdleConnsPerHost: 4})
		if err != nil || custom.MaxIdleConnsPerHost != 4 {
			t.Fatalf("覆盖值未生效: %v %d", err, custom.MaxIdleConnsPerHost)
		}
		if tr.ExpectContinueTimeout <= 0 || tr.TLSHandshakeTimeout <= 0 {
			t.Fatal("超时参数未设置")
		}
	})
}

// TestCertFingerprintPinning 校验自签名证书指纹固定：指纹匹配放行，不匹配报 NET_TLS。
func TestCertFingerprintPinning(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	cert := srv.Certificate()
	sum := sha256.Sum256(cert.Raw)
	good := hex.EncodeToString(sum[:])
	// 带冒号的大写形式也必须被接受（用户从浏览器复制过来的格式）。
	upper := strings.ToUpper(good)
	var colon strings.Builder
	for i := 0; i < len(upper); i += 2 {
		if i > 0 {
			colon.WriteByte(':')
		}
		colon.WriteString(upper[i : i+2])
	}

	// 指纹匹配：请求应成功。
	c, err := New(Config{Mode: model.ProxyDirect, CertFingerprint: colon.String()})
	if err != nil {
		t.Fatalf("构造客户端失败: %v", err)
	}
	defer c.Close()
	resp, err := c.Do(context.Background(), mustReq(t, srv.URL), nil)
	if err != nil {
		t.Fatalf("指纹匹配时请求应成功: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	// 指纹不匹配：必须拒绝（防中间人）。
	bad := strings.Repeat("00", 32)
	c2, err := New(Config{Mode: model.ProxyDirect, CertFingerprint: bad})
	if err != nil {
		t.Fatalf("构造客户端失败: %v", err)
	}
	defer c2.Close()
	_, err = c2.Do(context.Background(), mustReq(t, srv.URL), nil)
	if err == nil {
		t.Fatal("指纹不匹配必须拒绝")
	}
	if code := model.CodeOf(err); code != model.CodeNetTLS {
		t.Fatalf("错误码 = %s，期望 %s", code, model.CodeNetTLS)
	}
	_ = cert
}

// TestDoRetriesOnServerError 校验 5xx 幂等请求会自动重试并最终成功。
func TestDoRetriesOnServerError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("recovered"))
	}))
	defer srv.Close()

	c, err := New(Config{Mode: model.ProxyDirect})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	defer c.Close()
	resp, err := c.Do(context.Background(), mustReq(t, srv.URL), nil)
	if err != nil {
		t.Fatalf("重试后应成功: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "recovered" {
		t.Fatalf("响应体 = %q", body)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("调用次数 = %d，期望 2（1 次失败 + 1 次成功）", got)
	}
	// 指标里应记录一次"经重试"的样本。
	found := false
	for _, h := range c.Metrics().Snapshot() {
		if h.Retries > 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("指标未记录重试样本")
	}
}

// TestDoNoRetryOnPost 非幂等请求不得自动重试（避免重复建目录/重复删除）。
func TestDoNoRetryOnPost(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "boom", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c, _ := New(Config{Mode: model.ProxyDirect})
	defer c.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("x"))
	resp, err := c.Do(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("不应返回网络错误: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("POST 被重试了 %d 次", got)
	}
}

// TestDoRetryPropfindOn503 PROPFIND 只读不落库，必须允许自动重试
// （WebDAV 驱动的目录枚举在 503 瞬断时不得直接失败）。
func TestDoRetryPropfindOn503(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "boom", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
	}))
	defer srv.Close()

	c, _ := New(Config{Mode: model.ProxyDirect})
	defer c.Close()
	req, _ := http.NewRequest("PROPFIND", srv.URL, nil)
	resp, err := c.Do(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("PROPFIND 重试后应成功: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("调用次数 = %d，期望 2（1 次 503 + 1 次成功）", got)
	}
}

// TestDoBodyFactoryReplay 校验每次重试都通过 bodyFactory 重建请求体（可分片上传重试）。
func TestDoBodyFactoryReplay(t *testing.T) {
	var calls int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "retry", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c, _ := New(Config{Mode: model.ProxyDirect})
	defer c.Close()
	req, _ := http.NewRequest(http.MethodPut, srv.URL, nil)
	factory := func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("payload")), nil
	}
	resp, err := c.Do(context.Background(), req, factory)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	_ = resp.Body.Close()
	if len(bodies) != 2 {
		t.Fatalf("应重放 2 次请求体，实际 %d", len(bodies))
	}
	for i, b := range bodies {
		if b != "payload" {
			t.Fatalf("第 %d 次请求体 = %q（body 未被重建）", i+1, b)
		}
	}
}

// TestDoRetryAfterHeader 校验服务端 Retry-After 被优先采用（含 HTTP 日期形式）。
func TestDoRetryAfterHeader(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c, _ := New(Config{Mode: model.ProxyDirect})
	defer c.Close()
	start := time.Now()
	resp, err := c.Do(context.Background(), mustReq(t, srv.URL), nil)
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	_ = resp.Body.Close()
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("未遵守 Retry-After=1s，仅等待 %s", elapsed)
	}
}

// TestDoCtxCancelDuringBackoff 退避期间取消 ctx 必须立刻返回 NET_TIMEOUT。
func TestDoCtxCancelDuringBackoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c, _ := New(Config{Mode: model.ProxyDirect})
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Do(ctx, mustReq(t, srv.URL), nil)
	if err == nil {
		t.Fatal("应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("取消未生效，耗时 %s", elapsed)
	}
	if code := model.CodeOf(err); code != model.CodeNetTimeout {
		t.Fatalf("错误码 = %s，期望 %s", code, model.CodeNetTimeout)
	}
}

// TestDoConnectionError 连接被拒必须归一成网络类错误（可重试）。
func TestDoConnectionError(t *testing.T) {
	// 取一个已关闭的端口。
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	c, _ := New(Config{Mode: model.ProxyDirect, Timeout: 500 * time.Millisecond})
	defer c.Close()
	_, err = c.Do(context.Background(), mustReq(t, "http://"+addr+"/x"), nil)
	if err == nil {
		t.Fatal("应返回错误")
	}
	if code := model.CodeOf(err); code == "" {
		t.Fatalf("错误未被归一为 AppError: %v", err)
	}
	if !model.RetryableOf(err) {
		t.Fatalf("连接失败应为可重试，实际 code=%s", model.CodeOf(err))
	}
}

// TestParseRetryAfter 覆盖 RFC 7231 的两种格式与边界。
func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		header string
		want   time.Duration
	}{
		{"", 0},
		{"   ", 0},
		{"0", 0},
		{"-5", 0},
		{"3", 3 * time.Second},
		{"120", 2 * time.Minute},
		{"86400", time.Hour}, // 超过 1 小时必须截断
		{"abc", 0},
		{now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second},
		{now.Add(-30 * time.Second).Format(http.TimeFormat), 0},
		{now.Add(2 * time.Hour).Format(http.TimeFormat), time.Hour},
		{now.Add(90 * time.Second).Format(time.RFC1123), 90 * time.Second},
	}
	for _, c := range cases {
		if got := ParseRetryAfter(c.header, now); got != c.want {
			t.Fatalf("ParseRetryAfter(%q) = %s，期望 %s", c.header, got, c.want)
		}
	}
}

// TestBackoffDeterministic 抖动必须是确定性的（可断言、无随机源）。
func TestBackoffDeterministic(t *testing.T) {
	p := DefaultRetryPolicy()
	first := p.Backoff(1)
	second := p.Backoff(1)
	if first != second {
		t.Fatalf("同参数退避不稳定: %s vs %s", first, second)
	}
	if first <= 0 || first > p.BaseDelay {
		t.Fatalf("第 1 次退避 = %s，应 ≤ BaseDelay(%s) 且 > 0", first, p.BaseDelay)
	}
	if p.Backoff(2) <= first {
		t.Fatalf("退避应递增: %s vs %s", p.Backoff(2), first)
	}
	if p.Backoff(3) <= p.Backoff(2) {
		t.Fatalf("第 3 次退避应大于第 2 次: %s vs %s", p.Backoff(3), p.Backoff(2))
	}
	// 抖动幅度不超过 ±JitterPct%：第 3 次基准为 2s，落在 [1.6s, 2.4s]。
	b3 := p.Backoff(3)
	if b3 < 1600*time.Millisecond || b3 > 2400*time.Millisecond {
		t.Fatalf("第 3 次退避 %s 超出 ±20%% 抖动范围", b3)
	}
	// 上限截断。
	if got := p.Backoff(100); got > p.MaxDelay {
		t.Fatalf("退避超上限: %s > %s", got, p.MaxDelay)
	}
}

// TestIsIdempotent 幂等判定（决定能否自动重试）。
func TestIsIdempotent(t *testing.T) {
	idem := []string{"GET", "get", "HEAD", "PUT", "DELETE", "OPTIONS", "PROPFIND"}
	for _, m := range idem {
		if !IsIdempotent(m) {
			t.Fatalf("%s 应幂等", m)
		}
	}
	for _, m := range []string{"POST", "PATCH", "post"} {
		if IsIdempotent(m) {
			t.Fatalf("%s 不应幂等", m)
		}
	}
}

// TestMetricsSnapshot 校验按主机的成功率与 P95 统计。
func TestMetricsSnapshot(t *testing.T) {
	m := NewMetrics()
	for i := 1; i <= 100; i++ {
		m.Observe("api.example.com", time.Duration(i)*time.Millisecond, i%4 != 0, i > 50)
	}
	snaps := m.Snapshot()
	if len(snaps) != 1 {
		t.Fatalf("主机数 = %d", len(snaps))
	}
	s := snaps[0]
	if s.Host != "api.example.com" || s.Total != 100 {
		t.Fatalf("基础计数异常: %+v", s)
	}
	if s.Success != 75 || s.Fail != 25 {
		t.Fatalf("成功/失败统计异常: %+v", s)
	}
	if s.Retries != 50 {
		t.Fatalf("重试统计异常: %+v", s)
	}
	if s.P95Ms < 94 || s.P95Ms > 97 {
		t.Fatalf("P95 = %.2f，期望 ~95", s.P95Ms)
	}
	if rate := float64(s.Success) / float64(s.Total); rate < 0.74 || rate > 0.76 {
		t.Fatalf("成功率 = %.2f", rate)
	}
	if got := m.GlobalP95Ms(); got < 94 || got > 97 {
		t.Fatalf("全局 P95 = %.2f", got)
	}
	m.Reset()
	if len(m.Snapshot()) != 0 {
		t.Fatal("Reset 未清空指标")
	}
}

// mustReq 构造一个 GET 请求（URL 非法时直接 FAIL）。
func mustReq(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	return req
}

// 编译期断言：避免 tls 包被误删（指纹固定依赖 TLS 配置）。
var _ = tls.VersionTLS12

// 便于调试的格式化辅助。
var _ = fmt.Sprintf
