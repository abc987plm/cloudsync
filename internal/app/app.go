// Package app 负责依赖装配与生命周期编排。
//
// 设计约束：
//  1. **禁止在 init() 里做副作用**：装配顺序必须可被单测逐步断言；
//  2. 所有可注入的步骤都放在 Deps 里（日志、单实例锁、DB、HTTP），
//     这样 App 的装配顺序可以被"假 Deps"完整验证，而不需要真的开端口/建库；
//  3. 优雅退出按 SDD §13.8 的顺序执行，且**永不阻塞**（任一步超时继续下一步）。
package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/config"
	// 驱动注册的唯一拉入点：blank import 触发各驱动的 init 注册（FR-11）。
	// 新增驱动只需在 driver/all 加一行，本文件不改。
	_ "github.com/cloudsync/drive/internal/driver/all"
	"github.com/cloudsync/drive/internal/hydrate"
	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/transport"
	"github.com/cloudsync/drive/internal/version"
)

// 生命周期时间预算（SDD §13.8：退出总预算 ≤15s，其中检查点 ≤5s）。
const (
	// shutdownBudget 是整体退出预算。
	shutdownBudget = 15 * time.Second
	// checkpointBudget 是刷检查点的预算。
	checkpointBudget = 5 * time.Second
	// stepBudget 是单个关闭步骤的预算。
	stepBudget = 3 * time.Second
)

// ErrAlreadyRunning 表示已有实例在运行（单实例锁未获取到）。
var ErrAlreadyRunning = model.E(model.CodeSysBusy, "已有实例在运行")

// Options 是启动参数（来自命令行与配置文件）。
type Options struct {
	// ConfigPath 是 config.json 路径；空表示用默认路径。
	ConfigPath string
	// Port 覆盖配置文件里的端口（0 = 不覆盖）。
	Port int
	// LogLevel 覆盖配置文件里的日志级别（空 = 不覆盖）。
	LogLevel string
	// LogConsole 为 true 时日志同时输出到控制台（前台调试用；默认仅写文件）。
	LogConsole bool
	// Paths 是目录布局；零值表示用 DefaultPaths()。
	Paths config.Paths
	// ExitAfterStartup 非 0 时，启动完成后等待该时长即退出（自检/CI 用）。
	ExitAfterStartup time.Duration
}

// Deps 是可注入的装配依赖。每个字段都是函数，默认实现见 DefaultDeps。
//
// 之所以用函数而不是接口：装配顺序本身是要被测的对象（Steps），
// 用函数最小化"为了测试而抽象"的成本。
type Deps struct {
	// InitLog 初始化日志，返回 Logger 与释放函数。
	InitLog func(opt logx.Options) (*logx.Logger, error)
	// LockInstance 获取单实例锁，返回释放函数；已有实例时返回 ErrAlreadyRunning。
	LockInstance func() (func() error, error)
	// LoadConfig 读取配置。
	LoadConfig func(path string) (config.Config, error)
	// OpenStore 打开索引库。
	OpenStore func(ctx context.Context, path string, logger *slog.Logger) (store.Store, error)
	// NewServer 构造 HTTP 服务（不启动）。
	NewServer func(opt api.Options) *api.Server
	// CacheAPI / MountsAPI 是 M3 后端注入面：非 nil 时直接注入（测试/自检用）。
	CacheAPI  api.CacheAPI
	MountsAPI api.MountsAPI
	// BuildM3Backends 非 nil 时用已装配的 store/service/engine 构造真实 manager，
	// 并把产物注入 CacheAPI/MountsAPI。生产 DefaultDeps 提供；fakeDeps 保持 nil
	// 以免 fakeStore 的未实现方法被触达（装配顺序单测不受影响）。
	BuildM3Backends func(ctx context.Context, in M3BuildInput) (*M3Backends, error)
}

// DefaultDeps 返回生产环境实现。
func DefaultDeps() Deps {
	return Deps{
		InitLog: logx.New,
		LockInstance: func() (func() error, error) {
			return acquireSingleInstance()
		},
		LoadConfig: config.Load,
		OpenStore: func(ctx context.Context, path string, logger *slog.Logger) (store.Store, error) {
			return openSQLiteStore(ctx, path, logger)
		},
		NewServer:       api.New,
		BuildM3Backends: buildM3Backends,
	}
}

