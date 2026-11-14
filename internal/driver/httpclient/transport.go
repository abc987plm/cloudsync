package httpclient

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// 连接池与超时的默认值（SDD §3.5 / §17.3）。
const (
	// defaultTimeout 是单次请求的整体超时（元数据 30s）。
	defaultTimeout = 30 * time.Second
	// defaultMaxIdleConnsPerHost 是每主机空闲连接数。
	// 设为 16 是因为分片上传/下载会在同一主机上开 8–16 条连接，
	// 用 Go 默认的 2 会导致每次请求都重新握手（TLS 握手 ≈ 100ms，直接影响吞吐）。
	defaultMaxIdleConnsPerHost = 16
	// defaultMaxIdleConns 是全局空闲连接上限。
	defaultMaxIdleConns = 128
	// idleConnTimeout 是空闲连接回收时间。
	idleConnTimeout = 90 * time.Second
	// tlsHandshakeTimeout 是 TLS 握手超时。
	tlsHandshakeTimeout = 10 * time.Second
	// expectContinueTimeout 是 100-continue 等待时间（大文件上传用）。
	expectContinueTimeout = 3 * time.Second
)

// Config 是 HTTP 客户端的构造参数。
type Config struct {
	// Mode 是三态代理：system / custom / direct。
	Mode model.ProxyMode
	// ProxyURL 在 Mode=custom 时必填，支持 http/https/socks5。
	ProxyURL string
	// Timeout 是单次请求超时；0 用默认 30s。
	Timeout time.Duration
	// CertFingerprint 是用户已信任的自签名证书 SHA-256 指纹（hex，可带冒号）。
	// 非空时启用"指纹固定"模式：只信任指纹匹配的证书，其余一律拒绝。
	CertFingerprint string
	// InsecureSkipVerify 仅供单测（生产禁用；有 lint 规则拦截）。
	InsecureSkipVerify bool
	// MaxIdleConnsPerHost 覆盖默认 16。
	MaxIdleConnsPerHost int
}

// BuildTransport 按三态代理配置构造 *http.Transport。
//
// 三态的语义边界（openapi Account.proxyMode）：
//   - system：继承环境/系统代理（ProxyFromEnvironment）；
//   - direct：强制直连，绕开系统代理（Proxy=nil）；
//   - custom：使用给定 URL（http/https/socks5）。
func BuildTransport(cfg Config) (*http.Transport, error) {
	idlePerHost := cfg.MaxIdleConnsPerHost
	if idlePerHost <= 0 {
		idlePerHost = defaultMaxIdleConnsPerHost
	}
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          defaultMaxIdleConns,
		MaxIdleConnsPerHost:   idlePerHost,
		MaxConnsPerHost:       0, // 0 = 不限，由传输引擎的闸门控制并发
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ExpectContinueTimeout: expectContinueTimeout,
		ForceAttemptHTTP2:     true,
	}

	switch cfg.Mode {
	case "", model.ProxySystem:
		tr.Proxy = http.ProxyFromEnvironment
	case model.ProxyDirect:
		tr.Proxy = nil
	case model.ProxyCustom:
		u, err := parseProxyURL(cfg.ProxyURL)
		if err != nil {
			return nil, err
		}
		tr.Proxy = http.ProxyURL(u)
	default:
		return nil, model.E(model.CodeParamInvalid, "非法代理模式: %s", cfg.Mode)
	}

	if cfg.CertFingerprint != "" || cfg.InsecureSkipVerify {
		// 指纹固定模式必须同时跳过 CA 链校验：
		// 用户提供的自签名证书本就不在系统信任库里，若保留默认校验，
		// 请求会先因 "unknown authority" 失败，指纹校验根本轮不到执行。
		// 安全性由 VerifyPeerCertificate 的指纹比对保证——它比 CA 链校验更严格
		//（只认那一张证书，任何中间人签发的合法证书都会被拒）。
		skipVerify := cfg.InsecureSkipVerify || cfg.CertFingerprint != ""
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: skipVerify, //nolint:gosec // 见上：指纹固定时以 pin 替代链校验
		}
		if cfg.CertFingerprint != "" {
			want := normalizeFingerprint(cfg.CertFingerprint)
			tlsCfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				if len(rawCerts) == 0 {
					return model.E(model.CodeNetTLS, "服务端未提供证书")
				}
				got := sha256Fingerprint(rawCerts[0])
				if got != want {
					return model.E(model.CodeNetTLS,
						"证书指纹不匹配：期望 %s，实际 %s（可能存在中间人风险）", want, got)
				}
				return nil
			}
		}
		tr.TLSClientConfig = tlsCfg
	}
	return tr, nil
}

// parseProxyURL 解析并校验代理地址。
func parseProxyURL(raw string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, model.E(model.CodeParamInvalid, "自定义代理模式必须提供代理地址")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, model.Wrap(model.CodeParamInvalid, err, "代理地址非法: %s", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, model.E(model.CodeParamInvalid, "不支持的代理协议: %s", u.Scheme)
	}
	if u.Host == "" {
		return nil, model.E(model.CodeParamInvalid, "代理地址缺少主机: %s", raw)
	}
	return u, nil
}

