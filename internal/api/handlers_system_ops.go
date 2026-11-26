// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_system_ops.go：运行时运维三端点（B 组 T-41）。
//
// 端点面：
//
//	PATCH /system/log-level     运行期日志级别（DEBUG 30 分钟后自动回落）
//	GET   /system/metrics       运行态指标快照（只给真实存在的数字）
//	POST  /system/diagnostics   诊断包（脱敏；默认不含绝对路径）
//
// 三者的共同原则：**宁可少给字段，也不给假数字**。没有数据源的面（驱动延迟
// 直方图、按盘视图）直接不出现在响应里，而不是塞 0 或空对象——空对象会被
// 前端渲染成"延迟 0ms"，比缺字段更误导。
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/version"
)

// LogLevel 是可调日志级别面（nil = 该端点返回 501 不可用）。
//
// 刻意不暴露 *logx.Logger 具体类型：api 只依赖"能设级别、能读级别"这两个
// 动作，测试注入 fake 即可断言调用；也不会让 api 反向依赖 logx 的装配细节。
// 生产由 app 层用 *logx.Logger 实现（它天然满足本接口）。
type LogLevel interface {
	// SetLevel 切换级别，返回自动回退时刻（0 = 不会回退）。
	SetLevel(level string) (revertAt time.Time, err error)
	// CurrentLevel 返回当前级别字符串（ERROR/WARN/INFO/DEBUG）。
	CurrentLevel() string
}

// CacheMetricsSnapshot 是缓存运行态快照（api 侧的最小面）。
type CacheMetricsSnapshot struct {
	UsedBytes  int64
	LimitBytes int64
	Hits       int64
	Misses     int64
	Evictions  int64
}

// CacheMetrics 是缓存指标来源（nil = 响应里不出现 cache 段）。
//
// 当前生产装配**没有** cache.Manager（内容缓存 T-18 的数据面尚未接进 app），
// 因此这里恒为 nil、响应里也就没有 cache 段——这是事实，不是遗漏。
// 等 T-18 装配时把 *cache.Manager 适配后传进来即可，无需再改 handler。
type CacheMetrics interface {
	CacheSnapshot() CacheMetricsSnapshot
}

// writeDiagFile 是诊断包落盘的唯一写入口（测试可替换以断言 507 分支）。
var writeDiagFile = func(dir, name string, payload []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	full := filepath.Join(dir, name)
	if err := os.WriteFile(full, payload, 0o600); err != nil {
		return "", err
	}
	return full, nil
}

// notImplemented 构造 501 语义的"本构建未装配"错误。
//
// 复用既有的 SYS_NOT_BUILT（"当前构建不含该能力"）而不新造错误码，只把这
// 一条实例的 HTTP 状态改成 501：501 = "服务端不支持该请求所需的功能"，
// 正是"端点挂上了但后端没注入"的语义；用 500 会让前端展示"内部错误"，
// 把用户引向"提 bug"而不是"这个功能在本版本不可用"。
func notImplemented(msg string) error {
	appErr := model.E(model.CodeSysNotBuilt, "%s", msg)
	appErr.HTTPStatus = http.StatusNotImplemented
	return appErr
}

