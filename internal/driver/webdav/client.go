// 本文件承载 WebDAV 的协议客户端（PROPFIND/GET/PUT/MKCOL/MOVE/COPY/DELETE）。
//
// 设计边界：
//   - 本层**只管 HTTP 与 XML**，不碰 model.CloudPath 的转义规则（那是 fileops.go 的事），
//     也不做重试/退避（那是 httpclient 的事）。参数 rel 一律是**未转义的原始相对路径**；
//   - 鉴权只做 Basic：Digest 需要额外一次 401 挑战往返与 MD5 摘要计算，
//     放到 M2 单独实现（当前遇到 digest 会在 Init 期明确报错，而不是运行期随机 401）；
//   - 所有导出/半导出方法都返回 *model.AppError 或包装后的错误，绝不裸返回 url.Error。

package webdav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/httpclient"
	"github.com/cloudsync/drive/internal/model"
)

// userAgent 是请求的 UA；部分服务端（如坚果云）会按 UA 分流限速策略。
const userAgent = "CloudSyncDrive/1.0 (WebDAV)"

// authMode 是 WebDAV 的鉴权方式。
type authMode string

// 鉴权方式枚举。
const (
	// authBasic HTTP Basic（RFC 7617）。
	authBasic authMode = "basic"
	// authNone 匿名访问（极少见，但局域网 NAS 存在）。
	authNone authMode = "none"
	// authDigest HTTP Digest（RFC 7616）。当前未实现，Init 期直接报错。
	authDigest authMode = "digest"
)

// parseAuthMode 解析设置项；空串视为 basic。
func parseAuthMode(s string) (authMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(authBasic):
		return authBasic, nil
	case "none", "anonymous", "anonymous_read":
		return authNone, nil
	case string(authDigest):
		return authDigest, nil
	default:
		return "", model.E(model.CodeParamInvalid, "未知的 WebDAV 鉴权方式: %q", s)
	}
}

// clientConfig 是 WebDAV 客户端的构造参数。
type clientConfig struct {
	// baseURL 是用户填的服务器地址（如 https://dav.example.com/remote.php/dav/files/alice）。
	baseURL string
	// root 是附加在 baseURL 之下的子目录（可为空）。
	root string
	// user / pass 是 Basic 凭据。
	user string
	pass string
	// mode 是鉴权方式。
	mode authMode
	// proxyMode / proxyURL 是三态代理配置。
	proxyMode model.ProxyMode
	proxyURL  string
	// fingerprint 是用户已信任的自签证书 SHA-256 指纹（hex，可带冒号）。
	fingerprint string
	// timeout 是元数据请求超时；0 用 driver.DefaultTimeout。
	timeout time.Duration
}

// client 是 WebDAV 协议客户端。
type client struct {
	hc *httpclient.Client
	// base 是 baseURL + root 的 URL，Path 末尾保证带 "/"。
	base *url.URL
	// basePath 是 base 的解码形态路径（末尾带 "/"），用于把 href 换算成相对路径。
	basePath string
	user     string
	pass     string
	mode     authMode
	timeout  time.Duration
}

