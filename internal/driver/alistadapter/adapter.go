// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载 Adapter：alist driver → driver.Driver v2 的逐方法转译。
//
// 生命周期与 webdav.Driver 同构（Init 绑定配置 + 轻量探活 / Close 释放），
// 差异在于底层调用形态：
//   - 元数据：drv.List / drv.Link（无分页，一次性返回 —— 差异 1，游标恒空）；
//   - 下载：openLink 三形态分派（差异 2）；
//   - 上传：单流 Put（差异 3，SupportsMultipart=false → 无分片会话）；
//   - 写操作：可选接口 type-assert，未实现 → ErrUnsupported。
//
// 错误：所有底层错误统一走 errmap.mapError 映射为 *model.AppError。
package alistadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/httpclient"
	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	alisterrs "github.com/cloudsync/drive/third_party/alist/core/errs"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	"github.com/cloudsync/drive/third_party/alist/drivers/base"
)

// probeTTL 是能力探测结果的内存缓存时长（上层另有 24h 落盘缓存）。
const probeTTL = 24 * time.Hour

// Options 是 Adapter 的构造参数（由派生驱动的注册工厂提供）。
type Options struct {
	// Meta 是编译期元信息。
	Meta driver.Meta
	// Caps 是编译期默认能力声明（通常由 DefaultCapability(meta) 生成）。
	Caps model.Capability
	// NewAlist 创建底层 alist 驱动实例（每次 Init 一个新实例）。
	NewAlist func() alistdriver.Driver
	// TempDir 可覆盖 alist 临时目录；空则用 DefaultTempDir()。
	TempDir string
	// TLSInsecure 控制 alist 全局 resty 客户端的 TLS 校验（默认 false）。
	TLSInsecure bool
	// SettingItems 注入 op 内存设置项（Freeze 时一次性生效）。
	SettingItems []alistmodel.SettingItem
}

// Adapter 是 alist 派生驱动的适配器（一个账号一个实例，stateful）。
type Adapter struct {
	mu   sync.RWMutex
	opts Options
	cfg  model.AccountConfig
	drv  alistdriver.Driver
	hc   *httpclient.Client
	caps model.Capability
	// probedAt 是上次探测时间（零值表示未探测）。
	probedAt time.Time
	// now 可注入的时钟（测试用）。
	now func() time.Time
	// closed 标记是否已关闭。
	closed bool
	// idByPath 是「相对路径 → 驱动侧真实 ID」缓存（P0 九轮；ID 型驱动必需，
	// 路径型驱动（rootID 为空）不参与）。重新 Init 时整体清空。
	idByPath map[string]string
	// rootID 是驱动声明的根目录 ID（alist Config().DefaultRoot；路径型驱动为空）。
	rootID string
}

// baseClientOnce 保证 vendored base 全局客户端只初始化一次。
var baseClientOnce sync.Once

// New 创建未初始化的适配器。
func New(opts Options) *Adapter {
	return &Adapter{opts: opts, now: time.Now}
}

// Meta 实现 driver.Driver。
func (a *Adapter) Meta() driver.Meta { return a.opts.Meta }

// alistDriverName 返回底层驱动的 alist 侧名称（BuildStorage 的 Driver 字段）。
func (a *Adapter) alistDriverName() string {
	if a.opts.NewAlist == nil {
		return a.opts.Meta.ID
	}
	d := a.opts.NewAlist()
	if d == nil {
		return a.opts.Meta.ID
	}
	name := d.Config().Name
	if name == "" {
		name = a.opts.Meta.ID
	}
	return name
}