// handleSetLogLevel 实现 PATCH /system/log-level。
//
// 行为（必须让用户看见，否则"一小时后级别自己变回 INFO"会被当成 bug）：
// 切到 DEBUG 时进程内会在 30 分钟后自动回落 INFO（FR-85，防止忘记关把磁盘
// 写满），响应里的 `revertAt` 就是那个时刻（Unix ms；0 = 不会回退）。
func (s *Server) handleSetLogLevel(w http.ResponseWriter, r *http.Request) {
	if s.opt.LogLevel == nil {
		WriteError(w, r, notImplemented("日志级别调节未装配（本进程未注入 LogLevel）"))
		return
	}
	var body struct {
		Level string `json:"level"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	// 合法值判定复用 logx.ParseLevel：本包绝不维护第二份级别清单
	// （契约枚举不含 TRACE，而 ParseLevel 同样不认 TRACE——两边天然一致）。
	level := strings.ToUpper(strings.TrimSpace(body.Level))
	if _, ok := logx.ParseLevel(level); !ok {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"非法日志级别: %q（合法值 ERROR/WARN/INFO/DEBUG）", body.Level))
		return
	}
	revertAt, err := s.opt.LogLevel.SetLevel(level)
	if err != nil {
		WriteError(w, r, model.Wrap(model.CodeParamInvalid, err, "设置日志级别失败"))
		return
	}
	var revertMs int64
	if !revertAt.IsZero() {
		revertMs = revertAt.UnixMilli()
	}
	WriteOK(w, r, map[string]any{
		"level": level,
		// revertAt = 0 表示不会自动回退；DEBUG 恒为 30 分钟后。
		"revertAt": revertMs,
		// autoRevertMinutes 是给 UI 直接展示的口径（契约外便捷字段）：
		// "DEBUG 将在 N 分钟后自动恢复"。
		"autoRevertMinutes": autoRevertMinutes(revertMs),
	})
}

// autoRevertMinutes 把 revertAt 折算成"还有几分钟回退"（0 = 不回退）。
func autoRevertMinutes(revertMs int64) int64 {
	if revertMs == 0 {
		return 0
	}
	d := time.Until(time.UnixMilli(revertMs))
	if d <= 0 {
		return 0
	}
	return int64(d.Round(time.Minute) / time.Minute)
}

// handleMetrics 实现 GET /system/metrics。
//
// 真实数据源：
//   - transfer：传输引擎累计计数 + 队列深度 + 在飞任务数（引擎自己维护）；
//   - cache：CacheMetrics（生产当前未装配 → 无该段）；
//   - errors：sync_state 的 failed/conflict 计数（GROUP BY，同一条 SQL）；
//   - runtime：goroutine 数与堆/GC 数字（runtime 包）。
//
// 明确**不做**（缺内核，架构师已确认属 M4）：驱动延迟直方图（drives[]）、
// 按盘聚合、7 日命中率（当前只有进程内计数器，没有历史落库）。
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{}

	// ---- runtime（任何装配状态下都有） ----
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	data["runtime"] = map[string]any{
		"goroutines":     runtime.NumGoroutine(),
		"heapAllocBytes": int64(ms.HeapAlloc),
		"heapInuseBytes": int64(ms.HeapInuse),
		"sysBytes":       int64(ms.Sys),
		"numGC":          ms.NumGC,
		"goVersion":      runtime.Version(),
	}

	// ---- transfer（引擎未装配则整段不出现） ----
	if s.svc != nil && s.svc.Engine() != nil {
		eng := s.svc.Engine()
		st := eng.Stats()
		data["transfer"] = map[string]any{
			"done":       st.Done,
			"failed":     st.Failed,
			"canceled":   st.Canceled,
			"retried":    st.Retried,
			"queueDepth": eng.QueueDepth(),
			"running":    eng.RunningCount(),
		}
	}

	// ---- cache（生产当前未装配；见 CacheMetrics 注释） ----
	if s.opt.CacheMetrics != nil {
		snap := s.opt.CacheMetrics.CacheSnapshot()
		cache := map[string]any{
			"usedBytes":  snap.UsedBytes,
			"limitBytes": snap.LimitBytes,
			"hits":       snap.Hits,
			"misses":     snap.Misses,
			"evictions":  snap.Evictions,
		}
		if total := snap.Hits + snap.Misses; total > 0 {
			cache["hitRate"] = float64(snap.Hits) / float64(total)
		}
		data["cache"] = cache
	}

	// ---- errors（条目级失败/冲突计数；读库失败不阻断其它段） ----
	if s.svc != nil && s.svc.Store() != nil {
		bestEffort(s.opt.Logger, "errors", func() {
			if byState, err := s.svc.Store().SyncStates().CountByState(r.Context(), ""); err == nil {
				data["errors"] = map[string]any{
					string(model.StateFailed):   byState[model.StateFailed],
					string(model.StateConflict): byState[model.StateConflict],
				}
			}
		})
	}
	WriteOK(w, r, data)
}

// bestEffort 执行一段**可选**的数据补充：出错（含半装配的 Store 引发的
// panic）就整段跳过并记一条 WARN，绝不让"多给一个字段"把端点打成 500。
//
// 为什么这里明确吞 panic 而不让它冒到 recoverMiddleware：指标与诊断包是用户
// 在"出故障时"才打开的页面，它们自己 500 等于把唯一的观测手段也砸了。
// 代价是要能看见跳过——所以每次都记 section 与 panic 文本，且只包住
// 可选段（真实业务路径不经过这里）。
func bestEffort(log *slog.Logger, section string, fn func()) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Warn("api.optional_section_skipped",
				"section", section, "panic", fmt.Sprint(rec))
		}
	}()
	fn()
}

// diagnosticReport 是诊断包主体（落盘内容与响应内联内容完全相同）。
type diagnosticReport struct {
	GeneratedAt int64             `json:"generatedAt"`
	Version     version.Info      `json:"version"`
	OS          string            `json:"os"`
	ProviderID  string            `json:"providerId,omitempty"`
	DBVersion   int               `json:"dbVersion"`
	LogLevel    string            `json:"logLevel,omitempty"`
	Runtime     map[string]any    `json:"runtime"`
	Sync        map[string]any    `json:"sync,omitempty"`
	Paths       map[string]string `json:"paths"`
	Config      map[string]string `json:"config,omitempty"`
	Notes       []string          `json:"notes"`
}

// handleDiagnostics 实现 POST /system/diagnostics。
//
// 请求体：{includeConfig: true, includePaths: false}（两个开关都可缺省）。
//
// includePaths 的语义（安全边界，别想当然）：
//   - false（默认）：所有路径键交给 logx.Redactor 打码（`C:/***/***`），
//     另给 `*Name` 只留末段名，用户仍能说清"哪个目录"但贴出去不泄露用户名；
//   - true：原样给出绝对路径（用户显式要求，用于本地自排查）。
//
// 凭证与文件内容**任何开关下都不进包**：配置走 Redactor 的敏感键规则，
// 凭证本体存在 DPAPI 的 secrets.dat 里，诊断包根本不去读它。
func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IncludeConfig *bool `json:"includeConfig"`
		IncludePaths  *bool `json:"includePaths"`
	}
	includeConfig, includePaths := true, false
	if r.ContentLength > 0 {
		if err := decodeJSON(w, r, &body); err != nil {
			WriteError(w, r, err)
			return
		}
		if body.IncludeConfig != nil {
			includeConfig = *body.IncludeConfig
		}
		if body.IncludePaths != nil {
			includePaths = *body.IncludePaths
		}
	}
	ctx := r.Context()
	rep := diagnosticReport{
		GeneratedAt: time.Now().UnixMilli(),
		Version:     version.Get(),
		OS:          runtime.GOOS + "/" + runtime.GOARCH,
		ProviderID:  s.opt.ProviderID,
		Paths:       map[string]string{},
		Notes: []string{
			"诊断包不含文件内容与凭证明文（凭证存于 DPAPI 加密的 secrets.dat，本包不读取）",
		},
	}

	// 系统信息（复用 /system/info 的快照源；未装配则跳过该块）。
	if s.opt.Info != nil {
		if info, err := s.opt.Info(ctx); err == nil {
			rep.DBVersion = info.DBVersion
			rep.LogLevel = info.LogLevel
			rep.OS = info.OS
		}
	}

	// 运行态摘要（真实数字）。
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	rep.Runtime = map[string]any{
		"goroutines":     runtime.NumGoroutine(),
		"heapAllocBytes": int64(ms.HeapAlloc),
		"numGC":          ms.NumGC,
		"uptimeHint":     "process-start 未持久化；此处仅给当前内存/协程数",
	}

	// 路径（按 includePaths 决定打码；另给只读的名称摘要）。
	red := logx.NewRedactor(includePaths)
	putPath := func(key, p string) {
		if p == "" {
			return
		}
		rep.Paths[key] = red.RedactValue("path", p)
		if !includePaths {
			// 只保留末段名（不含用户名）：默认档位下用户仍能核对"是哪个目录"。
			rep.Paths[key+"Base"] = filepath.Base(p)
		}
	}
	putPath("dataDir", s.opt.DataDir)
	putPath("dbFile", s.opt.DBPath)
	if s.opt.Info != nil {
		if info, err := s.opt.Info(ctx); err == nil {
			putPath("cacheRoot", info.CacheRoot)
			putPath("logFile", info.LogFile)
		}
	}
	if s.opt.DBPath != "" {
		if st, err := os.Stat(s.opt.DBPath); err == nil {
			rep.Paths["dbSizeBytes"] = fmt.Sprintf("%d", st.Size())
		}
	}

	// 同步面摘要（有服务层才有；半装配的 Store 缺段而不是 500）。
	if s.svc != nil && s.svc.Store() != nil {
		bestEffort(s.opt.Logger, "diagnostics.sync", func() {
			if roots, err := s.svc.Store().SyncRoots().List(ctx); err == nil {
				byState := map[string]int{}
				for i := range roots {
					byState[string(roots[i].State)]++
				}
				rep.Sync = map[string]any{"roots": len(roots), "rootsByState": byState}
			}
			if byState, err := s.svc.Store().SyncStates().CountByState(ctx, ""); err == nil {
				entries := map[string]int64{}
				for st, n := range byState {
					if st.IsValid() {
						entries[string(st)] = n
					}
				}
				if rep.Sync == nil {
					rep.Sync = map[string]any{}
				}
				rep.Sync["entriesByState"] = entries
			}
		})
	}

	// 配置（脱敏后逐键展开；开关关闭则整段不出现）。
	if includeConfig && s.opt.DiagConfig != nil {
		raw, err := s.opt.DiagConfig()
		if err != nil {
			WriteError(w, r, err)
			return
		}
		cfg := make(map[string]string, len(raw))
		for k, v := range raw {
			cfg[k] = red.RedactValue(k, stringifyConfigValue(v))
		}
		rep.Config = cfg
	}
	if !includePaths {
		rep.Notes = append(rep.Notes,
			"includePaths=false：路径已打码（只保留盘符/首段与末段名）；需要完整路径请显式传 includePaths=true")
	}

	// 落盘（DataDir 未装配则只内联返回，不写任何文件）。
	archivePath := ""
	sizeBytes := int64(0)
	if s.opt.DataDir != "" {
		payload, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			WriteError(w, r, model.Wrap(model.CodeSysInternal, err, "序列化诊断包失败"))
			return
		}
		name := "diag-" + time.Now().Format("20060102-150405") + ".json"
		full, err := writeDiagFile(filepath.Join(s.opt.DataDir, "diagnostics"), name, payload)
		if err != nil {
			WriteError(w, r, diagnosticsWriteError(err))
			return
		}
		archivePath = full
		sizeBytes = int64(len(payload))
	}

	WriteOK(w, r, map[string]any{
		// archivePath 是**真实**路径（不打码）：UI 要靠它"打开所在文件夹"，
		// 打码等于把这个功能弄坏。脱敏针对的是"用户会贴给开发者的内容"
		// （report.paths / report.config），不是本机自用的文件位置——
		// 这个 API 只听 127.0.0.1（FR-83），返回本机路径没有额外暴露面。
		"archivePath": archivePath,
		"sizeBytes":   sizeBytes,
		// report 是契约外增量字段：UI 可直接展示，不必去读磁盘上的文件。
		"report": rep,
	})
}

// stringifyConfigValue 把配置值折成字符串（诊断包只做只读展示）。
func stringifyConfigValue(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool, int, int64, float64:
		return fmt.Sprint(t)
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(raw)
	}
}

// diagnosticsWriteError 把落盘错误归类成契约码（磁盘满 = 507 LOCAL_DISK_FULL）。
//
// Windows 的磁盘满是 Win32 ERROR_DISK_FULL(112)/ERROR_HANDLE_DISK_FULL(39)，
// 不是 POSIX ENOSPC，故两种都判：否则用户磁盘满时只会看到 SYS_INTERNAL，
// 排查方向会跑到"程序 bug"上。
func diagnosticsWriteError(err error) error {
	if errors.Is(err, syscall.ENOSPC) || isWindowsDiskFull(err) {
		return model.Wrap(model.CodeLocalDiskFull, err, "诊断包写入失败：磁盘空间不足")
	}
	return model.Wrap(model.CodeSysInternal, err, "诊断包写入失败")
}

// isWindowsDiskFull 判断是否为 Windows 的磁盘满错误（Errno 112 / 39）。
func isWindowsDiskFull(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == 112 || errno == 39 // ERROR_DISK_FULL / ERROR_HANDLE_DISK_FULL
}
