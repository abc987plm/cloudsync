// 本文件承载 WebDAV 驱动实例的生命周期、能力探测与服务端能力实测。
//
// 探测策略（重要设计决策，见报告"偏差"小节）：
//   - **只读探测**：Range 用"对一个已存在文件发 1 字节 Range GET"，零副作用；
//   - **不主动探测 MOVE/COPY**：主动发 MOVE 要么可能移动用户文件（源名撞车），
//     要么得先创建临时文件（只读账号会 403）—— 两者都不可接受。
//     因此 MOVE/COPY 走 **惰性探测**：OPTIONS 的 Allow 头只作负向信号
//     （声明里没有 MOVE 就认定不支持），否则乐观声明，等第一次真实调用拿到
//     405/501 时翻转能力位并记录降级事实。翻转后的能力会被上层
//     （Account.CapsOverride）持久化，做到"学一次，记一生"。

package webdav

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// DriverID 是 WebDAV 驱动的固定 ID（虚拟路径第 1 段）。
const DriverID = "webdav"

// DriverVersion 是驱动实现版本。
const DriverVersion = "1.0.0"

// SpaceRootID 是单空间驱动的唯一空间 ID。
const SpaceRootID = "root"

// 账号设置项键名（AccountConfig.Settings）。
const (
	// SettingURL 是 WebDAV 服务地址（必填）。
	SettingURL = "url"
	// SettingRoot 是附加在地址之下的子目录（可空）。
	SettingRoot = "root"
	// SettingAuthMode 是鉴权方式：basic / none / digest。
	SettingAuthMode = "authMode"
	// SettingUser 是用户名（也可放在 Credentials["user"]）。
	SettingUser = "user"
)

// 凭据键名（AccountConfig.Credentials）。
const (
	// CredUser 是 Basic 用户名。
	CredUser = "user"
	// CredPass 是 Basic 密码 / 应用专用密码。
	CredPass = "pass"
)

// probeTTL 是能力探测结果的内存缓存时长（上层另有 24h 落盘缓存）。
const probeTTL = 24 * time.Hour

// Driver 是 WebDAV 驱动实例（一个账号一个实例，stateful）。
type Driver struct {
	mu   sync.RWMutex
	cfg  model.AccountConfig
	cli  *client
	caps model.Capability
	degs []Degradation
	// probedAt 是上次探测时间（零值表示未探测）。
	probedAt time.Time
	// closed 标记是否已关闭。
	closed bool
	// now 可注入的时钟（测试用）。
	now func() time.Time
	// listCache 是目录枚举缓存（见 cache.go）：消掉 Readdir 循环里的重复 PROPFIND。
	listCache *dirListCache
	// cacheOff 关闭 List 缓存（**仅测试用**：验证"缓存与绕过缓存结果一致"）。
	// 构造后只读，不在运行期并发修改，故不纳入 mu 保护。
	cacheOff bool
}

// New 创建一个未初始化的 WebDAV 驱动。
func New() *Driver {
	return &Driver{
		caps:      DefaultCapability(),
		now:       time.Now,
		listCache: newDirListCache(),
	}
}

// Descriptor 返回 WebDAV 的注册描述。
func Descriptor() driver.Descriptor {
	return driver.Descriptor{
		Meta: driver.Meta{
			ID:         DriverID,
			Name:       "WebDAV",
			Version:    DriverVersion,
			AuthKinds:  []model.AuthKind{model.AuthKindBasicAuth},
			Tier:       driver.TierCore,
			Category:   driver.CategorySelfHosted,
			SearchKeys: []string{"webdav", "nextcloud", "owncloud", "坚果云", "nas", "自建"},
			RiskLevel:  model.RiskLow,
			Homepage:   "https://www.rfc-editor.org/rfc/rfc4918",
			Credential: model.CredentialPolicy{Kind: model.CredStaticSecret},
			Provenance: driver.Provenance{
				Origin:      driver.OriginSelf,
				License:     driver.LicenseMIT,
				Host:        driver.HostMain,
				UpstreamURL: "https://www.rfc-editor.org/rfc/rfc4918",
			},
		},
		Caps:    DefaultCapability(),
		Factory: func() driver.Driver { return New() },
	}
}

// Meta 实现 driver.Driver。
func (d *Driver) Meta() driver.Meta { return Descriptor().Meta }

// Init 实现 driver.Driver：解析设置与凭据，做一次轻量 PROPFIND 验证可用性。
func (d *Driver) Init(ctx context.Context, cfg model.AccountConfig) error {
	cc, err := clientConfigOf(cfg)
	if err != nil {
		return err
	}
	cli, err := newClient(cc)
	if err != nil {
		return err
	}
	// 一次 Depth:0 的 PROPFIND 同时验证三件事：网络可达、TLS 受信、凭据有效。
	if _, err := cli.propfind(ctx, "", 0); err != nil {
		cli.close()
		return err
	}

	d.mu.Lock()
	old := d.cli
	d.cfg = cfg
	d.cli = cli
	d.closed = false
	if cfg.CapsOverride != nil {
		// 上层传入的是上次探测的快照，直接采用（避免每次启动重探）。
		d.caps = cfg.CapsOverride.Normalize()
	}
	d.mu.Unlock()
	// 换账号/换配置：旧目录缓存一律作废（rel 是相对路径，跨账号会张冠李戴）。
	if d.listCache != nil {
		d.listCache.reset()
	}
	if old != nil {
		old.close()
	}
	return nil
}

