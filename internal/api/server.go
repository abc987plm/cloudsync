package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
	cloudsync "github.com/cloudsync/drive/internal/sync"
	"github.com/cloudsync/drive/internal/version"
	"github.com/cloudsync/drive/internal/webui"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// APIVersion 是 API 版本前缀（BasePath = /api/v1，SDD §12.1）。
const APIVersion = "v1"

// 服务超时（SDD §3.5）。WriteTimeout=0 是刻意的：SSE 长连不能被写超时杀掉。
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 0
	idleTimeout       = 120 * time.Second
	shutdownTimeout   = 3 * time.Second
)

// SystemInfo 是 GET /system/info 的响应体（openapi SystemInfo）。
type SystemInfo struct {
	OS                string       `json:"os"`
	WinFsp            WinFspInfo   `json:"winfsp"`
	Port              int          `json:"port"`
	ProviderID        string       `json:"providerId"`
	DBVersion         int          `json:"dbVersion"`
	CacheRoot         string       `json:"cacheRoot"`
	DataDir           string       `json:"dataDir"`
	PlaceholderEngine string       `json:"placeholderEngine"`
	Version           version.Info `json:"version"`
	// LogFile 与 LogLevel 是诊断便利字段（非 openapi 契约，可忽略）。
	LogFile  string `json:"logFile,omitempty"`
	LogLevel string `json:"logLevel,omitempty"`
}

// WinFspInfo 是 WinFsp 安装检测结果。
type WinFspInfo struct {
	Installed bool   `json:"installed"`
	Version   string `json:"version"`
}

// SystemInfoFunc 提供系统信息快照（由 app 注入，避免 api 反向依赖 app）。
type SystemInfoFunc func(ctx context.Context) (SystemInfo, error)

// Options 是 HTTP 服务的构造参数。
type Options struct {
	// Port 是首选端口（通常来自 config.json）。
	Port int
	// PortFallbackTries 是被占用时的递增尝试次数。
	PortFallbackTries int
	// ProviderID 是实例标识（写入 SystemInfo）。
	ProviderID string
	// AccessToken 非空时要求所有请求带 X-CSD-Token。
	AccessToken string
	// Info 提供系统信息快照。
	Info SystemInfoFunc
	// Services 是业务层（nil 时仅系统端点可用）。
	Services *service.Service
	// Settings 是 /settings 后端（nil = settings 端点报"未装配"）。
	Settings SettingsBackend
	// PlaceholderDecider 返回当前生效占位引擎与占位创建器（T-19 运行时自适应；
	// nil = M2 形态，对账不建占位）。
	PlaceholderDecider func() (engine model.PlaceholderEngine, creator cloudsync.PlaceholderCreator)
	// Logger 是根日志器。
	Logger *slog.Logger
	// LogLevel 是可调日志级别面（nil = PATCH /system/log-level 返回 501）。
	// 生产由 app 层用 *logx.Logger 实现；api 刻意不依赖 logx 的具体类型。
	LogLevel LogLevel
	// CacheAPI / MountsAPI 是 M3 缓存/挂载端点的后端注入面。
	// 本批只提供注入面，不注册 14 条路由（T-23）；nil 时 handler 自守卫。
	CacheAPI  CacheAPI
	MountsAPI MountsAPI
	// CacheMetrics 是缓存运行态指标来源（nil = /system/metrics 不出现 cache 段）。
	// 当前生产装配尚无 cache.Manager（T-18 数据面未接入 app），故恒为 nil。
	CacheMetrics CacheMetrics
	// DataDir 是数据目录（诊断包落点；空 = 不落盘，仅在响应里内联返回）。
	DataDir string
	// DBPath 是索引库文件路径（诊断包报体积；空 = 不报）。
	DBPath string
	// DiagConfig 返回配置键值快照（未脱敏；api 按 includePaths 脱敏后写包）。
	DiagConfig func() (map[string]any, error)
}

