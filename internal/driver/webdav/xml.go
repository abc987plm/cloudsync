// 本文件承载 WebDAV 的 XML 契约（RFC 4918 multistatus）与解析工具。
//
// 只做"字节 → 结构体"的机械翻译，不含业务判断：
//   - 命名空间一律按 **local name** 匹配（tag 里不写命名空间），因为各家服务器
//     的前缀五花八门（D:、d:、无前缀 + default xmlns、甚至 Apache 的 lp1:），
//     按前缀匹配会在真实环境里随机失败；
//   - 时长/大小等字段先按字符串收，再显式解析 —— 有的服务器给空元素，
//     直接 Unmarshal 到 int64 会让整个响应解析失败（一个坏字段毒死整棵目录树）。

package webdav

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// davNamespace 是 WebDAV 的 XML 命名空间 URI（仅用于生成请求体）。
const davNamespace = "DAV:"

// propfindBody 是 PROPFIND 的请求体：一次要齐所有我们关心的属性。
//
// 为什么要 quota-* 两个属性：Nextcloud/ownCloud 支持 RFC 4331，能白拿配额；
// 不支持的服务器会为这两个属性回一条 404 的 propstat，我们忽略即可。
var propfindBody = []byte(`<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:displayname/>
    <D:resourcetype/>
    <D:getcontentlength/>
    <D:getlastmodified/>
    <D:creationdate/>
    <D:getetag/>
    <D:getcontenttype/>
    <D:quota-available-bytes/>
    <D:quota-used-bytes/>
  </D:prop>
</D:propfind>`)

// maxPropfindEntries 是单次 PROPFIND 允许解析的条目数上限。
//
// 依据：真实 Nextcloud 实测 446B/条，100000 条 ≈ 44.6MB —— 已是"单个目录一次枚举"
// 的实用上限（WinFsp 每次 Readdir 只取 1000 条，十万条目录本身就该拆分或改用支持
// 分页的服务端）。**这不等于旧的 16MB 字节上限**：按字节截断会把 37565 条的正常目录
// 误判为协议错误（那是缺陷本身），而按条目上限只在真正超大的目录上给出明确提示。
const maxPropfindEntries = 100000

// maxPropfindBytes 是流式读取的字节软上限，仅用于防恶意/故障服务端的无限流
// （或单条属性异常长的畸形响应）。100k 条 ≈ 44.6MB，128MB 留约 3 倍余量；
// 正常大目录先命中 maxPropfindEntries，不会命中这里。
const maxPropfindBytes = 128 << 20

// errPropfindTooLarge 是"响应超过字节软上限"的哨兵，用于与 XML 语法错误区分。
var errPropfindTooLarge = errors.New("webdav: PROPFIND 响应超过读取上限")

// cappedReader 是带上限的流式读取器：读满 remaining 后再探一个字节，
// 若仍有内容则返回 errPropfindTooLarge（而不是让 XML 解析器把"截断"当语法错误）。
type cappedReader struct {
	r         io.Reader
	remaining int64
}