// newClient 构造并校验客户端。
func newClient(cfg clientConfig) (*client, error) {
	if strings.TrimSpace(cfg.baseURL) == "" {
		return nil, model.E(model.CodeParamInvalid, "WebDAV 地址（url）不得为空")
	}
	u, err := url.Parse(strings.TrimSpace(cfg.baseURL))
	if err != nil {
		return nil, model.Wrap(model.CodeParamInvalid, err, "WebDAV 地址无法解析: %s", cfg.baseURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, model.E(model.CodeParamInvalid,
			"WebDAV 地址必须以 http:// 或 https:// 开头，实际 %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, model.E(model.CodeParamInvalid, "WebDAV 地址缺少主机名: %s", cfg.baseURL)
	}
	if cfg.mode == authDigest {
		return nil, model.E(model.CodeDriverUnsupported,
			"WebDAV Digest 鉴权将在 M2 提供；请改用 Basic（Nextcloud/坚果云均支持应用专用密码）")
	}
	if cfg.mode == authBasic && cfg.user == "" && cfg.pass == "" {
		return nil, model.E(model.CodeParamInvalid, "Basic 鉴权必须提供用户名与密码")
	}

	basePath := strings.TrimSuffix(u.Path, "/")
	if root := strings.TrimSpace(cfg.root); root != "" {
		basePath += "/" + strings.Trim(root, "/")
	}
	if basePath == "" {
		basePath = "/"
	}
	if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}
	base := *u
	base.Path = basePath
	base.RawPath = ""
	base.RawQuery = ""
	base.Fragment = ""

	timeout := cfg.timeout
	if timeout <= 0 {
		timeout = driver.DefaultTimeout
	}

	hc, err := httpclient.New(httpclient.Config{
		Mode:            cfg.proxyMode,
		ProxyURL:        cfg.proxyURL,
		Timeout:         timeout,
		CertFingerprint: cfg.fingerprint,
	})
	if err != nil {
		return nil, err
	}
	// 关键：清掉 http.Client 的整体超时。
	//
	// http.Client.Timeout 覆盖"连接 + 写完请求体 + 读完响应体"的全过程，
	// 一个 500MB 的上传在 30s 内绝不可能完成；留着它等于把大文件永久失败。
	// 元数据调用改为各自用 WithTimeout（见 metaCtx），传输调用由上层 ctx 控制。
	hc.HTTP().Timeout = 0

	return &client{
		hc:       hc,
		base:     &base,
		basePath: basePath,
		user:     cfg.user,
		pass:     cfg.pass,
		mode:     cfg.mode,
		timeout:  timeout,
	}, nil
}

// close 释放空闲连接。
func (c *client) close() {
	if c == nil || c.hc == nil {
		return
	}
	c.hc.Close()
}

// baseURL 返回 base 的展示形态（不含末尾 "/"）。
func (c *client) baseURL() string { return strings.TrimSuffix(c.base.String(), "/") }

// metaCtx 为元数据调用加上统一超时。
func (c *client) metaCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout)
}

// url 返回相对路径对应的绝对 URL。
//
// 实现要点：只设置 u.Path（**解码形态**），并清空 RawPath，
// 让 net/url 自己按 encodePath 规则做百分号编码。这样文件名里的
// 空格 / # / % / 中文都能正确编码，而我们不必手写编码表。
func (c *client) url(rel string) *url.URL {
	u := *c.base
	u.Path = c.basePath + rel
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return &u
}

// doRaw 发送一次请求；返回的响应体由调用方负责关闭。
//
// bodyLen 是请求体长度（未知用 -1）；factory 为 nil 表示无请求体。
// factory 而不是 io.Reader 是 httpclient 的硬约束：重试必须能重放请求体。
func (c *client) doRaw(ctx context.Context, method, rel string, hdr http.Header,
	bodyLen int64, factory func() (io.ReadCloser, error)) (*http.Response, error) {
	u := c.url(rel)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, model.Wrap(model.CodeParamInvalid, err,
			"构造 WebDAV 请求失败: %s %s", method, rel)
	}
	if hdr != nil {
		req.Header = hdr.Clone()
	}
	req.Header.Set("User-Agent", userAgent)
	if c.mode == authBasic {
		req.SetBasicAuth(c.user, c.pass)
	}
	req.ContentLength = bodyLen
	resp, err := c.hc.Do(ctx, req, factory)
	if err != nil {
		return nil, normalizeCtxErr(ctx, err)
	}
	return resp, nil
}

