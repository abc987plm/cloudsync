// Package config 负责引导配置（config.json）的读取、校验与向前兼容迁移。
//
// 设计约束（SDD §13.2）：config.json 只放"服务起来之前就要读"的东西
// （端口、缓存根、日志级别、占位引擎、自启）。其余运行期设置在 DB settings 表，
// 因为需要事务化与运行期热更新。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SchemaVersion 是 config.json 的字段版本（【评审 P3-04】与 DB 的
// PRAGMA user_version 是两件事，禁止混用）。
const SchemaVersion = 1

// 默认值（与 SDD §13.2 / §13.6 一致）。
const (
	DefaultPort             = 5244
	DefaultPortFallback     = 20
	DefaultCacheLimitBytes  = 20 << 30 // 20GB
	DefaultLogLevel         = "INFO"
	DefaultLogMaxSizeMB     = 10 // 本轮按主理人裁定取 10MB×5（文档最终形态为 20MB×10）
	DefaultLogMaxFiles      = 5
	DefaultPlaceholder      = "cfapi"
	DefaultCFAPIFallback    = "winfsp_junction"
	DefaultStartDelaySecond = 5
	// MaxRequestBodyBytes 是 HTTP API 请求体上限（SDD §12.1）。
	MaxRequestBodyBytes = 1 << 20
)

// Config 是 config.json 的内存表示。
type Config struct {
	Schema            int         `json:"schema"`
	ProviderID        string      `json:"providerId"`
	Port              int         `json:"port"`
	PortFallbackTries int         `json:"portFallbackTries"`
	AccessToken       Token       `json:"accessToken"`
	Cache             Cache       `json:"cache"`
	Log               Log         `json:"log"`
	Placeholder       Placeholder `json:"placeholder"`
	Startup           Startup     `json:"startup"`
	Advanced          Advanced    `json:"advanced"`
}

// Token 是本地 HTTP 服务的访问令牌开关（FR-83）。
type Token struct {
	Enabled bool   `json:"enabled"`
	Value   string `json:"value"`
}

// Cache 是内容缓存的基础配置。
type Cache struct {
	Root       string `json:"root"`
	LimitBytes int64  `json:"limitBytes"`
	Policy     string `json:"policy"`
}

// Log 是日志子系统配置。
type Log struct {
	Level     string `json:"level"`
	MaxSizeMB int    `json:"maxSizeMB"`
	MaxFiles  int    `json:"maxFiles"`
	// PathPlaintext 为 true 时日志里的路径不打码（settings.log.pathPlaintext 的文件侧镜像）。
	PathPlaintext bool `json:"pathPlaintext"`
}

// Placeholder 是占位文件引擎配置（ADR-01 + §4.1 运行时自适应）。
type Placeholder struct {
	// Engine 是旧三值字段（cfapi|winfsp_junction|hydrate_on_open）：
	// 保留兼容，读配置时一次性迁移进 Mode（迁移规则见 MigratePlaceholder）。
	Engine        string `json:"engine"`
	CFAPIFallback string `json:"cfapiFallback"`
	// Mode 是运行时自适应开关（SDD §4.1 切换开关）：auto|cfapi|l1|winfsp_junction。
	// auto = 启动探测决定；cfapi/l1 = 强制（跳过自动选择）；
	// winfsp_junction = L2 兜底（T-22 落地，行为同 l1 占位 + junction 标注）。
	Mode string `json:"mode"`
	// Probe 是最近一次探测结果（auto 模式每次冷启动重探并覆盖）。
	Probe ProbeState `json:"probe"`
}

// ProbeState 是 CfAPI 能力探测的持久化结论（SDD §4.1 ②）。
type ProbeState struct {
	// Available 为 true 时原生路径可用。
	Available bool `json:"available"`
	// At 是探测时刻（Unix ms；0 = 未探测过）。
	At int64 `json:"at"`
	// HResult 是失败 HRESULT（0 = 成功或非 HRESULT 失败如 DLL 缺失）。
	HResult uint32 `json:"hresult"`
	// Mode 是本次探测的判定（cfapi|l1；空 = 未探测）。
	Mode string `json:"mode"`
	// Reason 是固定判定理由（cfapi.Reason* 常量；落 UI 诊断展示）。
	Reason string `json:"reason,omitempty"`
}

