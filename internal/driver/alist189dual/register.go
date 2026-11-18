// SPDX-License-Identifier: AGPL-3.0-or-later
// register.go —— 驱动注册与门面（T-37 M2）。
//
// DualDriver 把 189pc 与 189 两个协议面包装成**一个** driver.Driver
// （drive_id 恒为 "189"）：业务层只见统一抽象（FR-1H 验收第 2 条：
// 业务代码禁止读协议类型），协议差异全部收敛在 selector/errmap 内。
//
// 家庭云只读是四重强制点：本文件在第 2 点（写操作本地拦截）与
// 第 3 点（挂载只读声明）上执行；第 1 点（能力声明）在 capability.go，
// 第 4 点（同步盘方向校验）在 sync 引擎（增量设计 §7.6.1）。
package alist189dual

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"

	cloud189 "github.com/cloudsync/drive/third_party/alist/drivers/189"
	cloud189pc "github.com/cloudsync/drive/third_party/alist/drivers/189pc"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"

	"github.com/cloudsync/drive/internal/driver/alistadapter"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
)

// DualDriver 实现 driver.Driver + ProtocolSwitcher（+ PutParter/RapidUploader 按当前协议面能力）。
//
// 一个账号一个实例（stateful）。所有方法把底层错误折叠成 *model.AppError，
// 且经 selector 记账：解析失败累计触发自动降级（验收③），成功清计数。
type DualDriver struct {
	opts Options

	// authMu 保护 authFlows：AuthFlow 启动时登记 transport，PollAuth 单步
	// 推进时取回。与协议面 mu 分离，避免授权轮询阻塞文件操作。
	authMu    sync.Mutex
	authFlows map[string]QRTransport

	mu          sync.RWMutex
	accountID   string
	cfg         model.AccountConfig
	sel         *Selector
	pc          *protocolFace // 189pc 面（nil = 未握手成功）
	web         *protocolFace // 189 面（nil = 未握手成功）
	familyGroup string        // 家庭组名（display_name 模板填充）
}

// New 构造门面（状态机初始 Probing；Init 完成握手落定）。
func New(opts Options) *DualDriver {
	opts.normalize()
	// 注入时钟贯穿状态机（验收③④⑥：降级时延/24h 重试/滑窗全部走注入时钟）。
	cfg := DefaultSelectorConfig()
	cfg.Now = opts.Now
	return &DualDriver{opts: opts, sel: NewSelector(cfg)}
}

// ---- 注册 ----

// Descriptor 返回天翼云盘的驱动描述（真实 Factory；区别于 T-36 的元数据桩）。
func Descriptor() driver.Descriptor {
	meta := driver.Meta{
		ID:         DriveID,
		Name:       "天翼云盘",
		AuthKinds:  []model.AuthKind{model.AuthKindQRCode, model.AuthKindCookieString},
		SearchKeys: []string{"天翼", "云盘", "中国电信", "189", "alist"},
		RiskLevel:  model.RiskHigh,
		Homepage:   "https://cloud.189.cn/",
		Credential: model.CredentialPolicy{
			Kind:          model.CredSessionCookie,
			RequiresProbe: true,
		},
		Tier:     driver.TierOptional,
		Category: driver.CategoryDomesticMain,
		Provenance: driver.Provenance{
			Origin:         driver.OriginThirdParty,
			License:        driver.LicenseAGPL3,
			UpstreamURL:    AlistUpstreamURL,
			UpstreamCommit: AlistUpstreamTag,
			Derived:        true,
			Host:           driver.HostAlistHost,
		},
	}
	return driver.Descriptor{
		Meta: meta,
		Caps: capsPC(), // 默认按增强模式声明（降级后 Capability() 动态返回 web 面）
		// Factory：生产装配（两协议面经 alistadapter 适配 alist 驱动）。
		Factory: func() driver.Driver { return New(DefaultOptions()) },
	}
}

// AlistUpstreamURL / AlistUpstreamTag 是 vendored alist 的溯源常量（与 PROVENANCE.yaml 同源）。
const (
	AlistUpstreamURL = "https://github.com/AlistGo/alist"
	AlistUpstreamTag = "v3.66.0"
)

// Register 把天翼云盘注册进指定注册表（app 装配层调用；测试用独立注册表）。
func Register(r *driver.Registry) error {
	return r.RegisterDescriptor(Descriptor())
}