// App 是装配完成的应用实体。
type App struct {
	opt      Options
	cfg      config.Config
	paths    config.Paths
	log      *logx.Logger
	store    store.Store
	secrets  *secret.Store
	svc      *service.Service
	engine   *transport.Engine
	spoolDir string
	server   *api.Server
	phCtl    *PlaceholderController
	notifier *notify.Notifier
	// M3 注入面：本批只装配引用，真实 manager 生命周期在 T-22/T-23 接入。
	cacheMgr   *cache.Manager
	hydrateMgr *hydrate.Manager
	// steps 记录装配顺序（单测断言用）。
	steps []string
	// closers 按装配的逆序关闭。
	closers []func(context.Context) error
	port    int
}

// New 按固定顺序装配应用：
//
//	日志 → 单实例锁 → 配置 → 索引库 → 凭证存储 → 业务层/引擎 → HTTP 服务
//
// 这个顺序不是随意的：
//   - 日志必须最先，否则后续任何失败都没地方记；
//   - 单实例锁必须在打开 DB 之前，否则第二个进程会先抢到 WAL 写锁再报"已有实例"，
//     日志里会出现一批莫名其妙的 SQLITE_BUSY；
//   - 配置在 DB 之前，因为 DB 路径来自目录布局（配置可能覆盖缓存根）；
//   - 引擎在 HTTP 之前，因为 handler 需要通过业务层拿到已注入引擎的 Service；
//   - HTTP 最后，因为它依赖 DB 与全部子系统。
func New(ctx context.Context, opt Options, deps Deps) (*App, error) {
	a := &App{opt: opt}
	a.paths = opt.Paths
	if a.paths.DataDir == "" && a.paths.DBFile == "" {
		a.paths = config.DefaultPaths()
	}
	if err := a.paths.Ensure(); err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "创建数据目录失败")
	}

	// ① 日志
	level := opt.LogLevel
	if level == "" {
		level = config.DefaultLogLevel
	}
	logger, err := deps.InitLog(logx.Options{
		Dir:          a.paths.LogDir,
		Level:        level,
		MaxSizeBytes: int64(config.DefaultLogMaxSizeMB) << 20,
		MaxFiles:     config.DefaultLogMaxFiles,
		AlsoStderr:   opt.LogConsole,
	})
	if err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "初始化日志失败")
	}
	a.log = logger
	a.steps = append(a.steps, "log")
	a.closers = append(a.closers, func(context.Context) error { return logger.Close() })

	// ② 单实例锁
	release, err := deps.LockInstance()
	if err != nil {
		_ = logger.Close()
		return nil, err
	}
	a.steps = append(a.steps, "lock")
	a.closers = append(a.closers, func(context.Context) error { return release() })

	// ③ 配置
	cfgPath := opt.ConfigPath
	if cfgPath == "" {
		cfgPath = a.paths.ConfigFile
	}
	cfg, err := deps.LoadConfig(cfgPath)
	if err != nil {
		_ = a.closeAll(context.Background())
		return nil, err
	}
	if opt.Port > 0 {
		cfg.Port = opt.Port
	}
	if opt.LogLevel != "" {
		cfg.Log.Level = opt.LogLevel
		if _, lErr := logger.SetLevel(opt.LogLevel); lErr != nil {
			_ = a.closeAll(context.Background())
			return nil, model.Wrap(model.CodeParamInvalid, lErr, "设置日志级别失败")
		}
	}
	a.cfg = cfg
	a.steps = append(a.steps, "config")

	// ④ 索引库
	st, err := deps.OpenStore(ctx, a.paths.DBFile, logger.Logger)
	if err != nil {
		_ = a.closeAll(context.Background())
		return nil, err
	}
	a.store = st
	a.steps = append(a.steps, "store")
	a.closers = append(a.closers, func(ctx context.Context) error {
		if c, ok := st.(interface {
			Checkpoint(context.Context) error
		}); ok {
			cpCtx, cancel := context.WithTimeout(ctx, checkpointBudget)
			if cpErr := c.Checkpoint(cpCtx); cpErr != nil {
				logger.WarnContext(cpCtx, "app.checkpoint_failed", "err", cpErr.Error())
			}
			cancel()
		}
		return st.Close()
	})

	// ⑤ 凭证存储（DPAPI 加密的 secrets.dat）
	sec, err := secret.Open(a.paths.SecretsFile)
	if err != nil {
		_ = a.closeAll(context.Background())
		return nil, err
	}
	a.secrets = sec
	a.steps = append(a.steps, "secrets")
	// secrets.dat 是整文件重写模型（原子 tmp+rename），无需 Close；记步骤仅为装配可断言。

	// ⑥ 业务层 + 传输引擎
	spoolDir := filepath.Join(a.cacheRoot(), "spool")
	if err := os.MkdirAll(spoolDir, 0o750); err != nil {
		_ = a.closeAll(context.Background())
		return nil, model.Wrap(model.CodeSysInternal, err, "创建上传暂存目录失败")
	}
	a.spoolDir = spoolDir
	nf := notify.New(notify.NewMemorySink(256))
	a.notifier = nf
	svc, err := service.New(service.Options{
		Store:    st,
		Secrets:  sec,
		SpoolDir: spoolDir,
		Notifier: nf,
	})
	if err != nil {
		_ = a.closeAll(context.Background())
		return nil, err
	}
	a.svc = svc
	// ⑥b 占位引擎控制器（T-19 运行时自适应；探测在 Start 执行）。
	a.phCtl = NewPlaceholderController(cfg.Placeholder, cfgPath, cfg.ProviderID, nf)
	eng, err := transport.New(transport.Options{
		Store:           st,
		Drivers:         svc,
		OnAccountStatus: svc.ApplyAccountStatus,
		Logger:          logger.Logger,
	})
	if err != nil {
		_ = a.closeAll(context.Background())
		return nil, err
	}
	svc.SetEngine(eng)
	a.engine = eng
	a.steps = append(a.steps, "engine")
	// 引擎的 Stop 必须先于 Store 关闭（worker 还在写任务行）；closers 逆序执行，故后注册。
	a.closers = append(a.closers, func(ctx context.Context) error {
		if err := eng.Stop(ctx); err != nil {
			logger.WarnContext(ctx, "app.engine_stop_error", "err", err.Error())
		}
		return nil
	})

	// ⑥c M3 缓存/回源/挂载后端（生产 DefaultDeps 提供工厂；fakeDeps 留空跳过）。
	// 放在 engine 之后：driver 已可经 svc 解析，engine resolver 已就绪；
	// closers 逆序执行 → m3 先于 engine/store 关闭，避免关闭后仍有命中写入。
	if deps.BuildM3Backends != nil {
		m3, m3Err := deps.BuildM3Backends(ctx, M3BuildInput{
			Store: st, Services: svc, Engine: a.phCtl, Config: cfg,
			CacheRoot: a.cacheRoot(), Logger: logger.Logger, Notifier: nf,
		})
		if m3Err != nil {
			_ = a.closeAll(context.Background())
			return nil, m3Err
		}
		if m3 != nil {
			deps.CacheAPI = m3.CacheAPI
			deps.MountsAPI = m3.MountsAPI
			a.cacheMgr = m3.CacheManager
			a.hydrateMgr = m3.HydrateManager
			a.closers = append(a.closers, func(ctx context.Context) error { return m3.Close(ctx) })
		}
	}

	// ⑦ HTTP 服务
	a.server = deps.NewServer(api.Options{
		Port:               cfg.Port,
		PortFallbackTries:  cfg.PortFallbackTries,
		ProviderID:         cfg.ProviderID,
		AccessToken:        tokenValue(cfg),
		Info:               a.systemInfo,
		Services:           svc,
		Settings:           newSettingsBackend(a.phCtl, a.store, logger.Logger),
		PlaceholderDecider: a.phCtl.Decider(),
		CacheAPI:           deps.CacheAPI,
		MountsAPI:          deps.MountsAPI,
		Logger:             logger.Logger,
		// 运行期日志级别（B 组）：app 持有 *logx.Logger（含 30 分钟自动回落），
		// api 只认 LogLevel 窄接口，不认识 logx 的具体类型。
		LogLevel: a.log,
		// 诊断包落点与索引库路径（/system/diagnostics 的数据面）。
		DataDir:    a.paths.DataDir,
		DBPath:     a.paths.DBFile,
		DiagConfig: a.diagnosticConfig,
	})
	a.steps = append(a.steps, "api")
	return a, nil
}