// Close 实现 driver.Driver。
func (d *Driver) Close() error {
	d.mu.Lock()
	cli := d.cli
	d.cli = nil
	d.closed = true
	d.mu.Unlock()
	if cli != nil {
		cli.close()
	}
	if d.listCache != nil {
		d.listCache.reset()
	}
	return nil
}

// clientConfigOf 把账号配置折算成客户端配置。
//
// 优先级：Credentials 里的凭据覆盖 Settings 里的同名项 ——
// 因为凭据来自加密的 secrets.dat，而 Settings 会以明文出现在配置文件中。
func clientConfigOf(cfg model.AccountConfig) (clientConfig, error) {
	s := cfg.Settings
	mode, err := parseAuthMode(s[SettingAuthMode])
	if err != nil {
		return clientConfig{}, err
	}
	user := strings.TrimSpace(s[SettingUser])
	if v, ok := cfg.Credentials[CredUser]; ok && strings.TrimSpace(v) != "" {
		user = v
	}
	pass := ""
	if v, ok := cfg.Credentials[CredPass]; ok {
		pass = v
	}
	return clientConfig{
		baseURL:     strings.TrimSpace(s[SettingURL]),
		root:        s[SettingRoot],
		user:        user,
		pass:        pass,
		mode:        mode,
		proxyMode:   cfg.ProxyMode,
		proxyURL:    cfg.ProxyURL,
		fingerprint: cfg.CertFingerprint,
		timeout:     driver.DefaultTimeout,
	}, nil
}

// Capability 实现 driver.Driver（纯内存读，不做 IO）。
func (d *Driver) Capability() model.Capability {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.caps
}

// Degradations 返回当前的降级事实清单（诊断/UI 用；非 driver.Driver 接口方法）。
func (d *Driver) Degradations() []Degradation {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return append([]Degradation(nil), d.degs...)
}

// Probe 实现 driver.Driver：实测服务端能力并修正声明。
func (d *Driver) Probe(ctx context.Context, spaceID string) (model.Capability, error) {
	d.mu.RLock()
	cli := d.cli
	probedAt := d.probedAt
	cached := d.caps
	d.mu.RUnlock()
	if cli == nil {
		return model.Capability{}, model.E(model.CodeSysInvalidState, "WebDAV 驱动尚未 Init")
	}
	if !probedAt.IsZero() && d.now().Sub(probedAt) < probeTTL {
		return cached, nil
	}

	facts, err := cli.detect(ctx)
	if err != nil {
		return model.Capability{}, err
	}
	caps, degs := deriveCapability(DefaultCapability(), facts)

	d.mu.Lock()
	// 惰性探测得到的事实优先：一次真实调用已经证明不支持的维度，
	// 不能因为一次"没探测到"的重新探测而复活（否则会反复 405 抖动）。
	for _, dg := range d.degs {
		switch dg.Aspect {
		case AspectMove:
			caps.SupportsMove = false
			caps.SupportsRename = false
		case AspectCopy:
			caps.SupportsCopy = false
		case AspectRange:
			caps.SupportsRange = false
			caps.MaxConcurrentDownload = 1
		}
	}
	d.caps = caps
	d.degs = mergeDegradations(degs, d.degs)
	d.probedAt = d.now()
	d.mu.Unlock()
	return caps, nil
}

// Spaces 实现 driver.Driver：WebDAV 是单空间驱动，只返回一个根。
func (d *Driver) Spaces(ctx context.Context) ([]model.SpaceInfo, error) {
	spec := DefaultSpace()
	quota := model.UnknownQuota()
	if q, err := d.Quota(ctx, spec.ID); err == nil {
		quota = q
	}
	return []model.SpaceInfo{{
		SpaceSpec: spec,
		State:     model.SpaceStateOK,
		Quota:     quota,
	}}, nil
}

// AuthFlow 实现 driver.Driver：Basic 凭据无需跳转，直接标记为已授权。
//
// 这一步**不验证凭据**（验证发生在 Init），因为 UI 的顺序是
// 「填表 → 点测试连接（走 Init 的探活）→ 保存」，授权会话只是把表单值搬过去。
func (d *Driver) AuthFlow(ctx context.Context, req driver.AuthRequest) (driver.AuthSession, error) {
	if req.Kind != model.AuthKindBasicAuth {
		return driver.AuthSession{}, model.E(model.CodeDriverUnsupported,
			"WebDAV 仅支持 BasicAuth，收到 %s", req.Kind)
	}
	url := strings.TrimSpace(req.Extra[SettingURL])
	if url == "" {
		return driver.AuthSession{}, model.E(model.CodeParamInvalid, "WebDAV 地址不得为空")
	}
	return driver.AuthSession{
		SessionID: "webdav-basic",
		ExpiresAt: d.now().Add(5 * time.Minute),
		Status:    model.AuthAuthorized,
		Credentials: map[string]string{
			CredUser: req.Extra[CredUser],
			CredPass: req.Extra[CredPass],
		},
		Settings: map[string]string{
			SettingURL:      url,
			SettingRoot:     req.Extra[SettingRoot],
			SettingAuthMode: string(authBasic),
		},
		Nickname: "WebDAV",
	}, nil
}