// normalizeFingerprint 去掉冒号与空格并转小写，便于与计算结果比对。
func normalizeFingerprint(fp string) string {
	out := strings.ToLower(fp)
	out = strings.ReplaceAll(out, ":", "")
	out = strings.ReplaceAll(out, " ", "")
	return out
}

// sha256Fingerprint 计算证书 DER 的 sha256 指纹（hex 小写）。
func sha256Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// Client 是统一 HTTP 客户端：代理三态 + 连接复用 + 重试 + 指标。
type Client struct {
	http    *http.Client
	metrics *Metrics
	cfg     Config
}

// New 构造客户端。返回的 Client 可并发安全使用。
func New(cfg Config) (*Client, error) {
	tr, err := BuildTransport(cfg)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{
		http:    &http.Client{Transport: tr, Timeout: timeout},
		metrics: NewMetrics(),
		cfg:     cfg,
	}, nil
}

// Metrics 返回客户端指标容器。
func (c *Client) Metrics() *Metrics { return c.metrics }

// HTTP 返回底层 http.Client（需要流式读写或自定义 CheckRedirect 时使用）。
func (c *Client) HTTP() *http.Client { return c.http }

// Close 关闭空闲连接。
func (c *Client) Close() {
	if tr, ok := c.http.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

// Do 执行请求，失败按策略重试（仅幂等方法、仅网络/限流/5xx 类错误）。
//
// 调用方必须在每次重试时重新构造请求体（body 已被消费），
// 因此本函数要求 bodyFactory 而不是 *http.Request：这是"重试必须能重放 body"
// 这条硬约束在类型层面的落地。
func (c *Client) Do(ctx context.Context, req *http.Request, bodyFactory func() (io.ReadCloser, error)) (*http.Response, error) {
	if req == nil {
		return nil, model.E(model.CodeParamInvalid, "请求不得为空")
	}
	policy := DefaultRetryPolicy()
	if !IsIdempotent(req.Method) {
		// 非幂等请求不自动重试：重试可能造成重复创建/重复删除。
		policy.MaxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if bodyFactory != nil {
			body, err := bodyFactory()
			if err != nil {
				return nil, model.Wrap(model.CodeLocalFileLocked, err, "重新构造请求体失败")
			}
			req.Body = body
		}
		start := time.Now()
		resp, err := c.http.Do(req.WithContext(ctx))
		elapsed := time.Since(start)
		if err != nil {
			c.metrics.Observe(req.URL.Host, elapsed, false, attempt > 1)
			lastErr = classifyNetError(err)
			if attempt == policy.MaxAttempts || !CanRetryError(lastErr) {
				return nil, lastErr
			}
			if waitErr := sleepCtx(ctx, policy.Backoff(attempt)); waitErr != nil {
				return nil, lastErr
			}
			continue
		}
		c.metrics.Observe(req.URL.Host, elapsed, resp.StatusCode < 400, attempt > 1)
		if resp.StatusCode < 400 || attempt == policy.MaxAttempts || !shouldRetryStatus(resp.StatusCode) {
			return resp, nil
		}
		// 需要重试：先按 Retry-After 退避，再丢弃并关闭当前响应体。
		wait := ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if wait <= 0 {
			wait = policy.Backoff(attempt)
		} else if wait > policy.MaxDelay {
			wait = policy.MaxDelay
		}
		drainAndClose(resp)
		if sleepErr := sleepCtx(ctx, wait); sleepErr != nil {
			return nil, model.Wrap(model.CodeNetTimeout, sleepErr, "退避等待被取消")
		}
	}
	if lastErr == nil {
		lastErr = model.E(model.CodeNetTimeout, "请求失败")
	}
	return nil, lastErr
}

// classifyNetError 把 net/http 的错误归一为九族错误码。
func classifyNetError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return model.Wrap(model.CodeNetTimeout, err, "网络请求超时")
	case strings.Contains(msg, "no such host") || strings.Contains(msg, "name resolution"):
		return model.Wrap(model.CodeNetDNS, err, "域名解析失败")
	case strings.Contains(msg, "tls") || strings.Contains(msg, "certificate"):
		return model.Wrap(model.CodeNetTLS, err, "TLS 握手或证书校验失败")
	case strings.Contains(msg, "connection reset") || strings.Contains(msg, "broken pipe"):
		return model.Wrap(model.CodeNetReset, err, "连接被重置")
	default:
		return model.Wrap(model.CodeNetReset, err, "网络错误")
	}
}

// drainAndClose 读掉少量响应体后关闭，保证连接可被复用。
func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
	_ = resp.Body.Close()
}

// sleepCtx 是可被 ctx 打断的 sleep。
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// String 返回客户端的一句话描述（日志用，不含代理凭证）。
func (c *Client) String() string {
	mode := c.cfg.Mode
	if mode == "" {
		mode = model.ProxySystem
	}
	return fmt.Sprintf("httpclient{mode=%s}", mode)
}