// 占位模式枚举（SDD §4.1 切换开关）。
const (
	PlaceholderModeAuto           = "auto"
	PlaceholderModeCFAPI          = "cfapi"
	PlaceholderModeL1             = "l1"
	PlaceholderModeWinFspJunction = "winfsp_junction"
	DefaultPlaceholderMode        = PlaceholderModeAuto
)

// Startup 是开机自启与托盘行为配置。
type Startup struct {
	AutoStart      bool `json:"autoStart"`
	StartDelaySec  int  `json:"startDelaySec"`
	MinimizeToTray bool `json:"minimizeToTray"`
}

// Advanced 是实验性开关。
type Advanced struct {
	LongPath          bool `json:"longPath"`
	ExperimentalDelta bool `json:"experimentalDelta"`
}

// Default 返回带全部默认值的配置（不读磁盘）。
func Default() Config {
	return Config{
		Schema:            SchemaVersion,
		ProviderID:        "9f2c1a44-7b31-4c8e-a12d-5e713b90cc11",
		Port:              DefaultPort,
		PortFallbackTries: DefaultPortFallback,
		AccessToken:       Token{Enabled: false, Value: ""},
		Cache: Cache{
			Root:       "",
			LimitBytes: DefaultCacheLimitBytes,
			Policy:     "hybrid",
		},
		Log: Log{
			Level:     DefaultLogLevel,
			MaxSizeMB: DefaultLogMaxSizeMB,
			MaxFiles:  DefaultLogMaxFiles,
		},
		Placeholder: Placeholder{Engine: DefaultPlaceholder, CFAPIFallback: DefaultCFAPIFallback},
		// Mode 故意留空：migrate() 依旧 engine 三值一次性迁移；全空 → auto。
		// 直接给默认值会让"旧配置缺 mode 字段"与"显式 auto"无法区分，吞掉迁移。
		Startup:  Startup{AutoStart: true, StartDelaySec: DefaultStartDelaySecond, MinimizeToTray: true},
		Advanced: Advanced{LongPath: true, ExperimentalDelta: false},
	}
}

// Load 读取 path 指向的 config.json：
//   - 文件不存在时返回默认配置（ErrNotExist 单独返回，供首次启动向导判断）；
//   - schema 低于当前版本时用 migrate 补齐默认值（NFR-53 升级不丢配置）；
//   - schema 高于当前版本直接报错，禁止静默降级。
func Load(path string) (Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("读取配置文件失败 %s: %w", path, err)
	}
	if len(raw) == 0 {
		return cfg, nil
	}
	// 先解到默认值之上，实现"缺字段取默认值"的语义。
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Default(), fmt.Errorf("解析配置文件失败 %s: %w", path, err)
	}
	if cfg.Schema > SchemaVersion {
		return Default(), fmt.Errorf("配置文件版本 %d 高于本程序支持的 %d，请升级程序", cfg.Schema, SchemaVersion)
	}
	migrated := cfg.migrate()
	if err := migrated.Validate(); err != nil {
		return Default(), err
	}
	return migrated, nil
}

// migrate 把低版本配置补齐为当前版本（只加字段，不改语义）。
func (c Config) migrate() Config {
	d := Default()
	if c.Schema < 1 || c.Schema == 0 {
		c.Schema = SchemaVersion
	}
	if c.Port <= 0 || c.Port > 65535 {
		c.Port = d.Port
	}
	if c.PortFallbackTries <= 0 {
		c.PortFallbackTries = d.PortFallbackTries
	}
	if c.Cache.Policy == "" {
		c.Cache.Policy = d.Cache.Policy
	}
	if c.Cache.LimitBytes == 0 {
		c.Cache.LimitBytes = d.Cache.LimitBytes
	}
	if c.Log.Level == "" {
		c.Log.Level = d.Log.Level
	}
	if c.Log.MaxSizeMB <= 0 {
		c.Log.MaxSizeMB = d.Log.MaxSizeMB
	}
	if c.Log.MaxFiles <= 0 {
		c.Log.MaxFiles = d.Log.MaxFiles
	}
	if c.Placeholder.Engine == "" {
		c.Placeholder.Engine = d.Placeholder.Engine
	}
	if c.Placeholder.CFAPIFallback == "" {
		c.Placeholder.CFAPIFallback = d.Placeholder.CFAPIFallback
	}
	// 旧三值 engine 一次性迁移为 Mode（SDD §4.1 ④ 映射规则）：
	// cfapi → cfapi、hydrate_on_open → l1、winfsp_junction → winfsp_junction。
	c.Placeholder = MigratePlaceholder(c.Placeholder)
	if c.Startup.StartDelaySec < 0 {
		c.Startup.StartDelaySec = d.Startup.StartDelaySec
	}
	return c
}