// Quota 实现 driver.Driver：读取 RFC 4331 的 quota 属性。
//
// 标准 WebDAV 没有配额，但 Nextcloud/ownCloud/多数 NAS 实现了 RFC 4331，
// 因此这里"能读就读，读不到返回 ErrUnsupported"，由上层把配额显示为未知。
func (d *Driver) Quota(ctx context.Context, spaceID string) (model.Quota, error) {
	d.mu.RLock()
	cli := d.cli
	d.mu.RUnlock()
	if cli == nil {
		return model.Quota{}, model.E(model.CodeSysInvalidState, "WebDAV 驱动尚未 Init")
	}
	ms, err := cli.propfind(ctx, "", 0)
	if err != nil {
		return model.Quota{}, err
	}
	if len(ms.Responses) == 0 {
		return model.Quota{}, model.ErrUnsupported
	}
	q := quotaFromProp(ms.Responses[0].mergeProp())
	if q.Total < 0 && q.Used < 0 {
		return model.Quota{}, model.ErrUnsupported
	}
	return q, nil
}

// AuthProbe 实现 driver.Driver：做一次 Depth:0 PROPFIND 判断凭据存活。
func (d *Driver) AuthProbe(ctx context.Context) (*model.AuthProbeResult, error) {
	d.mu.RLock()
	cli := d.cli
	d.mu.RUnlock()
	if cli == nil {
		return nil, model.E(model.CodeSysInvalidState, "WebDAV 驱动尚未 Init")
	}
	start := d.now()
	_, err := cli.propfind(ctx, "", 0)
	latency := int(d.now().Sub(start).Milliseconds())
	res := &model.AuthProbeResult{HTTPStatus: 200, LatencyMs: latency}
	if err == nil {
		res.Verdict = model.ProbeOK
		return res, nil
	}
	ae, ok := model.AsAppError(err)
	if !ok {
		res.Verdict = model.ProbeNetError
		res.ErrorCode = string(model.CodeNetReset)
		res.Suggest = "检查网络与代理设置"
		return res, nil
	}
	res.HTTPStatus = ae.HTTPStatus
	res.ErrorCode = string(ae.Code)
	res.BizCode = ae.BizCode
	res.RetryAfter = ae.RetryAfter
	res.Suggest = ae.Suggest
	switch ae.Code {
	case model.CodeAuthExpired, model.CodeAuthInvalidGrant:
		res.Verdict = model.ProbeExpired
	case model.CodeAuthFailed:
		res.Verdict = model.ProbeInvalidGrant
	case model.CodeLimitRate429:
		res.Verdict = model.ProbeTempBlocked
	case model.CodeLimitTempBlocked, model.CodeLimitQuotaDay:
		res.Verdict = model.ProbeTempBlocked
	case model.CodePermDenied, model.CodePermReadonly:
		// 403 说明凭据有效但无权限：不是"过期"，也不该停账号，归为网络侧异常由用户修配置。
		res.Verdict = model.ProbeNetError
	default:
		res.Verdict = model.ProbeNetError
	}
	return res, nil
}

// markDegraded 记录一次惰性探测到的降级并翻转对应能力位。
//
// 幂等：同一维度只记录一次；已翻转的能力位不会被"复活"。
func (d *Driver) markDegraded(aspect, reason, effect string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch aspect {
	case AspectMove:
		if !d.caps.SupportsMove && !d.caps.SupportsRename {
			return
		}
		d.caps.SupportsMove = false
		d.caps.SupportsRename = false
	case AspectCopy:
		if !d.caps.SupportsCopy {
			return
		}
		d.caps.SupportsCopy = false
	case AspectRange:
		if !d.caps.SupportsRange {
			return
		}
		d.caps.SupportsRange = false
		d.caps.MaxConcurrentDownload = 1
	default:
		return
	}
	for _, dg := range d.degs {
		if dg.Aspect == aspect {
			return
		}
	}
	d.degs = append(d.degs, Degradation{Aspect: aspect, Reason: reason, Effect: effect})
}

// mergeDegradations 合并两份降级清单（去重，保持首次出现顺序）。
func mergeDegradations(primary, secondary []Degradation) []Degradation {
	out := make([]Degradation, 0, len(primary)+len(secondary))
	seen := make(map[string]struct{}, len(primary)+len(secondary))
	for _, list := range [][]Degradation{primary, secondary} {
		for _, d := range list {
			if _, dup := seen[d.Aspect]; dup {
				continue
			}
			seen[d.Aspect] = struct{}{}
			out = append(out, d)
		}
	}
	return out
}

// 编译期断言：Driver 必须实现 driver.Driver。
var _ driver.Driver = (*Driver)(nil)
