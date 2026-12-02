// SPDX-License-Identifier: AGPL-3.0-or-later
// manager.go —— 回源/脱水/钉住的唯一领域入口（M3 T-20/T-21）。
//
// 边界（SDD §8）：
//   - cache.Manager 只管占用账目，所有增加占用的写必须经 Reserve；
//   - driver.Driver 只调 Download/DownloadRange/Stat，不解读驱动私有字段；
//   - 能力判断全部来自 EngineResolver.Effective()，本包绝不自行探测 CfAPI。
package hydrate

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/winfs/pinreconcile"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// Downloader 是 manager 所需的最小驱动面；生产由 drivers.Driver 提供，测试可注入假实现。
type Downloader interface {
	Download(ctx context.Context, p model.CloudPath, w io.Writer, opts driver.DownloadOptions) error
	DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (int, error)
}

// DriverResolver 按账号取驱动（生产 = *service.Service）。
type DriverResolver interface {
	Driver(ctx context.Context, accountID string) (driver.Driver, error)
}

// Manager 是 hydrate 门面；inflight 按 keyHash 单飞，5 并发读只回源 1 次。
type Manager struct {
	store    store.Store
	cache    *cache.Manager
	drivers  DriverResolver
	engine   EngineResolver
	gate     *Gate
	workers  *workerPool
	notifier *notify.Notifier
	log      *slog.Logger

	// 测试注入点（生产保持 nil）：Downloader 替换驱动、Now 替换时钟。
	Downloader Downloader
	Now        func() int64

	// 平台侧注入点（由 app 按 Effective() 装配；hydrate 不认识具体平台包）：
	//   DehydrateNative / DehydrateL1 分别对应 CfAPI 与稀疏占位两条脱水路径；
	//   Backend 返回当前引擎的 pin 后端；
	//   ListSystemPins 扫 CfAPI pin（无此能力时返回空集合）。
	DehydrateNative func(ctx context.Context, absPath string, size, mtimeMs int64) (int64, error)
	DehydrateL1     func(ctx context.Context, absPath string, size, mtimeMs int64) (int64, error)
	Backend         func(engine string) pinstate.Backend
	ListSystemPins  func(ctx context.Context, roots []string, nowMs int64) ([]pinreconcile.CFEntry, error)
	SystemRoots     []string

	mu       sync.Mutex
	inflight map[string]*Task
}

// ManagerOptions 是构造参数。
type ManagerOptions struct {
	Store    store.Store
	Cache    *cache.Manager
	Drivers  DriverResolver
	Engine   EngineResolver
	Gate     *Gate
	Notifier *notify.Notifier
	Logger   *slog.Logger
	Workers  int
	Now      func() int64
}

// NewManager 构造管理器；Store/Drivers/Engine 必填，缺失直接返回参数错误。
func NewManager(o ManagerOptions) (*Manager, error) {
	if o.Store == nil || o.Drivers == nil || o.Engine == nil {
		return nil, model.E(model.CodeParamInvalid, "hydrate.Manager 需要 store / drivers / engine")
	}
	if o.Gate == nil {
		o.Gate = NewGate(DefaultGatePolicy(), nil)
	}
	if o.Now == nil {
		o.Now = func() int64 { return time.Now().UnixMilli() }
	}
	return &Manager{
		store: o.Store, cache: o.Cache, drivers: o.Drivers, engine: o.Engine,
		gate: o.Gate, workers: newWorkerPool(o.Workers, o.Logger, o.Now),
		notifier: o.Notifier, log: o.Logger, Now: o.Now,
		inflight: make(map[string]*Task),
	}, nil
}

// nowMs 返回注入的 Unix 毫秒。
func (m *Manager) nowMs() int64 {
	if m != nil && m.Now != nil {
		return m.Now()
	}
	return time.Now().UnixMilli()
}