// watchManager 是 USN 实时监听管理器的接口面（生产 = *cloudsync.WatchManager）。
//
// 抽成接口的目的：把"监听生命周期用什么 ctx 启动"变成可断言的行为——
// P0 十六轮根因是建盘 handler 传了 HTTP 请求 ctx，请求返回监听即死。
// 测试注入 fake 后可直接断言 StartRoot 收到的是服务级 ctx（见 handlers_sync_test.go）。
type watchManager interface {
	// Start 对全部 active 同步盘启动监听。
	Start(ctx context.Context)
	// StartRoot 为单个同步盘启动监听（幂等）。
	StartRoot(ctx context.Context, root *model.SyncRoot)
	// StopRoot 停止单个同步盘的监听（幂等）。
	StopRoot(rootID string)
	// StopAll 停止全部监听（进程退出）。
	StopAll()
	// Watching 返回当前监听的盘数（观测/测试断言）。
	Watching() int
}

// Server 是本地 HTTP 服务。
type Server struct {
	opt    Options
	svc    *service.Service
	mux    *http.ServeMux
	srv    *http.Server
	ln     net.Listener
	port   int
	mu     sync.Mutex
	closed bool
	// baseCtx 是服务级 ctx（Start 时记录；不随请求取消）。后台组件
	// （USN 监听/预热）只能用它的派生 ctx，不能用请求 ctx（P0 十六轮）。
	baseCtx context.Context
	// 实时同步装配（P0 十一轮）：单盘互斥 + USN 监听管理器。
	syncLocks *cloudsync.RootLocks
	watchMgr  watchManager
	// 危险操作确认流（P0 十九轮）：方向切换的挑战表。内存态、**单次有效**、
	// TTL 10 分钟（见 confirm.go）；map 由 issueDirectionChallenge 惰性初始化。
	chMu       sync.Mutex
	challenges map[string]challengeEntry
	// 幂等表（M3 批量写端点）：内存态、24h TTL、带端点前缀（见 idempotency.go）。
	// 惰性初始化（不改 New 的签名，也让"直构造 Server"的测试照常工作）。
	idem *idempotencyTable
	// SSE 一次性令牌表（M4，见 sse_tokens.go）：同样惰性初始化，
	// 由 sseMu 保护"首次创建"这一动作本身（表内并发由表自己的锁负责）。
	sseMu     sync.Mutex
	sseTokens *sseTokenTable
	// SSE 活跃连接登记（SDD §12.3：最多 4 个，超出的**旧连接**被关闭）。由 sseConnMu 保护。
	// 与上面的令牌表分开加锁：令牌表只在建连前用一次，连接登记是长连接生命周期，
	// 两者互不阻塞（挤掉旧连接时不需要去等签发）。
	sseConnMu   sync.Mutex
	sseConns    []*sseConn // 按注册序，[0] 最旧
	sseConnNext int64
	// 诊断限流（B6）：accountID → 上次诊断时刻。诊断会真实请求云端，
	// 不做限流会把账号推进风控名单（见 handlers_account_ops.go）。
	diagMu   sync.Mutex
	diagLast map[string]time.Time
	// 对账进度登记（FR-37，见 handlers_reconcile_progress.go）：
	// rootID → 本次/最近一轮对账的进度项。由 s.mu 保护 map 本身，
	// 每个登记项自带锁（进度写入与 HTTP 读取并发）。
	recTracks map[string]*reconcileTrack
}

// New 构造服务（不启动监听）。
func New(opt Options) *Server {
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.PortFallbackTries <= 0 {
		opt.PortFallbackTries = 20
	}
	s := &Server{opt: opt, svc: opt.Services, mux: http.NewServeMux()}
	s.routes()
	return s
}

