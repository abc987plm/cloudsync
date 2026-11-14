// Package logx 是全局唯一的日志门面（SDL §13.6）。
//
// 职责：
//  1. 基于 log/slog 输出 JSON 行，字段名固定为 ts / lvl / mod / msg / trace_id；
//  2. 在 Handler 层强制脱敏（凭证只留前 4 字符，路径中间打码）；
//  3. 按「日期分文件 + 大小轮转」写盘，自己不引第三方库；
//  4. DEBUG 级别 30 分钟后自动降回 INFO（FR-85）。
//
// 业务代码只允许用本包，禁止 fmt.Print* / log.Print*（CI grep 拦截）。
package logx

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// 字段名常量，保证全库统一。
const (
	fieldTime  = "ts"
	fieldLevel = "lvl"
	fieldMsg   = "msg"
	fieldMod   = "mod"
	fieldTrace = "trace_id"
)

// debugAutoRevert 是 DEBUG 级别的自动回退时长（FR-85）。
const debugAutoRevert = 30 * time.Minute

// ctxKey 是本包私有的 context key 类型（避免与其他包的 key 冲突）。
type ctxKey struct{ name string }

var traceKey = ctxKey{name: "trace_id"}

// loggerKey 用于把请求级 Logger 放进 context（中间件注入，handler 取用）。
var loggerKey = ctxKey{name: "logger"}

// IntoContext 把 Logger 放进 context，供中间件链路传递。
func IntoContext(ctx context.Context, l *slog.Logger) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, loggerKey, l)
}

// FromContext 取出 context 里的 Logger；不存在时返回 nil（调用方需判空）。
func FromContext(ctx context.Context) *slog.Logger {
	if ctx == nil {
		return nil
	}
	l, ok := ctx.Value(loggerKey).(*slog.Logger)
	if !ok {
		return nil
	}
	return l
}

// WithTraceID 把 trace_id 放进 context，后续所有日志自动带上该字段。
func WithTraceID(ctx context.Context, traceID string) context.Context {
	if traceID == "" {
		return ctx
	}
	return context.WithValue(ctx, traceKey, traceID)
}

// TraceIDFrom 从 context 取出 trace_id，不存在返回空串。
func TraceIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, ok := ctx.Value(traceKey).(string)
	if !ok {
		return ""
	}
	return v
}

// ParseLevel 把配置/接口里的级别字符串转为 slog.Level。
// 非法值回退到 INFO 并返回 false，由调用方决定是否报错。
func ParseLevel(s string) (slog.Level, bool) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "ERROR":
		return slog.LevelError, true
	case "WARN":
		return slog.LevelWarn, true
	case "INFO":
		return slog.LevelInfo, true
	case "DEBUG":
		return slog.LevelDebug, true
	default:
		return slog.LevelInfo, false
	}
}

// LevelString 把 slog.Level 转成本项目使用的 4 档大写字符串。
func LevelString(l slog.Level) string {
	switch {
	case l <= slog.LevelDebug:
		return "DEBUG"
	case l <= slog.LevelInfo:
		return "INFO"
	case l <= slog.LevelWarn:
		return "WARN"
	default:
		return "ERROR"
	}
}

// handler 是 slog.Handler 的实现：JSON + 脱敏 + mod/trace_id 注入。
type handler struct {
	inner    slog.Handler
	redactor *Redactor
	mod      string
}

// newHandler 构造 Handler。mod 为组件标签（如 "sync.intake"），可为空。
func newHandler(w io.Writer, level slog.Leveler, mod string, red *Redactor) *handler {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.TimeKey:
				return slog.String(fieldTime, a.Value.Time().Format("2006-01-02T15:04:05.000Z07:00"))
			case slog.LevelKey:
				return slog.String(fieldLevel, LevelString(a.Value.Any().(slog.Level)))
			case slog.MessageKey:
				return slog.String(fieldMsg, a.Value.String())
			case slog.SourceKey:
				return slog.Attr{}
			}
			return a
		},
	})
	return &handler{inner: h, redactor: red, mod: mod}
}

// Enabled 实现 slog.Handler。
func (h *handler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

// Handle 实现 slog.Handler：注入 mod / trace_id 并对属性做脱敏。
func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	if h.mod != "" {
		out.AddAttrs(slog.String(fieldMod, h.mod))
	}
	if tid := TraceIDFrom(ctx); tid != "" {
		out.AddAttrs(slog.String(fieldTrace, tid))
	}
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.redactAttr(a))
		return true
	})
	return h.inner.Handle(ctx, out)
}

// WithAttrs 实现 slog.Handler。
func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	red := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		red = append(red, h.redactAttr(a))
	}
	return &handler{inner: h.inner.WithAttrs(red), redactor: h.redactor, mod: h.mod}
}

// WithGroup 实现 slog.Handler。
func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &handler{inner: h.inner.WithGroup(name), redactor: h.redactor, mod: h.mod}
}

// redactAttr 按脱敏规则改写属性值（递归处理 Group）。
func (h *handler) redactAttr(a slog.Attr) slog.Attr {
	if h.redactor == nil {
		return a
	}
	if a.Value.Kind() == slog.KindGroup {
		grp := a.Value.Group()
		out := make([]slog.Attr, 0, len(grp))
		for _, g := range grp {
			out = append(out, h.redactAttr(g))
		}
		return slog.Group(a.Key, attrsToAny(out)...)
	}
	if a.Value.Kind() == slog.KindString {
		v := a.Value.String()
		if masked := h.redactor.RedactValue(a.Key, v); masked != v {
			return slog.String(a.Key, masked)
		}
	}
	return a
}