// Init 实现 driver.Driver：Freeze conf → 内存合成 Storage → 驱动 Init。
//
// drv.Init 内部会做登录/会话建立（轻量请求），失败即账号不可用。
func (a *Adapter) Init(ctx context.Context, cfg model.AccountConfig) error {
	FreezeConf(a.opts.TempDir, a.opts.TLSInsecure)
	// [P0 十轮] 初始化 vendored base 的全局 HTTP 客户端（HttpClient/RestyClient/
	// NoRedirectClient）。上游由 alist 主程序启动时调 base.InitClient；本产品
	// 必须在此补上——否则 189pc 的 put()（上传直传通道）拿到 nil *http.Client
	// 直接 panic（实测：上传 readme.txt 崩溃）。conf 已 Freeze，可安全初始化。
	baseClientOnce.Do(func() { base.InitClient() })
	if len(a.opts.SettingItems) > 0 {
		InjectSettingItems(a.opts.SettingItems)
	}
	d := a.opts.NewAlist()
	if d == nil {
		return model.E(model.CodeSysInternal, "驱动 %s 的 alist 工厂返回 nil", a.opts.Meta.ID)
	}
	// 能力声明：上层快照优先（学过的降级不重探）。
	caps := a.opts.Caps
	if cfg.CapsOverride != nil {
		caps = cfg.CapsOverride.Normalize()
	}
	st, err := BuildStorage(a.alistDriverName(),
		fmt.Sprintf("/%s/%s", cfg.DriveID, cfg.AccountID), cfg.AccountID, d.GetAddition(), cfg)
	if err != nil {
		return err
	}
	d.SetStorage(st)
	// [P0 修复，2026-11-18 七轮] Storage.Addition 是 JSON 字符串（alist 的存储
	// 持久化形态），SetStorage 只赋 Storage 本体，**不会**把 Addition 反序列化
	// 回驱动实例的 Addition 字段——不回填则驱动拿到零值（session_key/cookie/
	// username 全空），表现为"用户名或密码为空"/"未取得登录 Cookie"。
	// 装配顺序必须是：SetStorage → 回填 Addition → Init。
	if st.Addition != "" {
		if err := json.Unmarshal([]byte(st.Addition), d.GetAddition()); err != nil {
			return model.E(model.CodeSysInternal,
				"回填驱动 %s 的 Addition 失败: %v", cfg.DriveID, err)
		}
	}
	if err := d.Init(ctx); err != nil {
		return mapError("Init", err)
	}
	// [P0 九轮] 初始化路径→ID 缓存：根 ID 取自驱动声明的 DefaultRoot
	// （189pc = "-11"）。路径型驱动为空 → resolveObjID 直接回退"ID=路径"。
	rootID := strings.TrimSpace(d.Config().DefaultRoot)
	idByPath := map[string]string{}
	if rootID != "" {
		idByPath["/"] = rootID
	}
	hc, err := httpclient.New(httpclient.Config{
		Mode:            cfg.ProxyMode,
		ProxyURL:        cfg.ProxyURL,
		Timeout:         driver.DefaultTimeout,
		CertFingerprint: cfg.CertFingerprint,
	})
	if err != nil {
		_ = d.Drop(ctx)
		return err
	}
	a.mu.Lock()
	a.cfg = cfg
	a.drv = d
	a.hc = hc
	a.caps = caps
	a.closed = false
	// 重新 Init = 新会话：旧 ID 一律作废（绝不跨会话复用）。
	a.idByPath = idByPath
	a.rootID = rootID
	a.mu.Unlock()
	// 旧实例不在此处 Drop：上层 Close 负责释放，避免重入竞态。
	return nil
}

// Close 实现 driver.Driver。
func (a *Adapter) Close() error {
	a.mu.Lock()
	d := a.drv
	hc := a.hc
	a.drv = nil
	a.hc = nil
	a.closed = true
	a.mu.Unlock()
	var err error
	if d != nil {
		err = mapError("Drop", d.Drop(context.Background()))
	}
	if hc != nil {
		hc.Close()
	}
	return err
}

// snapshot 在读锁下取 (drv, hc)；未 Init 时返回 (nil, nil, CLOUD 前置错误)。
func (a *Adapter) snapshot() (alistdriver.Driver, *httpclient.Client, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed || a.drv == nil {
		return nil, nil, model.E(model.CodeSysInvalidState, "驱动尚未 Init")
	}
	return a.drv, a.hc, nil
}

// Capability 实现 driver.Driver（纯内存读）。
func (a *Adapter) Capability() model.Capability {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.caps
}

// Probe 实现 driver.Driver：接口断言校正写能力 + 一次 root List 探活。
func (a *Adapter) Probe(ctx context.Context, spaceID string) (model.Capability, error) {
	d, _, err := a.snapshot()
	if err != nil {
		return model.Capability{}, err
	}
	a.mu.RLock()
	cached := a.caps
	probedAt := a.probedAt
	a.mu.RUnlock()
	if !probedAt.IsZero() && a.now().Sub(probedAt) < probeTTL {
		return cached, nil
	}
	// 探活：List 根目录（任何可列驱动的最便宜请求）。
	rootObj, rerr := a.makeDirObj(ctx, "")
	if rerr != nil {
		return model.Capability{}, rerr
	}
	if _, err := d.List(ctx, rootObj, alistmodel.ListArgs{}); err != nil {
		return model.Capability{}, mapError("Probe", err)
	}
	caps := probeCapability(cached, d)
	a.mu.Lock()
	a.caps = caps
	a.probedAt = a.now()
	a.mu.Unlock()
	return caps, nil
}