// DefaultOptions 生产装配：两协议面都经 alistadapter 适配 third_party 的
// 189/189pc 驱动（ADR-04：协议编解码复用 alist，本包不重造轮子）。
//
// 凭证分工：QR/Cookie 面走 web 协议（Addition.cookie，经 credKeyAliases 注入）；
// 189pc 面需要账号密码（Addition.username/password）——cfg.Credentials 同时
// 含 user/pass 时 PC 握手可用，否则 PC 面握手失败自动落 Web（降级语义）。
func DefaultOptions() Options {
	return Options{
		PCFactory:  alistFaceFactory(func() alistdriver.Driver { return &cloud189pc.Cloud189PC{} }, capsPC()),
		WebFactory: alistFaceFactory(func() alistdriver.Driver { return &cloud189.Cloud189{} }, capsWeb()),
		// 生产默认走真实 HTTP 扫码（open.e.189.cn 5 端点）；测试/回放由
		// Options.QRTransport 显式注入 SnapshotQRTransport 覆盖。
		QRTransport: NewHTTPQRTransport(nil),
	}
}

// alistFaceFactory 把「alist 驱动构造 + Init」包成协议面工厂。
func alistFaceFactory(newAlist func() alistdriver.Driver, caps model.Capability) FaceFactory {
	return func(ctx context.Context, cfg model.AccountConfig) (driver.Driver, error) {
		ad := alistadapter.New(alistadapter.Options{
			Meta:     Descriptor().Meta,
			Caps:     caps,
			NewAlist: newAlist,
		})
		if err := ad.Init(ctx, cfg); err != nil {
			return nil, err // 握手失败（会话建立/登录失败）→ 上层落另一协议面
		}
		return ad, nil
	}
}

// ---- 生命周期 ----

// Meta 实现 driver.Driver（返回注册时的编译期元信息）。
func (d *DualDriver) Meta() driver.Meta {
	return Descriptor().Meta
}

// Init 实现 driver.Driver：双协议握手落定（Probing → PC_Ready / Web_Ready）。
//
// 握手顺序：先 189pc（优选增强模式）；失败（协议变更/风控拒绝/需客户端指纹）
// → 落 Web_Ready；两套皆败 → Unavailable 并返回 AUTH_EXPIRED（用户重新授权）。
func (d *DualDriver) Init(ctx context.Context, cfg model.AccountConfig) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfg = cfg
	d.accountID = cfg.AccountID
	d.familyGroup = cfg.Settings["familyGroup"]
	// protocol 锁定与上次协议由上层随账号行带进来（Settings 或 CapsOverride 之外的通道）；
	// 接入时统一重新握手（凭证刚落库，面是新鲜的）。

	// Cookie 串预校验（粘贴路径，AuthKindCookieString）：凭证明缺必需字段时
	// 直接给出可操作错误（AUTH_INVALID_GRANT + 缺哪个字段），而不是两个协议
	// 握手都失败后只剩一句笼统的「请重新授权」（P0 修复：用户"任何一个云盘都
	// 不通"的排查诉求——报错必须能指出 Cookie 不完整）。
	if cookieStr := cfg.Credentials["cookie"]; cookieStr != "" {
		if _, err := ValidateCookieString(cookieStr); err != nil {
			return err
		}
	}

	var ready ProtocolState
	var pcErr, webErr error
	// ① 189pc 握手。
	if d.opts.PCFactory != nil {
		pcDrv, perr := d.opts.PCFactory(ctx, cfg)
		if perr == nil {
			d.pc = &protocolFace{id: model.Proto189PC, drv: pcDrv, caps: capsPC()}
			ready = StatePCReady
		} else {
			// P0 四轮：握手错误必须透出（此前 perr 被丢弃，用户只见笼统"请重新授权"）。
			pcErr = perr
			slog.Default().Warn("protocol_handshake_failed", "face", "189pc", "err", perr.Error())
		}
	}
	// ② 189pc 失败 → 189 web 握手。
	if ready == "" && d.opts.WebFactory != nil {
		webDrv, werr := d.opts.WebFactory(ctx, cfg)
		if werr == nil {
			d.web = &protocolFace{id: model.Proto189, drv: webDrv, caps: capsWeb()}
			ready = StateWebReady
		} else {
			webErr = werr
			slog.Default().Warn("protocol_handshake_failed", "face", "189", "err", werr.Error())
		}
	}
	if ready == "" {
		d.sel.SetInitial(StateUnavailable)
		// 两个真实错误进 message（各截 240 字符）：189pc 失败多为"无账号密码"正常降级，
		// 关键信息在 web 面（cookie 登录失败原因已含 cookie 名字/最终 URL/状态码）。
		return model.E(model.CodeAuthExpired,
			"天翼云盘双协议握手均失败：189pc=%s；189=%s",
			briefHandshakeErr(pcErr), briefHandshakeErr(webErr))
	}
	oc := d.sel.SetInitial(ready)
	d.applySwitchLocked(context.Background(), oc)
	return nil
}