// routes 注册路由（T-09：账号/文件/传输三组 + 系统组 + 内嵌 UI）。
func (s *Server) routes() {
	mux := s.mux
	prefix := "/api/" + APIVersion
	mux.HandleFunc("GET "+prefix+"/system/info", s.handleSystemInfo)
	mux.HandleFunc("GET "+prefix+"/system/health", s.handleHealth)
	// settings（T-19 切换面：placeholder.mode / probe / reprobe；openapi §12.2）。
	// 注册在 svc 早退之前：后端独立注入（handler 自守卫 nil）。
	mux.HandleFunc("GET "+prefix+"/settings", s.handleGetSettings)
	mux.HandleFunc("PATCH "+prefix+"/settings", s.handlePatchSettings)
	// M3 缓存七端点（契约 1~7）：后端独立注入，先于 svc 早退注册。
	mux.HandleFunc("GET "+prefix+"/cache/status", s.handleCacheStatus)
	mux.HandleFunc("PATCH "+prefix+"/cache/settings", s.handlePatchCacheSettings)
	mux.HandleFunc("POST "+prefix+"/cache/evict", s.handleCacheEvict)
	mux.HandleFunc("POST "+prefix+"/cache/hydrate", s.handleCacheHydrate)
	mux.HandleFunc("POST "+prefix+"/cache/release", s.handleCacheRelease)
	mux.HandleFunc("POST "+prefix+"/cache/pins", s.handleCachePins)
	mux.HandleFunc("DELETE "+prefix+"/cache/pins/{path}", s.handleCacheUnpin)
	// FR-47 校验作业三条（M5）：POST 受理 202 → GET 轮询 → DELETE 取消。
	mux.HandleFunc("POST "+prefix+"/cache/verify", s.handleCacheVerifyStart)
	mux.HandleFunc("GET "+prefix+"/cache/verify/{jobId}", s.handleCacheVerifyProgress)
	mux.HandleFunc("DELETE "+prefix+"/cache/verify/{jobId}", s.handleCacheVerifyCancel)
	// M3 挂载七端点（契约 8~14）：/mounts/letters 是字面量段，优先于 {mountId}。
	mux.HandleFunc("GET "+prefix+"/mounts", s.handleListMounts)
	mux.HandleFunc("POST "+prefix+"/mounts", s.handleCreateMount)
	mux.HandleFunc("GET "+prefix+"/mounts/letters", s.handleMountLetters)
	mux.HandleFunc("PATCH "+prefix+"/mounts/{mountId}", s.handlePatchMount)
	mux.HandleFunc("DELETE "+prefix+"/mounts/{mountId}", s.handleDeleteMount)
	mux.HandleFunc("POST "+prefix+"/mounts/{mountId}/mount", s.handleMount)
	mux.HandleFunc("POST "+prefix+"/mounts/{mountId}/unmount", s.handleUnmount)
	// 代理连通性测试（契约 /proxy/test）：只依赖 net/http，不需要服务层，
	// 故与上面两个端点一样注册在 svc 早退之前——"代理坏了"时更要能测得动。
	mux.HandleFunc("GET "+prefix+"/proxy/test", s.handleProxyTest)
	// 运行时运维三端点（B 组 T-41）：同样注册在 svc 早退之前——
	// log-level/diagnostics 只依赖 Options 注入面，服务层没装配也该可用。
	mux.HandleFunc("PATCH "+prefix+"/system/log-level", s.handleSetLogLevel)
	mux.HandleFunc("GET "+prefix+"/system/metrics", s.handleMetrics)
	mux.HandleFunc("POST "+prefix+"/system/diagnostics", s.handleDiagnostics)

	if s.svc == nil {
		return // 服务层未装配（系统自检模式）
	}
	// 用户操作审计（M5，openapi /audit）：数据面在服务层 store 上，
	// 故必须注册在 svc 早退**之后**（早退前注册会得到一个必然 500 的端点）。
	mux.HandleFunc("GET "+prefix+"/audit", s.handleListAudit)
	// T-41 授权登录全链路（openapi 既有契约；收口复用 POST /accounts.authSessionId）。
	mux.HandleFunc("POST "+prefix+"/auth/sessions", s.handleCreateAuthSession)
	mux.HandleFunc("GET "+prefix+"/auth/sessions/{sessionId}", s.handleGetAuthSession)
	// 驱动与账号
	mux.HandleFunc("GET "+prefix+"/drivers", s.handleListDrivers)
	// T-40：能力矩阵与合规来源（目录/矩阵/关于页三处源码入口的数据面）。
	mux.HandleFunc("GET "+prefix+"/drivers/capability-matrix", s.handleCapabilityMatrix)
	// T-41 P0 补齐：驱动详情与单驱动能力声明。
	// ServeMux 按具体度排序：`/drivers/capability-matrix` 是字面量段，
	// 优先于通配 `{driveId}`，不会互相抢路由（handlers_catalog_test.go 锁死）。
	mux.HandleFunc("GET "+prefix+"/drivers/{driveId}", s.handleGetDriver)
	mux.HandleFunc("GET "+prefix+"/drivers/{driveId}/capabilities", s.handleGetDriverCapabilities)
	mux.HandleFunc("GET "+prefix+"/compliance/source", s.handleComplianceSource)
	mux.HandleFunc("GET "+prefix+"/accounts", s.handleListAccounts)
	mux.HandleFunc("POST "+prefix+"/accounts", s.handleCreateAccount)
	mux.HandleFunc("GET "+prefix+"/accounts/{id}", s.handleGetAccount)
	mux.HandleFunc("PATCH "+prefix+"/accounts/{id}", s.handleUpdateAccount)
	mux.HandleFunc("DELETE "+prefix+"/accounts/{id}", s.handleDeleteAccount)
	mux.HandleFunc("POST "+prefix+"/accounts/{id}/test", s.handleTestAccount)
	mux.HandleFunc("GET "+prefix+"/accounts/{id}/probe", s.handleGetProbeStatus)
	mux.HandleFunc("POST "+prefix+"/accounts/{id}/probe", s.handleTriggerProbe)
	// T-40：账号并列根（多空间账号页 + mount 只读判定）。
	mux.HandleFunc("GET "+prefix+"/accounts/{id}/spaces", s.handleAccountSpaces)
	// B 组 T-41：配额 / 重新授权 / 深度诊断（账号级动作）。
	// 三者的路径都带 {id} 段，与上面的 /accounts/{id} 不冲突（多一段字面量）。
	mux.HandleFunc("GET "+prefix+"/accounts/{id}/quota", s.handleAccountQuota)
	mux.HandleFunc("POST "+prefix+"/accounts/{id}/reauthorize", s.handleReauthorizeAccount)
	mux.HandleFunc("POST "+prefix+"/accounts/{id}/diagnose", s.handleDiagnoseAccount)
	// B7：按驱动重置熔断。注意它是 /drivers/{driveId} 的子路径，
	// ServeMux 按段数区分，不会与 GET /drivers/{driveId} 抢路由。
	mux.HandleFunc("POST "+prefix+"/drivers/{driveId}/reset-breaker", s.handleResetBreaker)
	// 文件
	mux.HandleFunc("GET "+prefix+"/files", s.handleListFiles)
	mux.HandleFunc("GET "+prefix+"/files/stat", s.handleStatFile)
	mux.HandleFunc("POST "+prefix+"/files/upload", s.handleUpload)
	mux.HandleFunc("GET "+prefix+"/files/download", s.handleDownload)
	mux.HandleFunc("POST "+prefix+"/files/mkdir", s.handleMkdir)
	mux.HandleFunc("POST "+prefix+"/files/rename", s.handleRename)
	mux.HandleFunc("DELETE "+prefix+"/files", s.handleDeleteFile)
	// M3 批量与检索（增量设计 §3）：tree 走驱动、search 走索引、delete/move/copy 是批量写。
	mux.HandleFunc("GET "+prefix+"/files/tree", s.handleFilesTree)
	mux.HandleFunc("POST "+prefix+"/files/delete", s.handleBatchDelete)
	mux.HandleFunc("POST "+prefix+"/files/move", s.handleMove)
	mux.HandleFunc("POST "+prefix+"/files/copy", s.handleCopy)
	mux.HandleFunc("GET "+prefix+"/files/search", s.handleSearchFiles)
	// 事件（SSE 实时推送）
	mux.HandleFunc("GET "+prefix+"/events", s.handleEvents)
	// SSE 一次性令牌签发（M4，SDD §12.3.1）：**走正常鉴权**（不带 CSRF/令牌豁免），
	// 只因 EventSource 不能带头，才把"带头的签发"与"带 query 的建连"拆成两步。
	mux.HandleFunc("POST "+prefix+"/events/token", s.handleIssueEventToken)
	// 传输
	mux.HandleFunc("GET "+prefix+"/transfers", s.handleListTransfers)
	mux.HandleFunc("POST "+prefix+"/transfers", s.handleCreateTransfer)
	mux.HandleFunc("GET "+prefix+"/transfers/{id}", s.handleGetTransfer)
	// 并发与限速（契约 /transfers/settings）：字面量段 `settings` 比
	// `{id}` 更具体，ServeMux 按具体度排序，不会与上一行抢路由
	// （同 /drivers/capability-matrix 与 /drivers/{driveId} 的既有关系）。
	mux.HandleFunc("GET "+prefix+"/transfers/settings", s.handleGetTransferSettings)
	mux.HandleFunc("PATCH "+prefix+"/transfers/settings", s.handlePatchTransferSettings)
	mux.HandleFunc("POST "+prefix+"/transfers/{id}/cancel", s.handleCancelTransfer)
	// 任务级控制（契约 /transfers/{taskId}/*）：暂停保留位图与会话、续跑接着传、
	// 重试重置 Attempt 但不动分片位图；retry-all 是前者的批量化。
	mux.HandleFunc("POST "+prefix+"/transfers/{id}/pause", s.handlePauseTransfer)
	mux.HandleFunc("POST "+prefix+"/transfers/{id}/resume", s.handleResumeTransfer)
	mux.HandleFunc("POST "+prefix+"/transfers/{id}/retry", s.handleRetryTransfer)
	mux.HandleFunc("POST "+prefix+"/transfers/retry-all", s.handleRetryAllTransfers)
	// 同步盘（T-16）：主命名走 openapi 契约 /sync-roots，
	// /syncroots 为派发别名（同一组 handler）。
	registerSyncRoutes(mux, prefix, "/sync-roots", s)
	registerSyncRoutes(mux, prefix, "/syncroots", s)
	// 同步条目与冲突列表（T-41 P0 补齐）：跨盘视图，故不挂在 /sync-roots 下。
	// /sync-entries 的游标是 `rootId|relPath` 复合键（跨盘分页必须）。
	mux.HandleFunc("GET "+prefix+"/sync-entries", s.handleListSyncEntries)
	mux.HandleFunc("POST "+prefix+"/sync-entries/{nodeId}/retry", s.handleRetrySyncEntry)
	mux.HandleFunc("POST "+prefix+"/sync-entries/{nodeId}/ignore", s.handleIgnoreSyncEntry)
	mux.HandleFunc("POST "+prefix+"/sync-entries/{nodeId}/unignore", s.handleUnignoreSyncEntry)
	mux.HandleFunc("GET "+prefix+"/conflicts", s.handleListConflicts)
	// 按冲突 id 裁决（T-41）：与按盘内路径裁决的
	// `POST /sync-roots/{id}/conflicts/resolve` **语义同源、并存**——
	// 列表项直接带 id，前端拿到 id 不必再换算出 relPath。
	mux.HandleFunc("POST "+prefix+"/conflicts/{conflictId}/resolve", s.handleResolveConflictByID)
	// 全局暂停/恢复（FR-81）：pause-all 把 active 盘置 pausedBy=global，
	// resume-all **只**恢复 global（用户单停的盘一个都不动）。
	mux.HandleFunc("POST "+prefix+"/sync/pause-all", s.handlePauseAllSync)
	mux.HandleFunc("POST "+prefix+"/sync/resume-all", s.handleResumeAllSync)
	// 内嵌 Web UI（T-10 M1 版）
	mux.Handle("GET /", webui.Handler())
}