// Spaces 实现 driver.Driver：单空间驱动返回一个根。
func (a *Adapter) Spaces(ctx context.Context) ([]model.SpaceInfo, error) {
	spec := model.SpaceSpec{ID: "root", Kind: model.SpacePersonal, DisplayName: "根目录", PathSegment: "根目录", QuotaScoped: true}
	return []model.SpaceInfo{{
		SpaceSpec: spec,
		State:     model.SpaceStateOK,
		Quota:     model.UnknownQuota(),
	}}, nil
}

// AuthFlow 实现 driver.Driver：把凭据表单原样搬进授权会话（不验网，验证在 Init）。
func (a *Adapter) AuthFlow(ctx context.Context, req driver.AuthRequest) (driver.AuthSession, error) {
	allowed := false
	for _, k := range a.opts.Meta.AuthKinds {
		if k == req.Kind {
			allowed = true
			break
		}
	}
	if !allowed {
		return driver.AuthSession{}, model.E(model.CodeDriverUnsupported,
			"驱动 %s 不支持授权方式 %s", a.opts.Meta.ID, req.Kind)
	}
	return driver.AuthSession{
		SessionID:   a.opts.Meta.ID + "-" + string(req.Kind),
		ExpiresAt:   a.now().Add(5 * time.Minute),
		Status:      model.AuthAuthorized,
		Credentials: req.Extra,
		Settings:    req.Extra,
		Nickname:    a.opts.Meta.Name,
	}, nil
}

// Quota 实现 driver.Driver：最小闭包无配额接口。
func (a *Adapter) Quota(ctx context.Context, spaceID string) (model.Quota, error) {
	return model.Quota{}, model.ErrUnsupported
}

// AuthProbe 实现 driver.Driver：一次 root List 判定凭据存活。
func (a *Adapter) AuthProbe(ctx context.Context) (*model.AuthProbeResult, error) {
	d, _, err := a.snapshot()
	if err != nil {
		return nil, err
	}
	start := a.now()
	rootObj, rerr := a.makeDirObj(ctx, "")
	if rerr != nil {
		return nil, rerr
	}
	_, lerr := d.List(ctx, rootObj, alistmodel.ListArgs{})
	latency := int(a.now().Sub(start).Milliseconds())
	res := &model.AuthProbeResult{HTTPStatus: 200, LatencyMs: latency}
	if lerr == nil {
		res.Verdict = model.ProbeOK
		return res, nil
	}
	ae, ok := model.AsAppError(mapError("AuthProbe", lerr))
	if !ok || ae == nil {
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
	case model.CodeLimitRate429, model.CodeLimitTempBlocked, model.CodeLimitQuotaDay:
		res.Verdict = model.ProbeTempBlocked
	default:
		res.Verdict = model.ProbeNetError
	}
	return res, nil
}

// List 实现 driver.Driver：一次性返回全目录（差异 1，无分页语义）。
func (a *Adapter) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	d, _, err := a.snapshot()
	if err != nil {
		return nil, err
	}
	// alist 无分页：非空游标一律视为"已取完"（上层不会因此丢失数据 ——
	// 首页已包含全部条目）。
	if page.Cursor != "" {
		return &model.ListResult{Entries: []model.CloudEntry{}, Total: 0, HasMore: false}, nil
	}
	rel := dir.CloudString()
	dirObject, rerr := a.makeDirObj(ctx, rel)
	if rerr != nil {
		return nil, rerr
	}
	objs, lerr := d.List(ctx, dirObject, alistmodel.ListArgs{})
	if lerr != nil {
		return nil, mapError("List", lerr)
	}
	// 缓存子项 (路径 → 驱动 ID)：后续 List/Stat/Move/Delete 直接命中。
	a.cacheChildren(rel, objs)
	entries := make([]model.CloudEntry, 0, len(objs))
	for _, o := range objs {
		if o == nil {
			continue
		}
		entries = append(entries, objToEntry(o))
	}
	return &model.ListResult{
		Entries: entries,
		Total:   int64(len(entries)),
		HasMore: false,
	}, nil
}