// normalizeCtxErr 把"因 ctx 结束而失败"的错误归一为 NET_CANCELED / NET_TIMEOUT。
//
// 为什么需要它：httpclient 的 classifyNetError 只能看错误字符串，
// context.Canceled 的文案（"context canceled"）不命中它的任何分支，
// 会被归成 NET_RESET —— 那是**可重试**的错误。用户点"取消"后任务立刻被重新
// 排队，是最典型的幽灵任务来源，所以这里按 ctx 的真实状态覆盖一次。
func normalizeCtxErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	switch ctx.Err() {
	case context.Canceled:
		return model.Wrap(model.CodeNetCanceled, err, "WebDAV 操作已被取消")
	case context.DeadlineExceeded:
		return model.Wrap(model.CodeNetTimeout, err, "WebDAV 操作超时")
	}
	return err
}

// drain 关闭响应体（顺带丢弃剩余字节，保证连接可复用）。
func drain(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// readBody 读取响应体（带上限），用于错误摘要与 XML 解析。
func readBody(resp *http.Response, limit int64) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, model.Wrap(model.CodeNetReset, err, "读取 WebDAV 响应体失败")
	}
	return raw, nil
}

// propfind 发送 PROPFIND 并把响应解析为 multistatus。
//
// depth 取 0（只取自身）或 1（自身 + 直接子项）。
func (c *client) propfind(ctx context.Context, rel string, depth int) (*multiStatus, error) {
	mctx, cancel := c.metaCtx(ctx)
	defer cancel()

	hdr := http.Header{}
	hdr.Set("Depth", strconv.Itoa(depth))
	hdr.Set("Content-Type", `application/xml; charset="utf-8"`)
	body := propfindBody
	resp, err := c.doRaw(mctx, "PROPFIND", rel, hdr, int64(len(body)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	})
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusMultiStatus:
	default:
		raw, _ := readBody(resp, 8<<10)
		return nil, mapStatusError("PROPFIND", resp.StatusCode, resp.Header, raw)
	}
	// 流式解析：不再把整个响应读进内存，也不再有 16MB 静默截断
	//（大目录见 xml.go 的 parseMultiStatusStream 与 maxPropfindEntries）。
	defer func() { _ = resp.Body.Close() }()
	return parseMultiStatusStream(resp.Body)
}

// propfindOne 对单个路径做 Depth:0 探测并转换成 CloudEntry。
func (c *client) propfindOne(ctx context.Context, rel string) (*model.CloudEntry, error) {
	ms, err := c.propfind(ctx, rel, 0)
	if err != nil {
		return nil, err
	}
	if len(ms.Responses) == 0 {
		return nil, model.E(model.CodeCloudNotFound, "WebDAV 未返回 %q 的属性", rel)
	}
	ent, err := c.entryOf(ms.Responses[0])
	if err != nil {
		return nil, err
	}
	return &ent, nil
}

// entryOf 把一条 davResponse 转换成 model.CloudEntry。
func (c *client) entryOf(r davResponse) (model.CloudEntry, error) {
	rel, err := hrefToRel(r.Href, c.basePath)
	if err != nil {
		return model.CloudEntry{}, wrapBadHref(err)
	}
	prop := r.mergeProp()
	name := baseName(rel)
	if name == "" {
		name = strings.TrimSpace(prop.DisplayName)
	}
	ent := model.CloudEntry{
		Name:      name,
		IsDir:     prop.isDir(),
		Mtime:     parseDAVTime(prop.LastModified),
		CreatedAt: parseDAVTime(prop.CreationDate),
		CloudID:   rel,
		Hash:      trimETag(prop.ETag),
		HashAlgo:  "etag",
	}
	if ent.IsDir {
		ent.Size = 0
		ent.SizeKnown = true
	} else {
		size := parseDAVInt(prop.ContentLength)
		ent.Size = size
		ent.SizeKnown = size >= 0
	}
	if ent.Mtime == 0 && ent.CreatedAt != 0 {
		ent.Mtime = ent.CreatedAt
	}
	return ent, nil
}

// get 发起 GET（可选 Range）。返回的响应体由调用方关闭。
func (c *client) get(ctx context.Context, rel string, rng *model.ByteRange) (*http.Response, error) {
	hdr := http.Header{}
	if rng != nil && rng.Valid() {
		hdr.Set("Range", fmt.Sprintf("bytes=%d-%d", rng.Start, rng.End()-1))
	}
	return c.doRaw(ctx, "GET", rel, hdr, 0, nil)
}