// Handler 返回带中间件链的 http.Handler（单测可直接用 httptest）。
//
// apiFallback 必须夹在中间件与 mux 之间：既让 trace/日志/panic 兜底覆盖到
// 404，又能在请求进入 mux（进而回落到 SPA 的 `GET /`）之前拦下未知 /api/*。
func (s *Server) Handler() http.Handler {
	return s.withMiddleware(s.apiFallback(s.mux))
}

// withMiddleware 组装中间件：trace → recover → 日志 → CSRF。
func (s *Server) withMiddleware(next http.Handler) http.Handler {
	h := s.csrfMiddleware(next)
	h = s.logMiddleware(h)
	h = s.recoverMiddleware(h)
	h = s.traceMiddleware(h)
	return h
}

// traceMiddleware 为每个请求生成 trace_id 并注入 ctx 与响应头（NFR-61）。
func (s *Server) traceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tid := r.Header.Get("X-CSD-Trace")
		if tid == "" {
			tid = fmt.Sprintf("%d", time.Now().UnixNano())
		}
		ctx := logxWithTrace(r.Context(), tid)
		w.Header().Set("X-CSD-Trace", tid)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// recoverMiddleware 兜住 handler 里的 panic，返回 SYS_INTERNAL 而不是断开连接。
func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.opt.Logger.ErrorContext(r.Context(), "api.panic",
					"err", fmt.Sprint(rec), "path", r.URL.Path)
				WriteError(w, r, model.E(model.CodeSysInternal, "内部错误"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// logMiddleware 记录访问日志并注入请求级 Logger（禁 fmt.Print*，只用 logx/slog）。
func (s *Server) logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		l := s.opt.Logger.With("mod", "api")
		ctx := logxIntoContext(r.Context(), l)
		next.ServeHTTP(w, r.WithContext(ctx))
		l.InfoContext(ctx, "api.request",
			"method", r.Method, "path", r.URL.Path,
			"dur_ms", time.Since(start).Milliseconds())
	})
}

