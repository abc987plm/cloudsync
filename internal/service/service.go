// Package service 是 API 与引擎之间的业务层（T-09）。
//
// 职责边界：
//   - 账号生命周期：创建（驱动校验）→ 存储（行 + 凭证分离）→ 驱动实例缓存 → 删除；
//   - 文件操作：直连驱动（浏览/建目录/改名/删除/下载流）；
//   - 传输任务：上传先落暂存盘再入队（HTTP 请求体不能当任务源——请求一断数据就没了）；
//   - 账号状态回写：引擎的"停账号"裁决由本层落库。
//
// 分层约束：service 依赖 store / driver / transport / secret / model，
// 禁止 import api（方向：api → service）。

package service

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cloudsync/drive/internal/authprobe"
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/transport"
)

// Options 是服务层构造参数。
type Options struct {
	// Store 是索引库（必填）。
	Store store.Store
	// Secrets 是凭证存储（必填）。
	Secrets *secret.Store
	// Registry 是驱动注册表（nil = driver.Default()）。
	Registry *driver.Registry
	// SpoolDir 是上传暂存目录（必填，调用方保证已创建）。
	SpoolDir string
	// Notifier 是通知器（nil = 仅日志）。
	Notifier *notify.Notifier
	// ProbePolicy 覆盖探测策略（nil = authprobe.DefaultPolicy）。
	ProbePolicy *authprobe.Policy
	// Diag189 是 189 深度诊断的注入面（零值 = 生产端点 + 20s 超时；
	// 测试注入 httptest 地址以避免真的打外网）。
	Diag189 Diag189Config
}

// Service 是业务层聚合。
type Service struct {
	opt    Options
	reg    *driver.Registry
	engine *transport.Engine

	mu      sync.Mutex
	drivers map[string]driver.Driver // accountID → 已 Init 的实例

	// authMu/authSessions 是授权会话表的独立锁与容器（T-41 授权链路）：
	// 与 drivers 锁分离，避免 2s 一次的状态轮询阻塞文件操作。
	authMu       sync.Mutex
	authSessions map[string]*authSessionState
	fan          *Broadcaster    // 事件扇出器（惰性创建，见 broadcaster.go）
	probeLoop    *authprobe.Loop // 探测循环（惰性构造，见 probe.go）

	spoolAbs string // 暂存目录绝对路径（惰性缓存）
}

// New 构造服务（不启动引擎；引擎由装配层创建后 SetEngine 注入）。
func New(opt Options) (*Service, error) {
	if opt.Store == nil {
		return nil, model.E(model.CodeParamInvalid, "service: Store 不得为空")
	}
	if opt.Secrets == nil {
		return nil, model.E(model.CodeParamInvalid, "service: Secrets 不得为空")
	}
	if opt.Registry == nil {
		opt.Registry = driver.Default()
	}
	return &Service{
		opt:     opt,
		reg:     opt.Registry,
		drivers: make(map[string]driver.Driver, 8),
	}, nil
}

// SetEngine 注入传输引擎（必须在 Engine.Start 之前调用，因为引擎要以本服务为驱动提供者）。
func (s *Service) SetEngine(e *transport.Engine) { s.engine = e }

// Engine 返回传输引擎（nil = 未装配，API 应拒绝传输类端点）。
func (s *Service) Engine() *transport.Engine { return s.engine }

// Store 返回索引库（同步盘 handler 需要直接读写 sync_roots / sync_state，
// 这些面没有包一层 service 方法的必要——store 接口本身就是业务契约）。
func (s *Service) Store() store.Store { return s.opt.Store }

// Driver 实现 transport.DriverProvider：按账号取已 Init 的驱动实例。
//
// 缓存策略：一个账号一个实例（驱动是 stateful 的：连接池、能力探测位）。
// 失效重Init：凭证更新后由 UpdateAccount 主动重建，这里只做懒加载。
func (s *Service) Driver(ctx context.Context, accountID string) (driver.Driver, error) {
	s.mu.Lock()
	if d, ok := s.drivers[accountID]; ok {
		s.mu.Unlock()
		return d, nil
	}
	s.mu.Unlock()

	acc, err := s.opt.Store.Accounts().Get(ctx, accountID)
	if err != nil {
		return nil, err
	}
	cfg := model.AccountConfig{
		AccountID:       acc.ID,
		DriveID:         acc.DriveID,
		Alias:           acc.Alias,
		Settings:        nil, // 由驱动声明需要哪些；M1 从 settings 表读取
		Credentials:     s.opt.Secrets.Get(acc.ID),
		CapsOverride:    acc.CapsOverride,
		Spaces:          nil,
		Readonly:        acc.Readonly,
		CertFingerprint: acc.CertFingerprint,
	}
	if cfg.Settings, err = s.loadSettings(ctx, acc); err != nil {
		return nil, err
	}
	d, err := s.reg.New(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.drivers[acc.ID] = d
	s.mu.Unlock()
	return d, nil
}

// dropDriver 丢弃缓存的驱动实例（账号删除/配置更新时调用）。
func (s *Service) dropDriver(accountID string) {
	s.mu.Lock()
	d := s.drivers[accountID]
	delete(s.drivers, accountID)
	s.mu.Unlock()
	if d != nil {
		_ = d.Close()
	}
}

// accountByPath 按虚拟路径的账号段解析账号行（别名 → 账号）。
func (s *Service) accountByPath(ctx context.Context, p model.CloudPath) (*model.Account, error) {
	acc, err := s.opt.Store.Accounts().GetByAlias(ctx, p.Account)
	if err != nil {
		return nil, err
	}
	return acc, nil
}

// loadSettings 读取账号的驱动配置（settings 表，scope=account，key=账号 ID）。
func (s *Service) loadSettings(ctx context.Context, acc *model.Account) (map[string]string, error) {
	raw, err := s.opt.Store.Settings().Get(ctx, acc.ID, settingsScope)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return map[string]string{}, nil
	}
	m := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "账号配置损坏 id=%s", acc.ID)
	}
	return m, nil
}

// saveSettings 写账号的驱动配置。
func (s *Service) saveSettings(ctx context.Context, accountID string, m map[string]string) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return model.Wrap(model.CodeSysInternal, err, "序列化账号配置失败")
	}
	return s.opt.Store.Settings().Set(ctx, accountID, settingsScope, string(raw))
}

// settingsScope 是账号配置在 settings 表里的作用域。
const settingsScope = "account"

// newAccountID 生成账号 ID。
func newAccountID() string { return uuid.NewString() }

// nowFn 是可注入的时钟（测试用）。
var nowFn = func() int64 { return time.Now().UnixMilli() }

// applyAccountStatus 是给引擎的"停账号"钩子（写库 + 状态即可见）。
func (s *Service) applyAccountStatus(accountID string, status model.AccountStatus, reason string) {
	ctx := context.Background()
	if err := s.opt.Store.Accounts().UpdateStatus(ctx, accountID, status, reason); err != nil {
		return // 状态回写失败只影响展示，不影响传输正确性；记日志由调用方做
	}
}

// ApplyAccountStatus 公开"停账号"钩子，供装配层传给 transport.Options.OnAccountStatus。
func (s *Service) ApplyAccountStatus(accountID string, status model.AccountStatus, reason string) {
	s.applyAccountStatus(accountID, status, reason)
}