// Read 实现 io.Reader。
func (c *cappedReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		var probe [1]byte
		n, err := c.r.Read(probe[:])
		if n > 0 {
			return 0, errPropfindTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	return n, err
}

// multiStatus 对应 <multistatus>。
type multiStatus struct {
	XMLName   xml.Name      `xml:"multistatus"`
	Responses []davResponse `xml:"response"`
}

// davResponse 对应 <response>：一个 href 及其属性状态集合。
type davResponse struct {
	Href      string        `xml:"href"`
	Status    string        `xml:"status"`
	PropStats []davPropStat `xml:"propstat"`
}

// davPropStat 对应 <propstat>：一组属性 + 这组属性的状态。
type davPropStat struct {
	Status string  `xml:"status"`
	Prop   davProp `xml:"prop"`
}

// davProp 是我们关心的 DAV: 属性集合（字段全是字符串，见文件头说明）。
type davProp struct {
	DisplayName    string          `xml:"displayname"`
	ContentLength  string          `xml:"getcontentlength"`
	LastModified   string          `xml:"getlastmodified"`
	CreationDate   string          `xml:"creationdate"`
	ContentType    string          `xml:"getcontenttype"`
	ETag           string          `xml:"getetag"`
	QuotaAvailable string          `xml:"quota-available-bytes"`
	QuotaUsed      string          `xml:"quota-used-bytes"`
	ResourceType   davResourceType `xml:"resourcetype"`
}

// davResourceType 对应 <resourcetype>：有 <collection/> 子元素即目录。
type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

// isDir 判断该属性集合描述的是否为目录。
func (p davProp) isDir() bool { return p.ResourceType.Collection != nil }

// parseMultiStatusStream 以**流式**方式解析 multistatus 响应体。
//
// 为什么必须流式（FR：webdav 大目录）：旧实现把整个响应 io.ReadAll 进内存并限制
// 16MB，超限**静默截断**，于是合法的 40000 条目录被误报成"服务器返回了 HTML 错误页"。
// 现在逐条 DecodeElement `<response>`，内存峰值只与"单条 + 结果集"有关，不再整段缓存。
//
// 护栏：条目数上限 maxPropfindEntries（超限给"目录过大"的明确错误）、字节软上限
// maxPropfindBytes（防无限流）。两者都不再产生"HTML 错误页"这类误导文案。
// 命名空间按 local name 匹配（与 davResponse 的 struct tag 一致），不做前缀假设。
func parseMultiStatusStream(r io.Reader) (*multiStatus, error) {
	if r == nil {
		return nil, model.E(model.CodeCloudBusinessUnmapped, "WebDAV 返回了空的 multistatus 响应")
	}
	dec := xml.NewDecoder(&cappedReader{r: r, remaining: maxPropfindBytes})
	ms := &multiStatus{Responses: make([]davResponse, 0, 256)}
	sawRoot := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, multiStatusStreamError(err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if !sawRoot {
			// 根元素必须是 multistatus：HTML 错误页（<html>）、代理登录页（<form>）在这里
			// 就被明确拒绝，而不是退化成"没有 response 节点"这种模糊提示。
			if start.Name.Local != "multistatus" {
				return nil, model.E(model.CodeCloudBusinessUnmapped,
					"PROPFIND 响应根元素是 <%s>，不是 <multistatus>；可能不是 WebDAV 服务或命中了代理错误页",
					start.Name.Local)
			}
			sawRoot = true
			continue
		}
		if start.Name.Local != "response" {
			continue
		}
		if len(ms.Responses) >= maxPropfindEntries {
			return nil, model.E(model.CodeCloudBusinessUnmapped,
				"PROPFIND 响应条目数超过上限 %d（目录过大，请拆分目录或改用支持分页的服务端）",
				maxPropfindEntries)
		}
		var resp davResponse
		if derr := dec.DecodeElement(&resp, &start); derr != nil {
			return nil, multiStatusStreamError(derr)
		}
		ms.Responses = append(ms.Responses, resp)
	}
	if !sawRoot {
		return nil, model.E(model.CodeCloudBusinessUnmapped, "WebDAV 返回了空的 multistatus 响应")
	}
	if len(ms.Responses) == 0 {
		return nil, model.E(model.CodeCloudBusinessUnmapped, "WebDAV multistatus 不含任何 response 节点")
	}
	return ms, nil
}

// multiStatusStreamError 把流式解析中的错误翻译成可判定的业务错误。
func multiStatusStreamError(err error) error {
	if errors.Is(err, errPropfindTooLarge) {
		return model.E(model.CodeCloudBusinessUnmapped,
			"PROPFIND 响应超过读取上限 %d 字节（目录过大或服务端返回了异常长的响应）", maxPropfindBytes)
	}
	return model.Wrap(model.CodeCloudBusinessUnmapped, err,
		"WebDAV multistatus 解析失败（响应不完整或不是合法 XML）")
}

// mergeProp 把多条 propstat 里 **状态成功** 的属性合并成一条。
//
// RFC 4918 允许同一 href 出现多条 propstat（找到的分一组、404 的分一组），
// 只取成功的那几条，否则 404 组会把已取到的 displayname 覆盖成空串。
func (r davResponse) mergeProp() davProp {
	var out davProp
	for _, ps := range r.PropStats {
		if !statusIsSuccess(ps.Status) {
			continue
		}
		if out.DisplayName == "" {
			out.DisplayName = ps.Prop.DisplayName
		}
		if out.ContentLength == "" {
			out.ContentLength = ps.Prop.ContentLength
		}
		if out.LastModified == "" {
			out.LastModified = ps.Prop.LastModified
		}
		if out.CreationDate == "" {
			out.CreationDate = ps.Prop.CreationDate
		}
		if out.ContentType == "" {
			out.ContentType = ps.Prop.ContentType
		}
		if out.ETag == "" {
			out.ETag = ps.Prop.ETag
		}
		if out.QuotaAvailable == "" {
			out.QuotaAvailable = ps.Prop.QuotaAvailable
		}
		if out.QuotaUsed == "" {
			out.QuotaUsed = ps.Prop.QuotaUsed
		}
		if out.ResourceType.Collection == nil {
			out.ResourceType.Collection = ps.Prop.ResourceType.Collection
		}
	}
	return out
}

// statusIsSuccess 判断 propstat 的 "HTTP/1.1 200 OK" 是否成功。
//
// 空 status 视为成功：部分服务器（如旧版 nginx-dav）省略 status 只给 prop。
func statusIsSuccess(status string) bool {
	status = strings.TrimSpace(status)
	if status == "" {
		return true
	}
	fields := strings.Fields(status)
	if len(fields) < 2 {
		return true
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return true
	}
	return code >= 200 && code < 300
}

// hrefToRel 把服务器返回的 href 换算成"账号内相对路径"（未做我们的转义）。
//
// href 可能是三种形态：绝对 URI（http://host/a/b）、绝对路径（/a/b）、
// 相对路径（a/b）。统一先取路径部分，再百分号解码，最后去掉 basePath 前缀。
func hrefToRel(href, basePath string) (string, error) {
	raw := strings.TrimSpace(href)
	if raw == "" {
		return "", model.E(model.CodeCloudBusinessUnmapped, "WebDAV 返回了空的 href")
	}
	if idx := strings.Index(raw, "://"); idx >= 0 {
		rest := raw[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			raw = rest[slash:]
		} else {
			raw = "/"
		}
	}
	// 去掉查询串/片段（少量服务器会给 href 加 ?v=1）。
	if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
		raw = raw[:idx]
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", model.Wrap(model.CodeCloudBusinessUnmapped, err,
			"WebDAV href 的百分号编码非法: %s", href)
	}
	decoded = strings.TrimSuffix(decoded, "/")
	base := strings.TrimSuffix(basePath, "/")
	if base == "" {
		return strings.TrimPrefix(decoded, "/"), nil
	}
	if decoded == base {
		return "", nil // 就是 base 自己
	}
	if !strings.HasPrefix(decoded, base+"/") {
		// 服务器返回的路径不在 base 之下：要么 base 配错了，要么跨目录越权了。
		return "", model.E(model.CodeCloudBusinessUnmapped,
			"WebDAV href 不在配置的根路径下: href=%s base=%s", decoded, basePath)
	}
	return decoded[len(base)+1:], nil
}