// downloader 返回注入的下载面或真实驱动。
func (m *Manager) downloader(ctx context.Context, accountID string) (Downloader, error) {
	if m.Downloader != nil {
		return m.Downloader, nil
	}
	d, err := m.drivers.Driver(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// effectiveMode 把注入的引擎字符串映射为 Mode；未知值保守走 L1。
func (m *Manager) effectiveMode() Mode {
	s := strings.ToLower(strings.TrimSpace(m.engine.Effective()))
	if s == "cfapi" || s == string(ModeNative) {
		return ModeNative
	}
	return ModeL1
}

// Hydrate 发起/复用一次回源；同一 keyHash 已有在途任务时直接返回该任务（单飞）。
func (m *Manager) Hydrate(ctx context.Context, req HydrateRequest) (*Task, error) {
	if req.AccountID == "" || req.CloudID == "" || req.Size < 0 {
		return nil, model.E(model.CodeParamInvalid, "回源请求缺少 accountID / cloudID 或 size 非法")
	}
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	m.mu.Lock()
	if t := m.inflight[key]; t != nil {
		m.mu.Unlock()
		return t, nil
	}
	t := newTask(key, req.Path, req.Size, m.effectiveMode(), m.nowMs())
	m.inflight[key] = t
	m.mu.Unlock()

	// 闸门拒绝是同步失败：任务立即闭环，绝不留"永远 running"的幽灵任务。
	if err := m.gate.Allow(req); err != nil {
		t.finish(TaskFailed, err, m.nowMs())
		m.clear(t)
		m.emit("hydrate_failed", req, err)
		return t, err
	}
	m.workers.Go(ctx, "hydrate", func(ctx context.Context) { m.runHydrate(ctx, t, req) })
	return t, nil
}

// clear (task 完成后) 移出单飞表；只删自己，避免误删后来者。
func (m *Manager) clear(t *Task) {
	if t == nil {
		return
	}
	m.mu.Lock()
	if m.inflight[t.KeyHash] == t {
		delete(m.inflight, t.KeyHash)
	}
	m.mu.Unlock()
}

// runHydrate 是 worker 主体：缓存命中直接完成；否则 .part 下载 → 校验 → 原子换名 → 落库。
func (m *Manager) runHydrate(ctx context.Context, t *Task, req HydrateRequest) {
	defer m.clear(t)
	t.markRunning(m.nowMs())
	m.emit("hydrate_started", req, nil)

	key := t.KeyHash
	entry, err := m.store.CacheEntries().Get(ctx, key)
	hit := err == nil && entry.State.HasContent() && entry.BytesOnDisk > 0
	if hit {
		// 已缓存：只记访问，不重复下载（单飞表在任务结束后自然清空）。
		if _, e := os.Stat(m.dataPath(key, entry)); e == nil {
			t.setProgress(entry.BytesOnDisk)
			t.finish(TaskDone, nil, m.nowMs())
			m.emit("hydrate_done", req, nil)
			return
		}
		hit = false
	}

	cloudPath := req.CloudPath
	if cloudPath.RelPath == "" && strings.HasPrefix(req.Path, "/") {
		if p, pErr := model.ParseCloudPath(req.Path); pErr == nil {
			cloudPath = p
		}
	}
	if cloudPath.RelPath == "" {
		cloudPath = model.CloudPath{Drive: "cloud", Account: req.AccountID, RelPath: req.CloudID}
	}

	dl, err := m.downloader(ctx, req.AccountID)
	if err != nil {
		m.fail(t, req, err, nil)
		return
	}
	lease, err := m.reserve(ctx, key, req)
	if err != nil {
		m.fail(t, req, err, nil)
		return
	}
	committed := false
	defer func() {
		_ = lease.Close(0) // 幂等：成功路径已用实际字节结算
		if !committed {
			_ = os.Remove(m.partPath(key)) // 失败只清 .part，绝不触碰已有 .data
		}
	}()

	part := m.partPath(key)
	if err := os.MkdirAll(filepath.Dir(part), 0o750); err != nil {
		m.fail(t, req, model.Wrap(model.CodeStoreIO, err, "创建 .part 目录失败"), lease)
		return
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		m.fail(t, req, model.Wrap(model.CodeStoreIO, err, "创建 .part 失败"), lease)
		return
	}
	if req.Range != nil && req.Range.Valid() {
		buf := make([]byte, req.Range.Length)
		n, rErr := dl.DownloadRange(ctx, cloudPath, req.Range.Start, req.Range.Length, buf)
		if rErr == nil {
			_, rErr = f.Write(buf[:n])
		}
		_ = f.Close()
		if rErr != nil {
			m.fail(t, req, rErr, lease)
			return
		}
		t.setProgress(int64(n))
	} else {
		dErr := dl.Download(ctx, cloudPath, f, driver.DownloadOptions{
			ExpectedSize: req.Size,
			Progress:     func(done int64) { t.setProgress(done) },
		})
		_ = f.Close()
		if dErr != nil {
			m.fail(t, req, dErr, lease)
			return
		}
	}
	st, err := os.Stat(part)
	if err != nil {
		m.fail(t, req, model.Wrap(model.CodeStoreIO, err, "读取 .part 失败"), lease)
		return
	}
	if req.Size > 0 && st.Size() != req.Size {
		m.fail(t, req, model.E(model.CodeLocalFileLocked,
			"回源内容长度 %d 与云端 %d 不一致", st.Size(), req.Size), lease)
		return
	}
	data := m.dataPath(key, entry)
	if err := promotePart(part, data); err != nil {
		m.fail(t, req, err, lease)
		return
	}
	committed = true

	now := m.nowMs()
	row := &model.CacheEntry{
		KeyHash: key, AccountID: req.AccountID, CloudID: req.CloudID, Version: req.Version,
		Size: st.Size(), State: model.CacheCached, StorePath: data,
		BlockSize: model.DefaultBlockSize, BlockCount: 1, BytesOnDisk: st.Size(),
		LastAccessAt: now, HashVerifiedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if hit && entry != nil {
		row.CreatedAt = entry.CreatedAt
		row.BlockSize = entry.BlockSize
		row.BlockCount = entry.BlockCount
	}
	if err := m.store.CacheEntries().Upsert(ctx, row); err != nil {
		m.fail(t, req, err, lease)
		return
	}
	_ = lease.Close(st.Size())
	t.setProgress(st.Size())
	t.finish(TaskDone, nil, m.nowMs())
	m.emit("hydrate_done", req, nil)
}

// reserve 经 cache.Manager 唯一入口预留空间；未装配 cache 时按"显式错误"处理。
func (m *Manager) reserve(ctx context.Context, key string, req HydrateRequest) (*cache.Lease, error) {
	if m.cache == nil {
		return nil, model.E(model.CodeSysInvalidState, "缓存管理器未装配，无法回源")
	}
	k := cache.Key{AccountID: req.AccountID, CloudID: req.CloudID, Version: req.Version}
	if k.CloudID == "" {
		k.CloudID = key
	}
	return m.cache.Reserve(ctx, k, req.Size, cache.ReserveOpts{Critical: req.Critical})
}

// dataPath / partPath 用缓存布局（与 cache.Manager 共享同一 root）。
// 新条目还没有 StorePath 时按 keyHash 推导；绝不能因条目不存在就返回空串
// （否则 promotePart 会把"新文件回源"误判成"布局未装配"）。
func (m *Manager) dataPath(keyHash string, e *model.CacheEntry) string {
	if e != nil && e.StorePath != "" {
		return e.StorePath
	}
	if m.cache == nil {
		return ""
	}
	return m.cache.Layout().DataPath(keyHash)
}

// partPath 返回 .part 临时文件路径。
func (m *Manager) partPath(keyHash string) string {
	if m.cache == nil {
		return ""
	}
	return m.cache.Layout().PartPath(keyHash)
}

// promotePart 原子换名：先把旧 .data 挪到 .bak，成功换入新 .data 后删除 .bak；
// 任一步失败都回滚 .bak，避免"下载失败毁掉已有缓存内容"。
func promotePart(part, data string) error {
	if data == "" || part == "" {
		return model.E(model.CodeSysInvalidState, "缓存布局未装配")
	}
	if _, err := os.Stat(data); err != nil {
		if !os.IsNotExist(err) {
			return model.Wrap(model.CodeStoreIO, err, "检查缓存数据失败")
		}
		if err := os.Rename(part, data); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入缓存数据失败")
		}
		return nil
	}
	bak := data + ".bak"
	_ = os.Remove(bak)
	if err := os.Rename(data, bak); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "备份旧缓存数据失败")
	}
	if err := os.Rename(part, data); err != nil {
		_ = os.Rename(bak, data)
		return model.Wrap(model.CodeStoreIO, err, "替换缓存数据失败")
	}
	_ = os.Remove(bak)
	return nil
}