// Close 实现 driver.Driver（释放两个协议面）。
func (d *DualDriver) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var first error
	for _, f := range []*protocolFace{d.pc, d.web} {
		if f != nil && f.drv != nil {
			if err := f.drv.Close(); err != nil && first == nil {
				first = err
			}
		}
	}
	d.pc, d.web = nil, nil
	return first
}

// ---- 能力 ----

// Capability 实现 driver.Driver（返回当前生效协议面的能力声明；纯内存读）。
func (d *DualDriver) Capability() model.Capability {
	d.mu.RLock()
	defer d.mu.RUnlock()
	f := d.activeFaceLocked()
	if f == nil {
		return capsWeb() // Unavailable 态保守返回弱协议声明
	}
	return f.caps
}

// Probe 实现 driver.Driver（按空间探测；账号级探测走 ProbeCheapest）。
func (d *DualDriver) Probe(ctx context.Context, spaceID string) (model.Capability, error) {
	d.mu.RLock()
	f := d.activeFaceLocked()
	d.mu.RUnlock()
	if f == nil {
		return model.Capability{}, model.E(model.CodeAuthExpired, "天翼云盘不可用，请重新授权")
	}
	caps := f.caps
	if spaceID == SpaceIDFamily {
		caps = spaceCapsFold(caps, SpaceIDFamily)
	}
	return caps, nil
}

// ---- 多空间 ----

// Spaces 实现 driver.Driver（FR-1C：个人云 + 家庭云并列根）。
func (d *DualDriver) Spaces(ctx context.Context) ([]model.SpaceInfo, error) {
	d.mu.RLock()
	f := d.activeFaceLocked()
	group := d.familyGroup
	d.mu.RUnlock()
	return ResolveSpaces(ctx, f, group)
}

// ---- 账号 ----

// qrTransport 返回注入的扫码传输面；未注入时回退快照回放（真机 transport 遗留项）。
func (d *DualDriver) qrTransport() QRTransport {
	if tr := d.opts.QRTransport; tr != nil {
		return tr
	}
	return NewSnapshotQRTransport()
}

// PollAuth 实现 driver.AuthPoller：单次推进扫码状态机（HTTP 轮询模型）。
//
// 与 RunQRSession 的区别：这里每次调用只做一次 Poll，不阻塞、不自动刷新；
// 二维码过期由上层重建会话（避免 HTTP 请求里塞入 2s ticker）。
func (d *DualDriver) PollAuth(ctx context.Context, sessionID string) (driver.AuthSession, error) {
	d.authMu.Lock()
	tr := d.authFlows[sessionID]
	d.authMu.Unlock()
	if tr == nil {
		return driver.AuthSession{}, model.E(model.CodeCloudNotFound, "扫码会话不存在或已结束: %s", sessionID)
	}
	res, err := tr.Poll(ctx, sessionID)
	if err != nil {
		// P0：err 已是 AppError 时原样透传（code+message 不丢）；否则按 cause 码包装
		// 并携带底层文本。绝不再对 err.Error() 做 ExtractBizCode（必然解析失败 →
		// 空业务码 → NET_RESET → 用户只看到一条 "qr_poll: " 空消息）。
		return driver.AuthSession{}, NormalizeAuthError("qr_poll", err)
	}
	out := driver.AuthSession{SessionID: sessionID, Status: model.AuthPending}
	switch res.Status {
	case QRWaiting:
		out.Status = model.AuthPending
	case QRScanned:
		out.Status = model.AuthScanned
	case QRConfirmed:
		if verr := validateQRCookies(res.Cookies); verr != nil {
			return driver.AuthSession{}, verr
		}
		out.Status = model.AuthAuthorized
		out.Nickname = res.Nickname
		// 主凭证是 Cookie（Init 唯一消费的形态）；getSessionForPC 的 token
		// 作为附加凭证并入（不改 cookie 值），供未来 189pc token 面与诊断。
		out.Credentials = map[string]string{"cookie": SerializeCookieString(res.Cookies)}
		for k, v := range res.Tokens {
			if k != "" && v != "" && k != "cookie" {
				out.Credentials[k] = v
			}
		}
		// 凭证已交出，立即销毁会话句柄（Poll 不可重复消费同一确认态）。
		d.authMu.Lock()
		delete(d.authFlows, sessionID)
		d.authMu.Unlock()
	case QRExpired:
		out.Status = model.AuthExpired
		d.authMu.Lock()
		delete(d.authFlows, sessionID)
		d.authMu.Unlock()
	default:
		out.Status = model.AuthFailed
	}
	return out, nil
}