// baseName 返回路径最后一段（rel 为未转义形态）。
func baseName(rel string) string {
	rel = strings.TrimSuffix(rel, "/")
	if rel == "" {
		return ""
	}
	if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
		return rel[idx+1:]
	}
	return rel
}

// parseDAVTime 解析 WebDAV 的时间字段，返回 Unix 毫秒；无法解析返回 0。
//
// getlastmodified 按 RFC 1123 GMT（"Mon, 02 Jan 2006 15:04:05 GMT"），
// creationdate 按 RFC 3339；但真实世界两种都会出现在任一字段里，故两种都试。
func parseDAVTime(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	layouts := []string{
		http.TimeFormat,        // "Mon, 02 Jan 2006 15:04:05 GMT"
		time.RFC1123Z,          // "Mon, 02 Jan 2006 15:04:05 +0000"
		time.RFC1123,           // "Mon, 02 Jan 2006 15:04:05 MST"
		time.RFC3339Nano,       // "2006-01-02T15:04:05.999999999Z07:00"
		time.RFC3339,           // "2006-01-02T15:04:05Z07:00"
		"2006-01-02T15:04:05Z", // 无时区后缀的变体
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// parseDAVInt 解析 WebDAV 的数值字段；空串/非法返回 -1（表示未知）。
func parseDAVInt(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return -1
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// trimETag 去掉 ETag 两侧的引号与 W/ 弱校验前缀。
func trimETag(etag string) string {
	etag = strings.TrimSpace(etag)
	etag = strings.TrimPrefix(etag, "W/")
	etag = strings.Trim(etag, `"`)
	return etag
}

// quotaFromProp 从属性集合里提取配额；两个字段都缺时返回 UnknownQuota。
//
// 未知一律用 -1（model 的约定），绝不用 0：0 会在 UI 上渲染成"容量 0% 已用满"。
func quotaFromProp(p davProp) model.Quota {
	avail := parseDAVInt(p.QuotaAvailable)
	used := parseDAVInt(p.QuotaUsed)
	if avail < 0 && used < 0 {
		return model.UnknownQuota()
	}
	q := model.Quota{Total: -1, Used: used, Free: avail, FetchedAt: time.Now().UnixMilli()}
	if avail >= 0 && used >= 0 {
		q.Total = avail + used
	}
	if avail < 0 {
		q.Free = -1
	}
	return q
}

// errBadHref 用于把 href 越界这类协议异常统一成可比对的错误（测试用）。
var errBadHref = errors.New("webdav: href 越界")

// wrapBadHref 把 hrefToRel 的错误再包一层哨兵，便于上层判定"这是协议问题而非网络问题"。
func wrapBadHref(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errBadHref, err)
}