// put 整文件 PUT；返回响应头（用于取 ETag / Last-Modified）。
//
// size 语义：0 = 空文件（无请求体）；-1 = 长度未知（走 chunked）；
// >0 = 定长。factory 会在每次重试时被重新调用以重放内容。
func (c *client) put(ctx context.Context, rel string, size int64,
	factory func() (io.ReadCloser, error)) (http.Header, error) {
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/octet-stream")
	if size == 0 {
		factory = nil
	}
	resp, err := c.doRaw(ctx, "PUT", rel, hdr, size, factory)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		out := resp.Header.Clone()
		drain(resp)
		return out, nil
	}
	raw, _ := readBody(resp, 8<<10)
	return nil, mapStatusError("PUT", resp.StatusCode, resp.Header, raw)
}

// mkcol 创建集合（目录）。
//
// RFC 4918 §9.3.1：目标已存在时返回 405，因此在 Mkdir 语义下映射为 CLOUD_CONFLICT。
func (c *client) mkcol(ctx context.Context, rel string) error {
	mctx, cancel := c.metaCtx(ctx)
	defer cancel()
	resp, err := c.doRaw(mctx, "MKCOL", rel, nil, 0, nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		drain(resp)
		return nil
	case http.StatusMethodNotAllowed:
		drain(resp)
		return model.E(model.CodeCloudConflict, "云端已存在同名对象: %s", rel)
	}
	raw, _ := readBody(resp, 8<<10)
	return mapStatusError("MKCOL", resp.StatusCode, resp.Header, raw)
}

// move 发起 MOVE（同目录内即重命名）。
func (c *client) move(ctx context.Context, from, to string, overwrite bool) error {
	return c.moveOrCopy(ctx, "MOVE", from, to, overwrite)
}

// copyReq 发起 COPY。
func (c *client) copyReq(ctx context.Context, from, to string, overwrite bool) error {
	return c.moveOrCopy(ctx, "COPY", from, to, overwrite)
}

// moveOrCopy 是 MOVE/COPY 的共同实现。
func (c *client) moveOrCopy(ctx context.Context, method, from, to string, overwrite bool) error {
	mctx, cancel := c.metaCtx(ctx)
	defer cancel()

	hdr := http.Header{}
	hdr.Set("Destination", c.url(to).String())
	if overwrite {
		hdr.Set("Overwrite", "T")
	} else {
		hdr.Set("Overwrite", "F")
	}
	resp, err := c.doRaw(mctx, method, from, hdr, 0, nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		drain(resp)
		return nil
	}
	raw, _ := readBody(resp, 8<<10)
	return mapStatusError(method, resp.StatusCode, resp.Header, raw)
}

// remove 删除文件或集合（集合为递归删除，RFC 4918 §9.6.1）。
func (c *client) remove(ctx context.Context, rel string) error {
	mctx, cancel := c.metaCtx(ctx)
	defer cancel()
	resp, err := c.doRaw(mctx, "DELETE", rel, nil, 0, nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		// 404 视为成功：删除是幂等的，目标已不在正是想要的结果。
		drain(resp)
		return nil
	}
	raw, _ := readBody(resp, 8<<10)
	return mapStatusError("DELETE", resp.StatusCode, resp.Header, raw)
}

// options 发 OPTIONS，返回响应头（用于探测 Allow/DAV 能力声明）。
func (c *client) options(ctx context.Context) (http.Header, int, error) {
	mctx, cancel := c.metaCtx(ctx)
	defer cancel()
	resp, err := c.doRaw(mctx, "OPTIONS", "", nil, 0, nil)
	if err != nil {
		return nil, 0, err
	}
	hdr := resp.Header.Clone()
	status := resp.StatusCode
	drain(resp)
	return hdr, status, nil
}

// errNotModified 是 304 的哨兵（GET 条件请求用）。
var errNotModified = errors.New("webdav: 未修改")