// fail 统一失败收口：任务闭环 + 事件 + 结算预留（实际落盘 0）。
func (m *Manager) fail(t *Task, req HydrateRequest, err error, lease *cache.Lease) {
	if lease != nil {
		_ = lease.Close(0)
	}
	t.finish(TaskFailed, err, m.nowMs())
	m.emit("hydrate_failed", req, err)
}

// emit 发事件（通知失败不影响业务）。
func (m *Manager) emit(kind string, req HydrateRequest, err error) {
	if m.notifier == nil {
		return
	}
	body := fmt.Sprintf("path=%s account=%s", req.Path, req.AccountID)
	if err != nil {
		body += " err=" + err.Error()
	}
	m.notifier.Emit(context.Background(), notify.Event{
		Kind: kind, Title: "缓存回源", Body: body,
		Data: map[string]any{"path": req.Path, "accountId": req.AccountID},
		At:   m.nowMs(),
	})
}

// backendFor 返回当前引擎注入的 pin 后端；未装配时返回 nil（由调用方决定是降级还是失败）。
func (m *Manager) backendFor() pinstate.Backend {
	if m.Backend == nil {
		return nil
	}
	return m.Backend(m.engine.Effective())
}

// Dehydrate 双路径脱水：原生走 CfRevertPlaceholder，L1 走稀疏占位重建。
// 脱水失败时绝不调 MarkEvicted（宁可留着占用，也不能让 DB 与本地形态脱节）。
func (m *Manager) Dehydrate(ctx context.Context, keyHash, absPath string) (int64, error) {
	entry, err := m.store.CacheEntries().Get(ctx, keyHash)
	if err != nil {
		return 0, err
	}
	mtime := entry.UpdatedAt
	if mtime <= 0 {
		mtime = entry.LastAccessAt
	}
	mode := m.effectiveMode()
	hook := m.DehydrateL1
	if mode == ModeNative {
		hook = m.DehydrateNative
	}
	if hook == nil {
		return 0, model.ErrNotBuilt.WithMsg("当前构建未装配脱水后端")
	}
	freed, err := hook(ctx, absPath, entry.Size, mtime)
	if err != nil {
		return 0, err
	}
	// 缓存内容本体也要回收；删除失败不影响 dehydration 已生效，但必须报错。
	dataPath := m.dataPath(keyHash, entry)
	if dataPath != "" {
		if rmErr := os.Remove(dataPath); rmErr != nil && !os.IsNotExist(rmErr) {
			return freed, model.Wrap(model.CodeStoreIO, rmErr, "删除缓存数据失败: %s", dataPath)
		}
	}
	if err := m.store.CacheEntries().MarkEvicted(ctx, keyHash, m.nowMs()); err != nil {
		return freed, err
	}
	m.emit("dehydrate_done", HydrateRequest{Path: absPath, AccountID: entry.AccountID}, nil)
	return freed, nil
}