// cacheRoot 返回内容缓存根目录（配置覆盖优先）。
func (a *App) cacheRoot() string {
	if a.cfg.Cache.Root != "" {
		return a.cfg.Cache.Root
	}
	return a.paths.CacheDir
}

// CacheManager 返回缓存数据面引用（本批仅注入面，T-23 装配）。
func (a *App) CacheManager() *cache.Manager { return a.cacheMgr }

// HydrateManager 返回回源管理器引用（本批仅注入面，T-23 装配）。
func (a *App) HydrateManager() *hydrate.Manager { return a.hydrateMgr }

// EngineResolver 让 *PlaceholderController 满足 hydrate.EngineResolver。
// Effective() 读取的正是唯一探测入口的生效结果，hydrate 侧零探测。
var _ hydrate.EngineResolver = (*PlaceholderController)(nil)

// Steps 返回装配顺序（单测断言用）。
func (a *App) Steps() []string {
	out := make([]string, len(a.steps))
	copy(out, a.steps)
	return out
}

// Port 返回 HTTP 实际端口。
func (a *App) Port() int { return a.port }

// Store 返回索引库（T-09 的 handler 需要）。
func (a *App) Store() store.Store { return a.store }

// Logger 返回根日志器。
func (a *App) Logger() *logx.Logger { return a.log }