// 编译期断言：DualDriver 实现会话式授权的单步推进面。
var _ driver.AuthPoller = (*DualDriver)(nil)

// AuthFlow 实现 driver.Driver（扫码会话编排；凭证经上层 DPAPI 落库）。
func (d *DualDriver) AuthFlow(ctx context.Context, req driver.AuthRequest) (driver.AuthSession, error) {
	// 真机 transport 通过 Options.QRTransport 注入（遗留 UAT：真实扫码）；
	// 未注入时回退快照回放（waiting→scanned→confirmed，仅链路验证用）。
	tr := d.qrTransport()
	sess, err := tr.CreateSession(ctx)
	if err != nil {
		return driver.AuthSession{}, err
	}
	d.authMu.Lock()
	if d.authFlows == nil {
		d.authFlows = make(map[string]QRTransport, 4)
	}
	d.authFlows[sess.Token] = tr
	d.authMu.Unlock()
	return driver.AuthSession{
		SessionID:  sess.Token,
		QRImagePNG: sess.ImagePNG,
		QRContent:  sess.Content,
		ExpiresAt:  sess.ExpiresAt,
		Status:     model.AuthPending,
	}, nil
}

// Quota 实现 driver.Driver（FR-1E：分空间配额；家庭云允许 5% 误差由 UI 标注）。
func (d *DualDriver) Quota(ctx context.Context, spaceID string) (model.Quota, error) {
	return d.callQuota(ctx, spaceID)
}

// AuthProbe 实现 driver.Driver（探测动作 = List(personalRoot, Limit=1)，预算内完成）。
func (d *DualDriver) AuthProbe(ctx context.Context) (*model.AuthProbeResult, error) {
	d.mu.RLock()
	f := d.activeFaceLocked()
	d.mu.RUnlock()
	if f == nil {
		return &model.AuthProbeResult{Verdict: model.ProbeExpired,
			ErrorCode: string(model.CodeAuthExpired)}, nil
	}
	res, err := ProbeCheapest(ctx, f.drv, DefaultBudgetConfig())
	if err != nil && IsParseFailure(err) {
		// 探测发现协议解析失败同样计入降级状态机（风控预算不打折）。
		if oc := d.sel.RecordFailure(true); oc.Switched {
			d.applySwitch(ctx, oc)
		}
	}
	return res, err
}

// ---- 元数据 ----

// List 实现 driver.Reader 面（经降级记账；家庭云目录在只读空间，浏览放行）。
func (d *DualDriver) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	var res *model.ListResult
	err := d.call(ctx, func(f *protocolFace) error {
		r, e := f.drv.List(ctx, dir, page)
		if e == nil {
			res = r
		}
		return e
	})
	return res, err
}

// Stat 实现 driver.Driver。
func (d *DualDriver) Stat(ctx context.Context, p model.CloudPath) (*model.CloudEntry, error) {
	var res *model.CloudEntry
	err := d.call(ctx, func(f *protocolFace) error {
		r, e := f.drv.Stat(ctx, p)
		if e == nil {
			res = r
		}
		return e
	})
	return res, err
}