// Pin 钉住：DB 先写（唯一事实源），再回填系统侧；系统侧失败保留 DB 意图并报错。
func (m *Manager) Pin(ctx context.Context, ref pinstate.PathRef, s pinstate.State) error {
	now := m.nowMs()
	if !s.Permanent && s.Pinned && s.ExpireAtMs <= now {
		return model.E(model.CodeParamOutOfRange, "pin 到期时刻必须晚于当前时刻（Unix 毫秒）")
	}
	if b := m.backendFor(); b != nil {
		if err := b.Set(ctx, ref, s); err != nil {
			return err
		}
	} else if m.effectiveMode() == ModeNative {
		return model.ErrNotBuilt.WithMsg("原生 pin 后端未装配")
	}
	if ref.KeyHash == "" {
		return model.E(model.CodeParamInvalid, "pin 需要 key_hash 才能写缓存账目")
	}
	switch {
	case !s.Pinned:
		if err := cache.Unpin(ctx, m.store.CacheEntries(), ref.KeyHash); err != nil {
			return err
		}
	case s.Permanent || s.ExpireAtMs == -1:
		if err := cache.PinPermanent(ctx, m.store.CacheEntries(), ref.KeyHash); err != nil {
			return err
		}
	default:
		if err := cache.Pin(ctx, m.store.CacheEntries(), ref.KeyHash,
			time.UnixMilli(s.ExpireAtMs)); err != nil {
			return err
		}
	}
	rec := pinstate.ToRecord(ref, s, now)
	return m.store.PinRecords().Upsert(ctx, &rec)
}