// Stat 实现 driver.Driver：优先 Getter，缺失时列父目录匹配名字。
func (a *Adapter) Stat(ctx context.Context, p model.CloudPath) (*model.CloudEntry, error) {
	d, _, err := a.snapshot()
	if err != nil {
		return nil, err
	}
	rel := p.CloudString()
	if rel == "" {
		// 账号根：合成目录条目（不产生网络请求）。
		return &model.CloudEntry{Name: "", IsDir: true, Size: 0, SizeKnown: true}, nil
	}
	if g, ok := d.(alistdriver.Getter); ok {
		o, gerr := g.Get(ctx, rel)
		if gerr != nil {
			if alisterrs.IsObjectNotFound(gerr) {
				return nil, model.E(model.CodeCloudNotFound, "Stat: %v", gerr)
			}
			return nil, mapError("Stat", gerr)
		}
		e := objToEntry(o)
		return &e, nil
	}
	// 退化路径：列父目录按名匹配（父目录本身可能很大，但这是协议能力所限）。
	parent := p.Parent()
	name := p.Base()
	res, lerr := a.List(ctx, parent, model.Page{})
	if lerr != nil {
		return nil, lerr
	}
	for i := range res.Entries {
		if res.Entries[i].Name == name {
			e := res.Entries[i]
			return &e, nil
		}
	}
	return nil, model.E(model.CodeCloudNotFound, "Stat: 父目录中未找到 %q", name)
}

// Delta 实现 driver.Driver：不支持，上层退化为 SnapshotDelta。
func (a *Adapter) Delta(ctx context.Context, cursor model.DeltaCursor, budget model.DeltaBudget) (*model.DeltaResult, error) {
	return nil, model.ErrUnsupported
}

// Mkdir 实现 driver.Driver。
func (a *Adapter) Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error) {
	d, _, err := a.snapshot()
	if err != nil {
		return nil, err
	}
	if a.cfg.Readonly {
		return nil, model.E(model.CodePermReadonly, "账号为只读")
	}
	parent, rerr := a.makeDirObj(ctx, dir.CloudString())
	if rerr != nil {
		return nil, rerr
	}
	switch impl := d.(type) {
	case alistdriver.MkdirResult:
		o, merr := impl.MakeDir(ctx, parent, name)
		if merr != nil {
			return nil, mapError("Mkdir", merr)
		}
		e := objToEntry(o)
		if e.Name == "" {
			e.Name = name
			e.IsDir = true
		}
		return &e, nil
	case alistdriver.Mkdir:
		if merr := impl.MakeDir(ctx, parent, name); merr != nil {
			return nil, mapError("Mkdir", merr)
		}
		return &model.CloudEntry{Name: name, IsDir: true, Size: 0, SizeKnown: true, CreatedAt: msOrZero(a.now()), Mtime: msOrZero(a.now())}, nil
	default:
		return nil, model.ErrUnsupported
	}
}

// Move 实现 driver.Driver：同目录 → Rename，跨目录 → Move。
func (a *Adapter) Move(ctx context.Context, from, to model.CloudPath) error {
	d, _, err := a.snapshot()
	if err != nil {
		return err
	}
	if a.cfg.Readonly {
		return model.E(model.CodePermReadonly, "账号为只读")
	}
	srcRel := from.CloudString()
	dstRel := to.CloudString()
	if srcRel == dstRel {
		return nil // 自移动视为成功（幂等）
	}
	srcObj, rerr := a.makeObj(ctx, srcRel)
	if rerr != nil {
		return rerr
	}
	sameDir := from.Parent().CloudString() == to.Parent().CloudString()
	if sameDir {
		switch impl := d.(type) {
		case alistdriver.RenameResult:
			o, rerr := impl.Rename(ctx, srcObj, to.Base())
			if rerr != nil {
				return mapError("Rename", rerr)
			}
			_ = o
			a.renameCacheEntry(srcRel, to)
			return nil
		case alistdriver.Rename:
			if rerr := impl.Rename(ctx, srcObj, to.Base()); rerr != nil {
				return mapError("Rename", rerr)
			}
			a.renameCacheEntry(srcRel, to)
			return nil
		default:
			return model.ErrUnsupported
		}
	}
	// 跨目录：alist Move 保留原名，目标名不同需先 Move 再 Rename。
	dstDir, derr := a.makeDirObj(ctx, to.Parent().CloudString())
	if derr != nil {
		return derr
	}
	switch impl := d.(type) {
	case alistdriver.MoveResult:
		o, merr := impl.Move(ctx, srcObj, dstDir)
		if merr != nil {
			return mapError("Move", merr)
		}
		_ = o
	case alistdriver.Move:
		if merr := impl.Move(ctx, srcObj, dstDir); merr != nil {
			return mapError("Move", merr)
		}
	default:
		return model.ErrUnsupported
	}
	a.renameCacheEntry(srcRel, to)
	if from.Base() != to.Base() {
		return a.Move(ctx, to.Parent().Join(from.Base()), to)
	}
	return nil
}

