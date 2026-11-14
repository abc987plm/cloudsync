// webdav-fixture 是本地 E2E 用的最小 WebDAV 服务器（任务 2）。
//
// 为什么存在：M1 DoD 要求"真实 WebDAV 全链路"，但本机没有 Nextcloud/docker。
// golang.org/x/net/webdav 是 RFC 4918 的完整实现（驱动单测已在用它），
// 作为对端比自写协议桩更有说服力。
//
// 用法：
//
//	go run ./cmd/webdav-fixture --addr :17001 --dir <目录> --user csd --pass csd123
//
// 两个降级开关（配合 internal/driver/webdav 的惰性降级链路做端到端验证）：
//   - --no-move：所有 MOVE 返回 405 → 驱动自动降级为 COPY+DELETE；
//   - --no-range：剥掉请求的 Range 头与响应的 Accept-Ranges → 驱动降级为整文件下载。
//
// 鉴权：HTTP Basic（用户名/密码由 --user/--pass 给出，错误凭据一律 401）。
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"golang.org/x/net/webdav"
)

func main() {
	var (
		addr    = flag.String("addr", ":17001", "监听地址")
		dir     = flag.String("dir", "", "共享目录（默认临时目录）")
		user    = flag.String("user", "csd", "Basic 用户名")
		pass    = flag.String("pass", "csd123", "Basic 密码")
		noMove  = flag.Bool("no-move", false, "MOVE 一律返回 405（模拟降级服务端）")
		noRange = flag.Bool("no-range", false, "忽略 Range 且不声明 Accept-Ranges（模拟降级服务端）")
	)
	flag.Parse()

	if *dir == "" {
		tmp, err := os.MkdirTemp("", "webdav-fixture-")
		if err != nil {
			log.Fatalf("创建临时目录失败: %v", err)
		}
		*dir = tmp
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		log.Fatalf("解析目录失败: %v", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		log.Fatalf("创建目录失败: %v", err)
	}

	h := &webdav.Handler{
		FileSystem: webdav.Dir(abs),
		LockSystem: webdav.NewMemLS(),
		// 出错也继续服务（fixture 只关心请求序列，不关心错误日志）。
		Logger: func(*http.Request, error) {},
	}

	var inner http.Handler = h
	if *noRange {
		inner = stripRange(inner)
	}
	if *noMove {
		inner = rejectMove(inner)
	}
	mux := http.NewServeMux()
	mux.Handle("/", basicAuth(inner, *user, *pass))

	// 就绪信号打到 stdout（E2E 脚本据此判断可连接）。
	fmt.Printf("READY dir=%s addr=%s noMove=%v noRange=%v\n", abs, *addr, *noMove, *noRange)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatalf("fixture 退出: %v", err)
	}
}

// basicAuth 要求请求带正确的 Basic 凭据，否则 401。
func basicAuth(next http.Handler, user, pass string) http.Handler {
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

// rejectMove 让所有 MOVE 返回 405。
func rejectMove(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "MOVE" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// noRangeWriter 在写响应头之前剥掉 Accept-Ranges。
type noRangeWriter struct {
	http.ResponseWriter
	done bool
}

// WriteHeader 实现 http.ResponseWriter。
func (w *noRangeWriter) WriteHeader(code int) {
	if !w.done {
		w.Header().Del("Accept-Ranges")
		w.done = true
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write 实现 http.ResponseWriter。
func (w *noRangeWriter) Write(b []byte) (int, error) {
	if !w.done {
		w.Header().Del("Accept-Ranges")
		w.done = true
	}
	return w.ResponseWriter.Write(b)
}

// stripRange 忽略请求的 Range 头并剥掉响应的 Accept-Ranges。
func stripRange(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Range")
		next.ServeHTTP(&noRangeWriter{ResponseWriter: w}, r)
	})
}