// Delta 实现 driver.Driver（两套协议均不支持 → ErrUnsupported，上层退化周期扫描）。
func (d *DualDriver) Delta(ctx context.Context, cursor model.DeltaCursor, budget model.DeltaBudget) (*model.DeltaResult, error) {
	return nil, model.ErrUnsupported
}

// ---- 写操作（家庭云本地拦截 = 验收⑤；10 类写操作清单见 space.go WriteOps）----

// Mkdir 实现 driver.Driver（写操作 ⑦）。
func (d *DualDriver) Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error) {
	if err := d.guardWritePath(dir); err != nil {
		return nil, err
	}
	var res *model.CloudEntry
	err := d.call(ctx, func(f *protocolFace) error {
		r, e := f.drv.Mkdir(ctx, dir, name)
		if e == nil {
			res = r
		}
		return e
	})
	return res, err
}

// Move 实现 driver.Driver（写操作 ⑧；源或目标任一在家庭云即拦截）。
func (d *DualDriver) Move(ctx context.Context, from, to model.CloudPath) error {
	if err := d.guardWritePath(from, to); err != nil {
		return err
	}
	return d.call(ctx, func(f *protocolFace) error { return f.drv.Move(ctx, from, to) })
}

// Copy 实现 driver.Driver（写操作 ⑨）。
func (d *DualDriver) Copy(ctx context.Context, from, to model.CloudPath) error {
	if err := d.guardWritePath(from, to); err != nil {
		return err
	}
	return d.call(ctx, func(f *protocolFace) error { return f.drv.Copy(ctx, from, to) })
}

// Delete 实现 driver.Driver（写操作 ⑩）。
func (d *DualDriver) Delete(ctx context.Context, p model.CloudPath, opts driver.DeleteOptions) error {
	if err := d.guardWritePath(p); err != nil {
		return err
	}
	return d.call(ctx, func(f *protocolFace) error { return f.drv.Delete(ctx, p, opts) })
}

// ---- 传输 ----

// Download 实现 driver.Driver（家庭云可下载；浏览器只读）。
func (d *DualDriver) Download(ctx context.Context, p model.CloudPath, w io.Writer, opts driver.DownloadOptions) error {
	return d.call(ctx, func(f *protocolFace) error { return f.drv.Download(ctx, p, w, opts) })
}

// rangeDownloader 是支持区间下载的底层驱动接口断言（189pc 实现之）。
type rangeDownloader interface {
	DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (int, error)
}

// DownloadRange 实现 driver.Driver（189pc 支持 Range；189 web 不支持 → ErrUnsupported，
// 上层走 §6.7 整文件水合）。
func (d *DualDriver) DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (int, error) {
	var n int
	err := d.call(ctx, func(f *protocolFace) error {
		rd, can := f.drv.(rangeDownloader)
		if !can {
			return model.ErrUnsupported
		}
		v, e := rd.DownloadRange(ctx, p, offset, length, dst)
		if e == nil {
			n = v
		}
		return e
	})
	return n, err
}

// Upload 实现 driver.Driver（写操作 ①）。
func (d *DualDriver) Upload(ctx context.Context, sess driver.UploadSession, r io.ReaderAt) (*model.CloudEntry, error) {
	if err := d.guardWritePath(sess.Path); err != nil {
		return nil, err
	}
	var res *model.CloudEntry
	err := d.call(ctx, func(f *protocolFace) error {
		x, e := f.drv.Upload(ctx, sess, r)
		if e == nil {
			res = x
		}
		return e
	})
	return res, err
}

// ---- 上传会话（分片；仅 189pc 支持，降级态 Capability 已关闭）----

// CreateUploadSession 实现 driver.Driver（写操作 ②）。
func (d *DualDriver) CreateUploadSession(ctx context.Context, p model.CloudPath, size int64, plan model.Plan) (model.UploadSessionData, error) {
	if err := d.guardWritePath(p); err != nil {
		return model.UploadSessionData{}, err
	}
	var res model.UploadSessionData
	err := d.call(ctx, func(f *protocolFace) error {
		x, e := f.drv.CreateUploadSession(ctx, p, size, plan)
		if e == nil {
			res = x
		}
		return e
	})
	return res, err
}