// Copy 实现 driver.Driver。
func (a *Adapter) Copy(ctx context.Context, from, to model.CloudPath) error {
	d, _, err := a.snapshot()
	if err != nil {
		return err
	}
	if a.cfg.Readonly {
		return model.E(model.CodePermReadonly, "账号为只读")
	}
	dstDir, derr := a.makeDirObj(ctx, to.Parent().CloudString())
	if derr != nil {
		return derr
	}
	srcObj, rerr := a.makeObj(ctx, from.CloudString())
	if rerr != nil {
		return rerr
	}
	switch impl := d.(type) {
	case alistdriver.CopyResult:
		_, cerr := impl.Copy(ctx, srcObj, dstDir)
		if cerr != nil {
			return mapError("Copy", cerr)
		}
		return nil
	case alistdriver.Copy:
		if cerr := impl.Copy(ctx, srcObj, dstDir); cerr != nil {
			return mapError("Copy", cerr)
		}
		return nil
	default:
		return model.ErrUnsupported
	}
}

// Delete 实现 driver.Driver（Trash 选项不支持，直接物理删除）。
func (a *Adapter) Delete(ctx context.Context, p model.CloudPath, opts driver.DeleteOptions) error {
	d, _, err := a.snapshot()
	if err != nil {
		return err
	}
	if a.cfg.Readonly {
		return model.E(model.CodePermReadonly, "账号为只读")
	}
	if rel := p.CloudString(); rel == "" {
		return model.E(model.CodeParamInvalid, "不得删除账号根目录")
	}
	rel := p.CloudString()
	r, ok := d.(alistdriver.Remove)
	if !ok {
		return model.ErrUnsupported
	}
	obj, derr := a.makeObj(ctx, rel)
	if derr != nil {
		return derr
	}
	if rerr := r.Remove(ctx, obj); rerr != nil {
		return mapError("Delete", rerr)
	}
	a.forgetCacheEntry(rel)
	return nil
}

// Upload 实现 driver.Driver：单流 Put（差异 3）。
func (a *Adapter) Upload(ctx context.Context, sess driver.UploadSession, r io.ReaderAt) (*model.CloudEntry, error) {
	d, _, err := a.snapshot()
	if err != nil {
		return nil, err
	}
	if a.cfg.Readonly {
		return nil, model.E(model.CodePermReadonly, "账号为只读")
	}
	name := sess.Path.Base()
	if name == "" {
		return nil, model.E(model.CodeParamInvalid, "上传目标不得为目录根")
	}
	fs := buildFileStream(ctx, name, sess.Size, r, a.now())
	// 2026-12-10：驱动可能把整文件缓存到临时文件（old / rapid 上传路径就是这么
	// 做的，0 字节文件现在也走这里）。alist 的 FileStream 只有在 Close 时才删除
	// 自己的 tmpFile —— 不关就等于每次上传都在 TempDir 留一个孤儿文件
	// （实测 0 字节用例的 TempDir 清理直接失败）。
	defer func() { _ = fs.Close() }()
	var progress alistdriver.UpdateProgress
	if sess.Progress != nil {
		pfn := progressFn(sess.Size, sess.Progress)
		progress = alistdriver.UpdateProgress(pfn)
	}
	dstDir, derr := a.makeDirObj(ctx, sess.Path.Parent().CloudString())
	if derr != nil {
		return nil, derr
	}
	switch impl := d.(type) {
	case alistdriver.PutResult:
		o, perr := impl.Put(ctx, dstDir, fs, progress)
		if perr != nil {
			return nil, mapError("Upload", perr)
		}
		e := objToEntry(o)
		if e.Name == "" {
			e.Name = name
			e.Size = sess.Size
			e.SizeKnown = true
			e.Mtime = msOrZero(a.now())
		}
		return &e, nil
	case alistdriver.Put:
		if perr := impl.Put(ctx, dstDir, fs, progress); perr != nil {
			return nil, mapError("Upload", perr)
		}
		return &model.CloudEntry{
			Name: name, IsDir: false, Size: sess.Size, SizeKnown: true,
			Mtime: msOrZero(a.now()), CreatedAt: msOrZero(a.now()),
		}, nil
	default:
		return nil, model.ErrUnsupported
	}
}