// Config 返回生效配置。
func (a *App) Config() config.Config { return a.cfg }

// Start 启动全部需要"跑起来"的子系统：占位自适应 → 传输引擎 → 事件循环 → 暂存清扫 → HTTP。
func (a *App) Start(ctx context.Context) error {
	if a.server == nil {
		return model.E(model.CodeSysInternal, "HTTP 服务未装配")
	}
	// 占位引擎决策（T-19 ①启动探测）：auto 每次冷启动重探；强制模式直接生效。
	if a.phCtl != nil {
		eff := a.phCtl.Resolve(ctx)
		a.log.InfoContext(ctx, "app.placeholder_resolved",
			"mode", a.phCtl.Snapshot().Mode,
			"effective", eff,
			"probe_available", a.phCtl.Snapshot().Probe.Available)
	}
	if a.engine != nil {
		if err := a.engine.Start(ctx); err != nil {
			return err
		}
	}
	if a.svc != nil {
		// 事件循环：消费引擎事件（任务终态 → 清暂存文件）。
		a.svc.EventLoop(ctx)
		// 启动清扫：上次进程残留的孤儿暂存文件（活任务的除外）。
		a.svc.SweepSpool(ctx)
		// 探测循环（T-39）：SessionCookie 型账号的凭证存活周期探测。
		a.svc.StartProbeLoop(ctx)
	}
	port, err := a.server.Start(ctx)
	if err != nil {
		return err
	}
	a.port = port
	if port != a.cfg.Port {
		a.log.WarnContext(ctx, "app.port_fallback",
			"configured", a.cfg.Port, "actual", port)
	}
	a.log.InfoContext(ctx, "app.started",
		"version", version.Version, "commit", version.Commit,
		"port", port, "db", a.paths.DBFile, "log", a.log.CurrentFile(),
		"spool", a.spoolDir)
	return nil
}

// Run 是完整的生命周期：装配 → 启动 → 等待 ctx 结束 → 优雅退出。
func (a *App) Run(ctx context.Context) error {
	if err := a.Start(ctx); err != nil {
		_ = a.closeAll(context.Background())
		return err
	}
	waitCtx := ctx
	if a.opt.ExitAfterStartup > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, a.opt.ExitAfterStartup)
		defer cancel()
	}
	<-waitCtx.Done()
	a.log.InfoContext(context.WithoutCancel(ctx), "app.shutting_down",
		"reason", waitCtx.Err().Error())
	return a.Shutdown(context.WithoutCancel(ctx))
}