// attrsToAny 把 []slog.Attr 转成 slog.Group 需要的 []any。
func attrsToAny(attrs []slog.Attr) []any {
	out := make([]any, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, a)
	}
	return out
}

// Options 是日志子系统初始化参数。
type Options struct {
	// Dir 是日志目录；为空则只输出到 Stderr（单测/CLI 场景）。
	Dir string
	// Level 是初始级别字符串（ERROR/WARN/INFO/DEBUG，大小写不敏感）。
	Level string
	// MaxSizeBytes 是单文件上限，默认 10MB。
	MaxSizeBytes int64
	// MaxFiles 是历史份数，默认 5。
	MaxFiles int
	// PathPlaintext 为 true 时日志路径不打码。
	PathPlaintext bool
	// AlsoStderr 为 true 时同时写 stderr（前台调试用）。
	AlsoStderr bool
	// Now 可注入时钟（单测）。
	Now func() time.Time
}

// Logger 是包装后的结构化日志器，额外提供运行期级别切换与资源释放。
type Logger struct {
	*slog.Logger

	level   *slog.LevelVar
	writer  *RotatingWriter
	sink    io.Writer
	redact  *Redactor
	now     func() time.Time
	mu      sync.Mutex
	revertT *time.Timer
	revertA time.Time
}

// New 初始化日志子系统并返回 Logger。
//
// 参数非法时返回错误（而不是 panic），由 app 决定是降级到 stderr 还是退出：
// 日志目录不可写不应导致守护进程起不来，app 会用 stderr 兜底。
func New(opts Options) (*Logger, error) {
	lvl, ok := ParseLevel(opts.Level)
	if !ok {
		lvl = slog.LevelInfo
	}
	lv := new(slog.LevelVar)
	lv.Set(lvl)

	red := NewRedactor(opts.PathPlaintext)
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	var sink io.Writer = os.Stderr
	var rw *RotatingWriter
	if opts.Dir != "" {
		w, err := NewRotatingWriter(RotateConfig{
			Dir:          opts.Dir,
			Prefix:       "cloudsync",
			MaxSizeBytes: opts.MaxSizeBytes,
			MaxFiles:     opts.MaxFiles,
			Now:          now,
		})
		if err != nil {
			return nil, err
		}
		rw = w
		if opts.AlsoStderr {
			sink = io.MultiWriter(w, os.Stderr)
		} else {
			sink = w
		}
	}

	h := newHandler(sink, lv, "", red)
	return &Logger{
		Logger: slog.New(h),
		level:  lv,
		writer: rw,
		sink:   sink,
		redact: red,
		now:    now,
	}, nil
}

// Named 返回带组件标签（mod 字段）的子日志器。
func (l *Logger) Named(mod string) *slog.Logger {
	if l == nil || l.Logger == nil {
		return slog.Default().With(fieldMod, mod)
	}
	h := newHandler(l.sinkWriter(), l.level, mod, l.redact)
	return slog.New(h)
}

// sinkWriter 返回当前写入目标（用于构造带 mod 的子 Handler）。
func (l *Logger) sinkWriter() io.Writer {
	if l.sink != nil {
		return l.sink
	}
	return os.Stderr
}

// SetLevel 运行期切换级别。
//
// 切到 DEBUG 时启动 30 分钟定时器自动回到 INFO（FR-85 硬要求：
// 防止用户开了 DEBUG 忘记关，把磁盘写满）。
// 返回自动回退时刻，0 表示不会回退。
func (l *Logger) SetLevel(level string) (time.Time, error) {
	lv, ok := ParseLevel(level)
	if !ok {
		return time.Time{}, &invalidLevelError{level: level}
	}
	l.level.Set(lv)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.revertT != nil {
		l.revertT.Stop()
		l.revertT = nil
	}
	l.revertA = time.Time{}
	if lv != slog.LevelDebug {
		return time.Time{}, nil
	}
	l.revertA = l.now().Add(debugAutoRevert)
	l.revertT = time.AfterFunc(debugAutoRevert, func() {
		l.level.Set(slog.LevelInfo)
		l.mu.Lock()
		l.revertA = time.Time{}
		l.mu.Unlock()
	})
	return l.revertA, nil
}

// CurrentLevel 返回当前级别字符串（ERROR/WARN/INFO/DEBUG）。
func (l *Logger) CurrentLevel() string {
	return LevelString(l.level.Level())
}

// RevertAt 返回 DEBUG 自动回退时刻，未开启自动回退时返回零值。
func (l *Logger) RevertAt() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.revertA
}

// CurrentFile 返回当前日志文件路径（诊断包用）。
func (l *Logger) CurrentFile() string {
	if l.writer == nil {
		return ""
	}
	return l.writer.CurrentFile()
}

// Close 停止定时器并关闭日志文件。
func (l *Logger) Close() error {
	l.mu.Lock()
	if l.revertT != nil {
		l.revertT.Stop()
		l.revertT = nil
	}
	l.mu.Unlock()
	if l.writer == nil {
		return nil
	}
	return l.writer.Close()
}

// invalidLevelError 表示不可识别的日志级别。
type invalidLevelError struct{ level string }

// Error 实现 error。
func (e *invalidLevelError) Error() string {
	return "非法的日志级别: " + e.level + "（仅 ERROR/WARN/INFO/DEBUG）"
}