// Download 实现 driver.Driver：Link → openLink → 拷贝（差异 2）。
func (a *Adapter) Download(ctx context.Context, p model.CloudPath, w io.Writer, opts driver.DownloadOptions) error {
	d, hc, err := a.snapshot()
	if err != nil {
		return err
	}
	lk, err := a.resolveLink(ctx, d, p)
	if err != nil {
		return err
	}
	var rng *model.ByteRange
	if opts.Range != nil {
		rng = opts.Range
	}
	rc, err := openLink(ctx, hc, lk, rng)
	if err != nil {
		return err
	}
	defer rc.Close()
	if rng == nil && lk.MFile != nil {
		if err := seekTo(rc, 0); err != nil {
			return err
		}
	}
	_, cerr := copyWithProgress(w, rc, opts.ExpectedSize, opts.Progress)
	if cerr != nil {
		return mapError("Download", cerr)
	}
	return nil
}

// DownloadRange 实现 driver.Driver：区间读入 dst（容量即区间长度）。
func (a *Adapter) DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (int, error) {
	d, hc, err := a.snapshot()
	if err != nil {
		return 0, err
	}
	if length <= 0 || length > int64(len(dst)) {
		return 0, model.E(model.CodeParamInvalid, "区间长度 %d 超出目标缓冲 %d", length, len(dst))
	}
	lk, err := a.resolveLink(ctx, d, p)
	if err != nil {
		return 0, err
	}
	rng := model.ByteRange{Start: offset, Length: length}
	rc, err := openLink(ctx, hc, lk, &rng)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	// MFile 型：读前先定位。
	if lk.RangeReadCloser == nil && lk.MFile != nil {
		if err := seekTo(rc, offset); err != nil {
			return 0, err
		}
	}
	buf := dst[:length]
	total := 0
	for total < int(length) {
		n, rerr := rc.Read(buf[total:])
		total += n
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return total, mapError("DownloadRange", rerr)
		}
	}
	return total, nil
}

// resolveLink 获取文件的下载 Link。
func (a *Adapter) resolveLink(ctx context.Context, d alistdriver.Driver, p model.CloudPath) (*alistmodel.Link, error) {
	rel := p.CloudString()
	if rel == "" || strings.HasSuffix(rel, "/") {
		return nil, model.E(model.CodeParamInvalid, "下载目标不得为目录: %s", p.String())
	}
	// 先 Stat 拿身份（CloudID）；失败退化为按路径解析的驱动 ID 对象
	// （P0 九轮：ID 型驱动不能再拿路径冒充 ID）。
	var fileObj alistmodel.Obj
	if st, serr := a.Stat(ctx, p); serr == nil {
		fileObj = entryToObj(*st, rel)
	} else {
		o, oerr := a.makeObj(ctx, rel)
		if oerr != nil {
			return nil, oerr
		}
		fileObj = o
	}
	lk, lerr := d.Link(ctx, fileObj, alistmodel.LinkArgs{})
	if lerr != nil {
		return nil, mapError("Link", lerr)
	}
	return lk, nil
}

// ---- 分片上传会话：单流驱动不支持（cap.SupportsMultipart=false）----

// CreateUploadSession 实现 driver.Driver。
func (a *Adapter) CreateUploadSession(ctx context.Context, p model.CloudPath, size int64, plan model.Plan) (model.UploadSessionData, error) {
	return model.UploadSessionData{}, model.ErrUnsupported
}

// ResumeUploadSession 实现 driver.Driver。
func (a *Adapter) ResumeUploadSession(ctx context.Context, d model.UploadSessionData, p model.CloudPath, size int64) (bool, error) {
	return false, model.ErrUnsupported
}

// CompleteUpload 实现 driver.Driver。
func (a *Adapter) CompleteUpload(ctx context.Context, d model.UploadSessionData) (*model.CloudEntry, error) {
	return nil, model.ErrUnsupported
}

// AbortUpload 实现 driver.Driver。
func (a *Adapter) AbortUpload(ctx context.Context, d model.UploadSessionData) error {
	return model.ErrUnsupported
}

// 编译期断言：Adapter 必须实现 driver.Driver。
var _ driver.Driver = (*Adapter)(nil)