// csrfMiddleware 校验非 GET 请求的 CSRF 头（FR-83）。
//
// 规则：非 GET/HEAD/OPTIONS 必须带 X-CSD-Request: 1，且 Origin（若存在）必须是本机回环地址。
// 这不防"恶意本地程序"（本地进程可以直接发请求），但能挡住浏览器里的跨站表单提交。
func (s *Server) csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if r.Header.Get("X-CSD-Request") != "1" {
				WriteError(w, r, model.E(model.CodeSysCSRFMismatch, "缺少 X-CSD-Request 头"))
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" && !isLoopbackOrigin(origin) {
				WriteError(w, r, model.E(model.CodeSysCSRFMismatch, "Origin 不是本机回环地址: %s", origin))
				return
			}
		}
		if s.opt.AccessToken != "" && r.URL.Path != "/api/"+APIVersion+"/events" {
			if r.Header.Get("X-CSD-Token") != s.opt.AccessToken {
				WriteError(w, r, model.E(model.CodeAuthFailed, "访问令牌缺失或不匹配"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopbackOrigin 判断 Origin 是否为 127.0.0.1 / localhost / [::1]。
func isLoopbackOrigin(origin string) bool {
	o := strings.ToLower(origin)
	for _, prefix := range []string{"http://127.0.0.1", "https://127.0.0.1", "http://localhost", "https://localhost", "http://[::1]", "https://[::1]"} {
		if strings.HasPrefix(o, prefix) {
			return true
		}
	}
	return false
}

// handleSystemInfo 实现 GET /system/info。
func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	if s.opt.Info == nil {
		WriteError(w, r, model.E(model.CodeSysInternal, "系统信息未装配"))
		return
	}
	info, err := s.opt.Info(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.mu.Lock()
	info.Port = s.port
	s.mu.Unlock()
	WriteOK(w, r, info)
}

// handleHealth 实现 GET /system/health（不依赖 DB，用于启动探活）。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	WriteOK(w, r, map[string]any{"ok": true})
}

// Start 绑定端口并开始服务（非阻塞）。
//
// 端口回退顺序（FR-83）：配置端口 → 递增 +1 最多 N 次 → 让 OS 分配（:0）。
// 端口占用检测必须在 bind 时做，不能先 Dial 探测（存在 TOCTOU 竞态）。
func (s *Server) Start(ctx context.Context) (int, error) {
	ln, port, err := listenWithFallback(s.opt.Port, s.opt.PortFallbackTries)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.ln = ln
	s.port = port
	// 服务级 ctx（P0 十六轮）：启动 ctx 派生出的"永不因单次请求取消"的
	// 生命周期锚点。同步盘实时监听必须挂在这里而不是请求 ctx 上。
	s.baseCtx = context.WithoutCancel(ctx)
	s.srv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          nil, // 由 slog 统一收口，不用标准库 logger
	}
	srv := s.srv
	s.mu.Unlock()

	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			s.opt.Logger.ErrorContext(ctx, "api.serve_failed", "err", serveErr.Error())
		}
	}()
	// 周期对账（P0 十轮 Bug 2）：每个活跃同步盘按 pollInterval 跑全树对账，
	// 让"云端新建目录/文件"在一个周期内收敛到本地（占位/下载任务）。
	// 挂 Server 生命周期：ctx 取消即退出；服务层未装配时不启动。
	if s.svc != nil {
		locks := cloudsync.NewRootLocks()
		sched := cloudsync.NewScheduler(cloudsync.SchedulerOptions{
			Store:  s.svc.Store(),
			Logger: s.opt.Logger,
			Locks:  locks,
			// 全局同步周期（P0 十六轮）：设置项 sync.poll_interval_sec 热生效
			// （每轮 tick 重读；建盘时未指定 pollInterval 的盘按此值收敛）。
			DefaultPollInterval: func() int {
				return s.pollIntervalDefault(context.Background())
			},
			Factory: func(c context.Context) (cloudsync.RootReconciler, error) {
				rec, rerr := s.syncReconciler(c)
				if rerr != nil {
					return nil, rerr
				}
				return rec, nil
			},
		})
		// 周期调度是常驻 goroutine：panic 兜底后只让调度自身退出（周期对账停摆，
		// 由日志 `app.goroutine_panic` + goroutine=scheduler 暴露），进程与其他
		// 功能（含实时监听）继续存活——比"整客户端消失"好得多。
		go logx.Guard("scheduler", s.opt.Logger, func() { sched.Run(ctx) })
		// USN 实时监听装配（P0 十一轮根因）：本地变更 → intake（去抖 800ms/
		// 写入完成判定）→ StateEngine → 传输任务（端到端 ≤2s）。此前该管线
		// 从未被装配，本地新建文件只能等 300s 周期对账。
		watchMgr := cloudsync.NewWatchManager(cloudsync.WatchManagerOptions{
			Store: s.svc.Store(),
			Sink:  s.syncStateEngine(),
			NewReader: func(dir string) (cloudsync.RecordSource, io.Closer, error) {
				r, rerr := usn.NewReaderForDir(dir)
				if rerr != nil {
					return nil, nil, rerr
				}
				return r, r, nil // *usn.Reader 同时具备 Close()
			},
			ReconcileFactory: func(c context.Context) (cloudsync.RootReconciler, error) {
				rec, rerr := s.syncReconciler(c)
				if rerr != nil {
					return nil, rerr
				}
				return rec, nil
			},
			Locks:  locks,
			Logger: s.opt.Logger,
		})
		s.mu.Lock()
		s.syncLocks = locks
		s.watchMgr = watchMgr
		s.mu.Unlock()
		// 监听管理器也是常驻 goroutine（内部还会派生每盘 watcher）：它炸掉的
		// 后果是"实时通道全死、只剩周期对账"，但绝不能带走进程。
		go logx.Guard("watch_manager", s.opt.Logger, func() { watchMgr.Start(s.serviceContext()) })
	}
	s.opt.Logger.InfoContext(ctx, "api.started", "addr", ln.Addr().String(), "port", port)
	return port, nil
}