// Unpin 解除钉住：系统侧 Clean 后清 DB 两处账目。
func (m *Manager) Unpin(ctx context.Context, ref pinstate.PathRef) error {
	if b := m.backendFor(); b != nil {
		if err := b.Clear(ctx, ref); err != nil {
			return err
		}
	}
	if ref.KeyHash != "" {
		if err := cache.Unpin(ctx, m.store.CacheEntries(), ref.KeyHash); err != nil {
			return err
		}
	}
	return m.store.PinRecords().Delete(ctx, ref.AbsPath)
}

// ReconcilePins 切换引擎时并集核对 + 冲突 DB 胜；只影响新会话。
func (m *Manager) ReconcilePins(ctx context.Context, from, to string) (*pinreconcile.Report, error) {
	now := m.nowMs()
	dbPins, err := m.store.PinRecords().ListPinned(ctx, now)
	if err != nil {
		return nil, err
	}
	cfPins := make([]pinreconcile.CFEntry, 0)
	if m.ListSystemPins != nil {
		cfPins, err = m.ListSystemPins(ctx, m.SystemRoots, now)
		if err != nil {
			return nil, err
		}
	} else if b := m.backendFor(); b != nil {
		// 没有全量扫描能力时至少覆盖 DB 已知路径，避免把"扫不到"误判成"没有 pin"。
		for _, rec := range dbPins {
			ref := pinstate.PathRef{AbsPath: rec.FilePath, KeyHash: rec.KeyHash}
			st, getErr := b.Get(ctx, ref)
			if getErr != nil || !st.Pinned {
				continue
			}
			cfPins = append(cfPins, pinreconcile.CFEntry{Ref: ref, State: st})
		}
	}
	rep := pinreconcile.Reconcile(dbPins, cfPins, now)
	b := m.backendFor()
	for _, action := range rep.Actions {
		switch action.Target {
		case "cfapi":
			if b == nil {
				continue
			}
			if err := b.Set(ctx, action.Ref, action.State); err != nil {
				rep.Failed++
				slog.Warn("pin.reconcile_apply_failed", "path", action.Ref.AbsPath, "err", err.Error())
			} else {
				rep.Applied++
			}
		case "db":
			st := action.State
			switch {
			case !st.Pinned:
				err = cache.Unpin(ctx, m.store.CacheEntries(), action.Ref.KeyHash)
			case st.Permanent || st.ExpireAtMs == -1:
				err = cache.PinPermanent(ctx, m.store.CacheEntries(), action.Ref.KeyHash)
			default:
				err = cache.Pin(ctx, m.store.CacheEntries(), action.Ref.KeyHash,
					time.UnixMilli(st.ExpireAtMs))
			}
			if err == nil {
				rec := pinstate.ToRecord(action.Ref, st, now)
				err = m.store.PinRecords().Upsert(ctx, &rec)
			}
			if err != nil {
				rep.Failed++
				slog.Warn("pin.reconcile_apply_failed", "path", action.Ref.AbsPath, "err", err.Error())
			} else {
				rep.Applied++
			}
		}
	}
	slog.Info("pin.reconcile_done", "from", from, "to", to,
		"kept", rep.Kept, "addedDB", rep.AddedDB, "addedCF", rep.AddedCF,
		"conflicts", rep.Conflicts, "applied", rep.Applied, "failed", rep.Failed)
	return rep, nil
}
