// 本文件是 WebDAV 驱动测试的共用夹具：真实协议服务器 + 驱动构造 + 路径助手。
//
// 夹具为什么用 golang.org/x/net/webdav 而不是 docker/Nextcloud：
// 单测必须 `go test ./...` 一条命令跑完、无外部依赖、无网络。
// x/net/webdav 是 Go 官方维护的 **RFC 4918 完整实现**（PROPFIND/MOVE/COPY/
// 递归 DELETE/Range 全有），它本身就是"别的服务端"，用它做对端比自写桩更有说服力。
// 该依赖**仅测试使用**（production 代码零 import x/net）。

package webdav

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/webdav"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// fixture 是一个跑在 127.0.0.1 随机端口上的真实 WebDAV 服务端。
type fixture struct {
	*httptest.Server
	// dir 是服务端的根目录（可以直接用 os 操作它来预置/校验文件）。
	dir string
	mu  sync.Mutex
	// counts 按 HTTP 方法统计请求数（断言"降级真的发生了"用）。
	counts map[string]int
}

// fixtureOption 是夹具的中间件装饰器。
type fixtureOption func(next http.Handler, f *fixture) http.Handler

// newFixture 启动一个 WebDAV 夹具服务器。
//
// 清理顺序：先关服务器再删临时目录（t.Cleanup 是 LIFO），
// 否则 Windows 上会因"文件被占用"导致 TempDir 清理失败。
func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	t.Helper()
	dir := t.TempDir()
	h := &webdav.Handler{
		FileSystem: webdav.Dir(dir),
		LockSystem: webdav.NewMemLS(),
		Logger:     func(*http.Request, error) {},
	}
	f := &fixture{dir: dir, counts: make(map[string]int, 8)}
	var inner http.Handler = h
	for _, opt := range opts {
		inner = opt(inner, f)
	}
	f.Server = httptest.NewServer(f.counting(inner))
	t.Cleanup(f.Close)
	return f
}

// counting 是最外层的计数器中间件。
func (f *fixture) counting(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.counts[r.Method]++
		f.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

// count 返回某方法的请求数。
func (f *fixture) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[method]
}

// seedFile 直接在服务端根目录写文件（走 os，比用 HTTP 上传快得多）。
func (f *fixture) seedFile(t *testing.T, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(f.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatalf("写入文件失败: %v", err)
	}
}

// readFile 读取服务端根目录下的文件内容。
func (f *fixture) readFile(t *testing.T, rel string) []byte {
	t.Helper()
	full := filepath.Join(f.dir, filepath.FromSlash(rel))
	raw, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("读取服务端文件 %s 失败: %v", rel, err)
	}
	return raw
}

// exists 判断服务端根目录下是否存在该路径。
func (f *fixture) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(f.dir, filepath.FromSlash(rel)))
	return err == nil
}

// mkdirAllLocal 在服务端根目录下建目录（走 os，仅测试用）。
func mkdirAllLocal(root, rel string) error {
	return os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755)
}

// ---- 中间件：模拟各种"不标准"的服务端 ----

// withMOVE405 让所有 MOVE 请求返回 405（模拟只实现了 GET/PUT/PROPFIND 的网关）。
func withMOVE405() fixtureOption {
	return func(next http.Handler, _ *fixture) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "MOVE" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// withCOPY405 让所有 COPY 请求返回 405。
func withCOPY405() fixtureOption {
	return func(next http.Handler, _ *fixture) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "COPY" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// stripRangeWriter 在写响应头之前剥掉 Accept-Ranges。
type stripRangeWriter struct {
	http.ResponseWriter
	stripped bool
}

// WriteHeader 实现 http.ResponseWriter。
func (s *stripRangeWriter) WriteHeader(code int) {
	if !s.stripped {
		s.Header().Del("Accept-Ranges")
		s.stripped = true
	}
	s.ResponseWriter.WriteHeader(code)
}

// Write 实现 http.ResponseWriter。
func (s *stripRangeWriter) Write(b []byte) (int, error) {
	if !s.stripped {
		s.Header().Del("Accept-Ranges")
		s.stripped = true
	}
	return s.ResponseWriter.Write(b)
}

// withNoRange 模拟"忽略 Range 且不声明 Accept-Ranges"的服务端。
func withNoRange() fixtureOption {
	return func(next http.Handler, _ *fixture) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Del("Range")
			next.ServeHTTP(&stripRangeWriter{ResponseWriter: w}, r)
		})
	}
}