// Shutdown 按 SDD §13.8 的顺序优雅退出（永不阻塞）。
func (a *App) Shutdown(ctx context.Context) error {
	deadline := time.Now().Add(shutdownBudget)
	shutCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	// ① 关闭 HTTP（新请求立即 503，SSE 发 system.shutdown 由 T-09 补）
	if a.server != nil {
		if err := a.server.Shutdown(shutCtx); err != nil {
			a.log.WarnContext(shutCtx, "app.http_shutdown_slow", "err", err.Error())
		}
	}
	// ② 逆序关闭其余资源（检查点 + DB + 锁），日志留到最后单独关：
	// 否则 app.stopped 这条"最后一行"会写进已关闭的文件而静默丢失。
	closeErr := a.closeAllExceptLog(shutCtx)
	a.log.InfoContext(context.WithoutCancel(ctx), "app.stopped",
		"errors", errCount(closeErr))
	// ③ 关闭日志（必须是最后一个动作，此后不再有任何输出）
	if a.log != nil {
		if err := a.log.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	a.closers = nil
	return closeErr
}

// errCount 把"是否有关闭错误"折算成便于阅读的计数（0/1）。
func errCount(err error) int {
	if err == nil {
		return 0
	}
	return 1
}

// closeAllExceptLog 逆序关闭除日志外的全部资源。
//
// 装配时 closers[0] 恒为日志（日志是最先装配的），因此这里跳过下标 0。
func (a *App) closeAllExceptLog(ctx context.Context) error {
	var errs []error
	for i := len(a.closers) - 1; i >= 1; i-- {
		stepCtx, cancel := context.WithTimeout(ctx, stepBudget)
		if err := a.closers[i](stepCtx); err != nil {
			errs = append(errs, err)
		}
		cancel()
	}
	if len(a.closers) > 0 {
		// 仅保留日志一项，供 Shutdown 最后关闭；随后清空以免重复关闭。
		keep := a.closers[0]
		a.closers = []func(context.Context) error{keep}
	}
	return errors.Join(errs...)
}

// closeAll 逆序执行 closers，收集错误但不中断（永远把能关的都关掉）。
func (a *App) closeAll(ctx context.Context) error {
	var errs []error
	for i := len(a.closers) - 1; i >= 0; i-- {
		stepCtx, cancel := context.WithTimeout(ctx, stepBudget)
		if err := a.closers[i](stepCtx); err != nil {
			errs = append(errs, err)
		}
		cancel()
	}
	a.closers = nil
	return errors.Join(errs...)
}

// systemInfo 提供 GET /system/info 的快照。
func (a *App) systemInfo(ctx context.Context) (api.SystemInfo, error) {
	dbVer := 0
	if a.store != nil {
		v, err := a.store.SchemaVersion(ctx)
		if err != nil {
			return api.SystemInfo{}, err
		}
		dbVer = v
	}
	cacheRoot := a.cacheRoot()
	return api.SystemInfo{
		OS:                osDescription(),
		WinFsp:            api.WinFspInfo{Installed: false, Version: ""},
		Port:              a.port,
		ProviderID:        a.cfg.ProviderID,
		DBVersion:         dbVer,
		CacheRoot:         cacheRoot,
		DataDir:           a.paths.DataDir,
		PlaceholderEngine: a.cfg.Placeholder.Engine,
		Version:           version.Get(),
		LogFile:           a.log.CurrentFile(),
		LogLevel:          a.log.CurrentLevel(),
	}, nil
}

// diagnosticConfig 返回配置快照（未脱敏的键值树，供 /system/diagnostics 使用）。
//
// 为什么在这里折成 map 而不是让 api 依赖 config 包：api 不该知道配置的字段
// 结构（那会把"配置项增减"耦合到 HTTP 层）；脱敏由 api 侧的 logx.Redactor
// 统一做（敏感键名规则全库只有一份）。
func (a *App) diagnosticConfig() (map[string]any, error) {
	raw, err := json.Marshal(a.cfg)
	if err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "序列化配置快照失败")
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "解析配置快照失败")
	}
	return out, nil
}

// tokenValue 返回访问令牌（未启用时为空串）。
func tokenValue(cfg config.Config) string {
	if !cfg.AccessToken.Enabled {
		return ""
	}
	return cfg.AccessToken.Value
}

// Run 是给 main 用的顶层入口：装配 + 运行。
func Run(ctx context.Context, opt Options) error {
	return RunWithDeps(ctx, opt, DefaultDeps())
}

// RunWithDeps 与 Run 相同，但允许注入依赖（单测/自检用）。
func RunWithDeps(ctx context.Context, opt Options, deps Deps) error {
	a, err := New(ctx, opt, deps)
	if err != nil {
		return err
	}
	return a.Run(ctx)
}