// ResumeUploadSession 实现 driver.Driver（写操作 ③）。
func (d *DualDriver) ResumeUploadSession(ctx context.Context, data model.UploadSessionData, p model.CloudPath, size int64) (bool, error) {
	if err := d.guardWritePath(p); err != nil {
		return false, err
	}
	var ok bool
	err := d.call(ctx, func(f *protocolFace) error {
		v, e := f.drv.ResumeUploadSession(ctx, data, p, size)
		if e == nil {
			ok = v
		}
		return e
	})
	return ok, err
}

// CompleteUpload 实现 driver.Driver（写操作 ⑤）。
func (d *DualDriver) CompleteUpload(ctx context.Context, data model.UploadSessionData) (*model.CloudEntry, error) {
	if err := d.guardWritePath(model.CloudPath{Drive: DriveID, RelPath: data.CloudPath}); err != nil {
		return nil, err
	}
	var res *model.CloudEntry
	err := d.call(ctx, func(f *protocolFace) error {
		x, e := f.drv.CompleteUpload(ctx, data)
		if e == nil {
			res = x
		}
		return e
	})
	return res, err
}

// AbortUpload 实现 driver.Driver（写操作 ⑥）。
func (d *DualDriver) AbortUpload(ctx context.Context, data model.UploadSessionData) error {
	if err := d.guardWritePath(model.CloudPath{Drive: DriveID, RelPath: data.CloudPath}); err != nil {
		return err
	}
	return d.call(ctx, func(f *protocolFace) error { return f.drv.AbortUpload(ctx, data) })
}

// PutPart 实现 PutParter（写操作 ④；会话数据的 CloudPath 定位空间）。
func (d *DualDriver) PutPart(ctx context.Context, data model.UploadSessionData, partNo int32, offset int64, payload []byte) (string, error) {
	if err := d.guardWritePath(model.CloudPath{Drive: DriveID, RelPath: data.CloudPath}); err != nil {
		return "", err
	}
	var etag string
	err := d.call(ctx, func(f *protocolFace) error {
		pp, ok := f.drv.(driver.PutParter)
		if !ok {
			return model.ErrUnsupported
		}
		v, e := pp.PutPart(ctx, data, partNo, offset, payload)
		if e == nil {
			etag = v
		}
		return e
	})
	return etag, err
}

// TryRapidUpload 实现 RapidUploader（秒传；家庭云只读 → 拦截）。
func (d *DualDriver) TryRapidUpload(ctx context.Context, p model.CloudPath, size int64, hashes model.HashSet) (bool, *model.CloudEntry, error) {
	if err := d.guardWritePath(p); err != nil {
		return false, nil, err
	}
	var (
		ok  bool
		res *model.CloudEntry
	)
	err := d.call(ctx, func(f *protocolFace) error {
		ru, ok2 := f.drv.(driver.RapidUploader)
		if !ok2 {
			return model.ErrUnsupported
		}
		v, entry, e := ru.TryRapidUpload(ctx, p, size, hashes)
		if e == nil {
			ok = v
			res = entry
		}
		return e
	})
	return ok, res, err
}

// ---- ProtocolSwitcher ----

// CurrentProtocol 实现 driver.ProtocolSwitcher（仅驱动宿主与账号页可读）。
func (d *DualDriver) CurrentProtocol() model.ProtocolID {
	return d.sel.Active()
}

// TryUpgradeProtocol 实现 driver.ProtocolSwitcher（用户点「重试增强模式」，manual 语义）。
func (d *DualDriver) TryUpgradeProtocol(ctx context.Context) (bool, error) {
	return d.tryUpgrade(ctx, true)
}

// TryUpgradeSilent 是 24h 静默重试入口（调度器在 UpgradeDue 到点时调用；
// 与手动重试共享轻量握手，但走状态机的节流逻辑）。
func (d *DualDriver) TryUpgradeSilent(ctx context.Context) (bool, error) {
	return d.tryUpgrade(ctx, false)
}

func (d *DualDriver) tryUpgrade(ctx context.Context, manual bool) (bool, error) {
	d.mu.Lock()
	pc := d.ensureFaceLocked(ctx, model.Proto189PC)
	pcOK := false
	if pc != nil {
		_, perr := ProbeCheapest(ctx, pc.drv, DefaultBudgetConfig())
		pcOK = perr == nil
	}
	oc := d.sel.TryUpgrade(pcOK, manual)
	d.mu.Unlock()
	if oc.Switched {
		d.applySwitch(ctx, oc)
	}
	return oc.Switched, nil
}