// withBasicAuth 要求请求带指定 Basic 凭据，否则回 401。
func withBasicAuth(user, pass string) fixtureOption {
	return func(next http.Handler, _ *fixture) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || u != user || p != pass {
				w.Header().Set("WWW-Authenticate", `Basic realm="webdav-fixture"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// withSlowGET 让 GET 请求先等待 d（模拟慢速大文件下载）。
func withSlowGET(d time.Duration) fixtureOption {
	return func(next http.Handler, _ *fixture) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				timer := time.NewTimer(d)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-r.Context().Done():
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ---- 驱动构造 ----

// accountConfig 返回一份可用的账号配置。
func accountConfig(f *fixture) model.AccountConfig {
	return model.AccountConfig{
		AccountID: "acc-1",
		DriveID:   DriverID,
		Alias:     "test",
		Settings: map[string]string{
			SettingURL:      f.URL,
			SettingAuthMode: string(authBasic),
		},
		Credentials: map[string]string{
			CredUser: "alice",
			CredPass: "s3cret",
		},
	}
}

// newDriverFor 构造并 Init 一个驱动实例（Init 失败直接 Fatal）。
func newDriverFor(t *testing.T, f *fixture) *Driver {
	t.Helper()
	d := New()
	if err := d.Init(context.Background(), accountConfig(f)); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// newDriverWith 用自定义配置构造驱动。
func newDriverWith(t *testing.T, cfg model.AccountConfig) *Driver {
	t.Helper()
	d := New()
	if err := d.Init(context.Background(), cfg); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// ---- 路径助手 ----

// pathOf 构造虚拟路径：/webdav/acct/根目录/<segs...>。
func pathOf(segs ...string) model.CloudPath {
	all := append([]string{DefaultSpace().PathSegment}, segs...)
	rel := ""
	for i, s := range all {
		if i > 0 {
			rel += "/"
		}
		rel += model.EscapeSegment(s)
	}
	return model.CloudPath{Drive: DriverID, Account: "acct", RelPath: rel}
}

// spacePath 返回空间内相对路径（不含空间段）。
func spacePath(segs ...string) model.CloudPath {
	return model.CloudPath{Drive: DriverID, Account: "acct", RelPath: model.EscapePath(strings.Join(segs, "/"))}
}

// singleShot 构造"整文件 PUT"的分片方案。
func singleShot(size int64) model.ChunkPlan {
	return model.ChunkPlan{ChunkSize: size, ChunkCount: 1, LastSize: size, Mode: model.PlanSingleShot}
}

// uploadBytes 通过驱动上传一段字节。
func uploadBytes(t *testing.T, d *Driver, p model.CloudPath, content []byte) *model.CloudEntry {
	t.Helper()
	ent, err := d.Upload(context.Background(), driver.UploadSession{
		Path: p,
		Size: int64(len(content)),
		Plan: singleShot(int64(len(content))),
	}, bytes.NewReader(content))
	if err != nil {
		t.Fatalf("上传 %s 失败: %v", p.String(), err)
	}
	return ent
}

// downloadBytes 通过驱动下载全部字节。
func downloadBytes(t *testing.T, d *Driver, p model.CloudPath) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := d.Download(context.Background(), p, &buf, driver.DownloadOptions{}); err != nil {
		t.Fatalf("下载 %s 失败: %v", p.String(), err)
	}
	return buf.Bytes()
}

// sha256Hex 计算字节串的 SHA-256 hex。
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// codeOf 提取错误的错误码（非 AppError 返回空串）。
func codeOf(err error) model.Code {
	if err == nil {
		return ""
	}
	ae, ok := model.AsAppError(err)
	if !ok || ae == nil {
		return ""
	}
	return ae.Code
}

// waitGoroutinesSettle 轮询等待 goroutine 数量回落到 base+tolerance 以内。
func waitGoroutinesSettle(base, tolerance int, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	for {
		n := runtime.NumGoroutine()
		if n <= base+tolerance || time.Now().After(deadline) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readAllN 读满 n 字节（测试内用）。
func readAllN(r io.Reader, n int64) ([]byte, error) {
	buf := make([]byte, n)
	_, err := io.ReadFull(r, buf)
	return buf, err
}

// ---- 大目录：生成式 multistatus（不去造 4 万个真实文件） ----

// largeDirResponseTemplate 是生成式 multistatus 的单条目模板。
//
// 刻意写齐驱动会请求的全部属性（含 RFC 4331 的 quota-*），使单条约 500 字节——
// 与真实 Nextcloud 的 446B/条 同量级。40000 条 ≈ 20MB，足以超过旧的 16MB 读取上限，
// 从而让"修前必须红"成立（旧实现 io.LimitReader 静默截断 → XML 解析失败）。
const largeDirResponseTemplate = `<D:response><D:href>/f%05d.txt</D:href>` +
	`<D:propstat><D:prop>` +
	`<D:displayname>f%05d.txt</D:displayname>` +
	`<D:resourcetype/>` +
	`<D:getcontentlength>%d</D:getcontentlength>` +
	`<D:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</D:getlastmodified>` +
	`<D:creationdate>2006-01-02T15:04:05Z</D:creationdate>` +
	`<D:getetag>"0123456789abcdef0123456789abcdef"</D:getetag>` +
	`<D:getcontenttype>application/octet-stream</D:getcontenttype>` +
	`<D:quota-available-bytes>98765432100</D:quota-available-bytes>` +
	`<D:quota-used-bytes>1234567</D:quota-used-bytes>` +
	`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`

// withGeneratedListing 拦截 PROPFIND Depth:1，直接生成 entries 条子项的 multistatus。
//
// 只拦 Depth:1：Init/Stat/Quota 走的 Depth:0 仍交给真实 x/net/webdav 处理，
// 这样夹具本身依旧是"真实协议服务端"，生成式响应只用于压大目录路径。
func withGeneratedListing(entries int) fixtureOption {
	return func(next http.Handler, _ *fixture) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "PROPFIND" {
				next.ServeHTTP(w, r)
				return
			}
			if strings.TrimSpace(r.Header.Get("Depth")) != "1" {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
			w.WriteHeader(http.StatusMultiStatus)
			bw := bufio.NewWriterSize(w, 64<<10)
			defer func() { _ = bw.Flush() }()
			_, _ = bw.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
			// 目录自身（Depth:1 必带），驱动会按 CloudID==rel 跳过。
			_, _ = bw.WriteString(`<D:response><D:href>/</D:href><D:propstat><D:prop>` +
				`<D:resourcetype><D:collection/></D:resourcetype>` +
				`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
			for i := 0; i < entries; i++ {
				_, _ = fmt.Fprintf(bw, largeDirResponseTemplate, i, i, 1024+i)
			}
			_, _ = bw.WriteString(`</D:multistatus>`)
		})
	}
}