// MigratePlaceholder 补齐 Mode 并映射旧 engine 三值（幂等；Mode 已有合法值时不迁移）。
func MigratePlaceholder(p Placeholder) Placeholder {
	switch p.Mode {
	case PlaceholderModeAuto, PlaceholderModeCFAPI, PlaceholderModeL1, PlaceholderModeWinFspJunction:
		return p // 已是新口径
	case "":
		switch p.Engine {
		case "cfapi":
			p.Mode = PlaceholderModeCFAPI
		case "hydrate_on_open":
			p.Mode = PlaceholderModeL1
		case "winfsp_junction":
			p.Mode = PlaceholderModeWinFspJunction
		default:
			p.Mode = DefaultPlaceholderMode
		}
		return p
	default:
		p.Mode = DefaultPlaceholderMode // 非法值回退 auto（Validate 兜底）
		return p
	}
}

// Validate 校验配置取值域。返回的错误可直接展示给用户（不含凭证）。
func (c Config) Validate() error {
	if c.Schema != SchemaVersion {
		return fmt.Errorf("配置 schema 必须为 %d，实际 %d", SchemaVersion, c.Schema)
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("端口 %d 超出范围 1–65535", c.Port)
	}
	if c.PortFallbackTries < 0 || c.PortFallbackTries > 100 {
		return fmt.Errorf("端口回退次数 %d 超出范围 0–100", c.PortFallbackTries)
	}
	switch strings.ToUpper(c.Log.Level) {
	case "ERROR", "WARN", "INFO", "DEBUG":
	default:
		return fmt.Errorf("日志级别 %q 非法（仅 ERROR/WARN/INFO/DEBUG）", c.Log.Level)
	}
	switch c.Placeholder.Engine {
	case "cfapi", "winfsp_junction", "hydrate_on_open":
	default:
		return fmt.Errorf("占位引擎 %q 非法", c.Placeholder.Engine)
	}
	switch c.Placeholder.Mode {
	// "" 合法：migrate() 迁移前的缺省形态（语义 = auto；落盘前已被 migrate 补齐）。
	case "", PlaceholderModeAuto, PlaceholderModeCFAPI, PlaceholderModeL1, PlaceholderModeWinFspJunction:
	default:
		return fmt.Errorf("占位模式 %q 非法（仅 auto/cfapi/l1/winfsp_junction）", c.Placeholder.Mode)
	}
	switch c.Placeholder.Probe.Mode {
	case "", PlaceholderModeCFAPI, PlaceholderModeL1:
	default:
		return fmt.Errorf("探测判定 %q 非法（仅空/cfapi/l1）", c.Placeholder.Probe.Mode)
	}
	switch c.Cache.Policy {
	case "hybrid", "lru", "lfu":
	default:
		return fmt.Errorf("缓存策略 %q 非法", c.Cache.Policy)
	}
	if c.Cache.LimitBytes < 0 {
		return fmt.Errorf("缓存上限不得为负")
	}
	return nil
}

// Save 原子写入配置文件（tmp → rename）。
func (c Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("写入临时配置失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	return nil
}

// LogLevelSlog 把配置里的级别字符串转成 slog 使用的规范大写形式。
func (c Config) LogLevelSlog() string {
	return strings.ToUpper(c.Log.Level)
}