// LockProtocol 实现 driver.ProtocolSwitcher（用户锁定后不自动切换）。
func (d *DualDriver) LockProtocol(lock bool) {
	oc := d.sel.LockProtocol(lock)
	if oc.Reason == model.ReasonUserLocked {
		d.applySwitch(context.Background(), oc)
	}
}

// ---- 内部：降级记账与切换执行 ----

// call 是元数据/写操作的统一记账出口：执行 → 成功清计数 → 解析失败累计降级 →
// 迁移后在新区重试一次（用户只看到一次提示，验收③）。
func (d *DualDriver) call(ctx context.Context, run func(f *protocolFace) error) error {
	f := d.activeFace()
	if f == nil {
		return model.E(model.CodeAuthExpired, "天翼云盘不可用，请重新授权")
	}
	err := run(f)
	if err == nil {
		d.sel.RecordSuccess()
		return nil
	}
	if !IsParseFailure(err) {
		return err // 业务/网络错误：不进降级计数，原样上抛（分类在 errmap/T-39）
	}
	// 解析失败 → 状态机记账；第 3 次（或失败率超阈）触发迁移。
	if oc := d.sel.RecordFailure(true); oc.Switched {
		d.applySwitch(ctx, oc)
		// 迁移后在新区重试一次：单次调用即完成「降级 + 自愈」。
		// 目标面可能尚未构造过（Init 只握手了生效面）→ ensureFace 惰性握手。
		if nf := d.ensureFace(ctx, oc.To); nf != nil {
			if retryErr := run(nf); retryErr == nil {
				d.sel.RecordSuccess()
				return nil
			} else {
				return retryErr
			}
		}
	}
	return err
}

// ensureFace 确保某协议面已构造（降级/恢复路径的惰性握手）。
//
// Init 只与「当时生效」的面握手；降级（PC→Web）或恢复（Web→PC）发生时
// 目标面往往还不存在 —— 本方法按需构造并缓存。构造失败返回 nil（调用方
// 保守留在原面），下次调用重试。
func (d *DualDriver) ensureFace(ctx context.Context, id model.ProtocolID) *protocolFace {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ensureFaceLocked(ctx, id)
}

func (d *DualDriver) ensureFaceLocked(ctx context.Context, id model.ProtocolID) *protocolFace {
	switch id {
	case model.Proto189PC:
		if d.pc != nil {
			return d.pc
		}
		if d.opts.PCFactory == nil {
			return nil
		}
		drv, err := d.opts.PCFactory(ctx, d.cfg)
		if err != nil {
			return nil // 握手失败：保持 nil，下次重试
		}
		d.pc = &protocolFace{id: model.Proto189PC, drv: drv, caps: capsPC()}
		return d.pc
	case model.Proto189:
		if d.web != nil {
			return d.web
		}
		if d.opts.WebFactory == nil {
			return nil
		}
		drv, err := d.opts.WebFactory(ctx, d.cfg)
		if err != nil {
			return nil
		}
		d.web = &protocolFace{id: model.Proto189, drv: drv, caps: capsWeb()}
		return d.web
	}
	return nil
}

// callQuota 是 Quota 的专用出口（带空间折叠）。
func (d *DualDriver) callQuota(ctx context.Context, spaceID string) (model.Quota, error) {
	d.mu.RLock()
	f := d.activeFaceLocked()
	d.mu.RUnlock()
	if f == nil {
		return model.UnknownQuota(), model.E(model.CodeAuthExpired, "天翼云盘不可用，请重新授权")
	}
	var q model.Quota
	err := d.call(ctx, func(face *protocolFace) error {
		// 配额查询：优先底层 Quota；空间 ID 透传（协议面自己决定怎么问云端）。
		v, e := face.drv.Quota(ctx, spaceID)
		if e == nil {
			q = v
		}
		return e
	})
	return q, err
}

// activeFace / activeFaceLocked 返回当前生效面。
func (d *DualDriver) activeFace() *protocolFace {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.activeFaceLocked()
}

func (d *DualDriver) activeFaceLocked() *protocolFace {
	if d.sel.Active() == model.Proto189PC && d.pc != nil {
		return d.pc
	}
	if d.web != nil {
		return d.web
	}
	if d.pc != nil {
		return d.pc
	}
	return nil
}