// Port 返回实际监听端口（未启动时为 0）。
func (s *Server) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port
}

// Addr 返回实际监听地址。
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Shutdown 优雅关闭（预算 3s，永不阻塞退出）。
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.closed || s.srv == nil {
		s.closed = true
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	srv := s.srv
	s.mu.Unlock()

	// 停止 USN 监听（P0 十一轮）：释放卷句柄，避免退出时残留。
	s.mu.Lock()
	mgr := s.watchMgr
	s.mu.Unlock()
	if mgr != nil {
		mgr.StopAll()
	}
	shutCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		// Shutdown 超时：强制 Close，保证进程能退出（NFR-27）。
		_ = srv.Close()
		return model.Wrap(model.CodeSysBusy, err, "HTTP 服务关闭超时")
	}
	return nil
}

// listenWithFallback 按端口回退策略建立监听。
func listenWithFallback(preferred, tries int) (net.Listener, int, error) {
	if preferred <= 0 {
		preferred = 5244
	}
	var lastErr error
	for i := 0; i <= tries; i++ {
		port := preferred + i
		if port > 65535 {
			break
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return ln, port, nil
		}
		lastErr = err
	}
	// 全部失败 → 让 OS 分配（唯一能保证起得来的方式）。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, model.Wrap(model.CodeSysWinFspMissing, errors.Join(lastErr, err),
			"无法在 127.0.0.1 上监听任何端口")
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}