// guardWritePath 是写操作的本地拦截入口（验收⑤：云端请求数 = 0）。
// 任意一个目标路径落在家庭云（或路径段不可识别但账号声明只读）即返回
// PERM_READONLY，**不触碰底层 face**。
func (d *DualDriver) guardWritePath(paths ...model.CloudPath) error {
	sid, err := SpaceForWrite(paths...)
	if err != nil {
		return err
	}
	readonly := false
	if sid == SpaceIDFamily {
		readonly = true // P0 裁决：家庭云恒只读（§5.3.4（5））
	}
	return GuardWrite(sid, readonly)
}

// applySwitch 执行一次协议迁移的副作用（审计 + 账号协议列 + 一次性通知）。
func (d *DualDriver) applySwitch(ctx context.Context, oc SelectorOutcome) {
	d.mu.RLock()
	accountID := d.accountID
	notified := d.sel.DegradeNotified()
	d.mu.RUnlock()
	d.applySwitchLockedWith(ctx, accountID, oc, notified)
}

// applySwitchLocked 在 Init（已持写锁）路径下执行迁移副作用。
func (d *DualDriver) applySwitchLocked(ctx context.Context, oc SelectorOutcome) {
	d.applySwitchLockedWith(ctx, d.accountID, oc, d.sel.DegradeNotified())
}

func (d *DualDriver) applySwitchLockedWith(ctx context.Context, accountID string, oc SelectorOutcome, alreadyNotified bool) {
	if !oc.Switched && oc.Reason == "" {
		return
	}
	// ① 审计行（protocol_events；账号 ID 在迁移中不变——验收④ 的落库证据）。
	if d.opts.EmitEvent != nil && accountID != "" {
		ev := model.NewProtocolEvent(accountID, oc.From, oc.To, oc.Reason, oc.Auto, d.opts.Now())
		_ = d.opts.EmitEvent(ctx, ev) // 审计失败不阻断切换（可用性优先）
	}
	// ② 一次性通知：降级提示恰一次（接入落定 init 不通知；恢复增强模式通知）。
	isUpgrade := oc.Reason == model.ReasonUpgradeRetryOK || oc.Reason == model.ReasonManualUpgrade
	if d.opts.Notify != nil && oc.Switched && oc.To == model.Proto189 && !alreadyNotified {
		d.sel.MarkDegradeNotified()
		d.opts.Notify("credential_protocol_degraded",
			"已降级为网页协议",
			fmt.Sprintf("天翼云盘已自动切换到网页协议（原因：%s）", reasonText(oc.Reason)))
	}
	if d.opts.Notify != nil && isUpgrade && oc.Switched && oc.To == model.Proto189PC {
		d.opts.Notify("credential_protocol_upgraded", "已恢复增强模式",
			"天翼云盘已恢复到增强协议（189pc）")
	}
}

// reasonText 把原因码翻成用户可读短语（通知正文用）。
func reasonText(r model.ProtocolEventReason) string {
	switch r {
	case model.ReasonParseFailLimit:
		return "接口连续解析失败"
	case model.ReasonFailureRateHour:
		return "1 小时失败率过高"
	case model.ReasonUserLocked:
		return "手动指定"
	case model.ReasonUpgradeRetryOK:
		return "定时重试成功"
	case model.ReasonManualUpgrade:
		return "手动重试成功"
	default:
		return string(r)
	}
}

// 编译期断言：门面满足统一抽象与协议切换面。
var (
	_ driver.Driver           = (*DualDriver)(nil)
	_ driver.ProtocolSwitcher = (*DualDriver)(nil)
	_ driver.PutParter        = (*DualDriver)(nil)
	_ driver.RapidUploader    = (*DualDriver)(nil)
)

// briefHandshakeErr 把握手错误折叠为可进 message 的简短摘要（各限 240 字符）。
// nil（面无错误或工厂未装配）单独标注，避免"两个错误都没了"的重演。
func briefHandshakeErr(err error) string {
	if err == nil {
		return "未装配/未执行"
	}
	const limit = 240
	msg := err.Error()
	if len(msg) > limit {
		return msg[:limit] + "…"
	}
	return msg
}
