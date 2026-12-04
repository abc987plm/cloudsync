// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_assembly.go —— M3 缓存/回源/挂载后端的真实装配（T-23）。
//
// 为什么独立成文件：app.go 只描述"装配顺序"，本文件描述"装配什么"。
// 真实装配必需 store.CacheEntries()/Mounts() 等完整接口，而 app 的
// 装配顺序单测用 fakeStore（只实现少数方法）→ 这里做成 Deps 可注入工厂：
//   - DefaultDeps 注入 buildM3Backends（生产装配真实 manager）；
//   - 单测的 fakeDeps 留空 → 适配器返回 SYS_NOT_BUILT，装配步骤数不变。
//
// 平台边界：hydrate 的三种平台钩子按 PlaceholderController.Effective() 注入；
// 本文件不探测 CfAPI、不做任何 syscall。cgo 变体在 fs/winfsp 内实现。
package app

import (
	"context"
	"log/slog"
	"strings"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/config"
	"github.com/cloudsync/drive/internal/fs/winfsp"
	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/hydrate"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/mount"
	"github.com/cloudsync/drive/internal/notify"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/winfs/cfapi"
	"github.com/cloudsync/drive/internal/winfs/l1"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// M3BuildInput 是真实装配的全部入参（从 App 已装配的子系统传入）。
type M3BuildInput struct {
	Store     store.Store
	Services  *service.Service
	Engine    hydrate.EngineResolver
	Config    config.Config
	CacheRoot string
	Logger    *slog.Logger
	Notifier  *notify.Notifier
}

// M3Backends 是装配产物：两个 API 注入面 + 需要随应用关闭的 manager。
type M3Backends struct {
	CacheAPI       api.CacheAPI
	MountsAPI      api.MountsAPI
	CacheManager   *cache.Manager
	HydrateManager *hydrate.Manager
	MountManager   *mount.Manager
}

// Close 逆序释放三个 manager（mount 先卸载会话，再停 cache 落库协程）。
func (b *M3Backends) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if b.MountManager != nil {
		_ = b.MountManager.Close(ctx)
	}
	if b.CacheManager != nil {
		b.CacheManager.Close()
	}
	return nil
}

// buildM3Backends 生产装配：cache.Manager → hydrate.Manager → mount.Manager → 适配器。
//
// 关键点（QA 复核项）：
//   - Store 非空才构造 CacheAPIAdapter（上一批"假设 Store 非 nil"的修复点）；
//   - 平台钩子全部由 Effective() 决定，app 不自行探测 CfAPI；
//   - 淘汰钩子直接复用 hydrate.Manager.Dehydrate（签名与 cache.DehydrateHook 一致）。
func buildM3Backends(ctx context.Context, in M3BuildInput) (*M3Backends, error) {
	if in.Store == nil || in.Services == nil || in.Engine == nil {
		return nil, model.E(model.CodeParamInvalid, "M3 装配需要 store / service / engine")
	}
	cc := cache.DefaultConfig()
	if in.Config.Cache.LimitBytes > 0 {
		cc.LimitBytes = in.Config.Cache.LimitBytes
	}
	root := in.CacheRoot
	if root == "" {
		root = in.Config.Cache.Root
	}
	cm, err := cache.NewManager(in.Store.CacheEntries(), root, cc, nil)
	if err != nil {
		return nil, err
	}
	hm, err := hydrate.NewManager(hydrate.ManagerOptions{
		Store: in.Store, Cache: cm, Drivers: in.Services, Engine: in.Engine,
		Notifier: in.Notifier, Logger: in.Logger,
	})
	if err != nil {
		cm.Close()
		return nil, err
	}
	// 平台钩子：三种引擎形态共用同一套领域入口，能力判断只在 Effective()。
	hm.DehydrateNative = func(ctx context.Context, absPath string, size, mtimeMs int64) (int64, error) {
		return cfapi.Dehydrate(ctx, absPath, size, mtimeMs)
	}
	hm.DehydrateL1 = func(ctx context.Context, absPath string, size, mtimeMs int64) (int64, error) {
		return l1.Dehydrate(ctx, absPath, size, mtimeMs, nil)
	}
	hm.Backend = func(engine string) pinstate.Backend {
		if strings.EqualFold(strings.TrimSpace(engine), "cfapi") {
			return cfapi.CfapiPinBackend{}
		}
		return l1.L1PinBackend{Store: in.Store}
	}
	// 淘汰前脱水：失败时 hydrate.Dehydrate 返回错误 → evict 跳过该条且不 MarkEvicted。
	cm.SetDehydrateHook(hm.Dehydrate)

	mm, err := mount.NewDefaultManager(in.Store.Mounts(), root,
		func(m *model.Mount) fsapi.FsProvider { return providerForMount(in, cm, hm, m) },
		func(ctx context.Context, m *model.Mount) error { return purgeMountCache(ctx, in, cm, m) },
		in.Logger)
	if err != nil {
		cm.Close()
		return nil, err
	}
	adapter := NewCacheAPIAdapter(cm, hm, in.Store)
	// 启动恢复（FR-47「落表 + 断点续传」）：把库里遗留的 running 作业判为 interrupted，
	// 并自动续传最近一个。恢复失败不阻断启动——校验是幂等只读扫描，最坏是这批作业
	// 本次不自动续跑（GET 仍可查、DELETE 仍可取消）。
	if adapter.Verifier != nil {
		if rErr := adapter.Verifier.Recover(ctx); rErr != nil {
			log := in.Logger
			if log == nil {
				log = slog.Default()
			}
			log.Warn("cache_verify_recover_failed", "err", rErr.Error())
		}
	}
	return &M3Backends{
		CacheAPI:       adapter,
		MountsAPI:      NewMountsAPIAdapter(&mountManagerAdapter{mgr: mm, store: in.Store}),
		CacheManager:   cm,
		HydrateManager: hm,
		MountManager:   mm,
	}, nil
}

// providerForMount 为某个映射盘构造 FsProvider（非 cgo 构建下 winfsp.NewProvider 返回 ErrNotBuilt）。
func providerForMount(in M3BuildInput, cm *cache.Manager, hm *hydrate.Manager, m *model.Mount) fsapi.FsProvider {
	if m == nil {
		return nil
	}
	base := model.CloudPath{Account: m.AccountID, RelPath: m.CloudRelPath}
	ctx := context.Background()
	if acc, err := in.Store.Accounts().Get(ctx, m.AccountID); err == nil && acc != nil {
		base.Drive = acc.DriveID
	}
	// Provider 按账号拿具体 driver.Driver；Service 不是 Driver（它只提供 Driver() 解析）。
	drv, err := in.Services.Driver(ctx, m.AccountID)
	if err != nil {
		return nil
	}
	provider, err := winfsp.NewProvider(winfsp.ProviderOptions{
		Base: base, Driver: drv, Cache: cm, Hydrate: hm,
		Store: in.Store, ReadOnly: m.Mode == model.MountModeRO,
	})
	if err != nil {
		return nil
	}
	return provider
}

// purgeMountCache 删除映射盘对应账号的全部缓存条目（DELETE ...?purgeCache=true）。
func purgeMountCache(ctx context.Context, in M3BuildInput, cm *cache.Manager, m *model.Mount) error {
	if m == nil {
		return nil
	}
	items, err := in.Store.CacheEntries().ListEvictCandidates(ctx, 1<<62, 100000)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.AccountID != m.AccountID {
			continue
		}
		if err := in.Store.CacheEntries().Delete(ctx, item.KeyHash); err != nil {
			return err
		}
	}
	return nil
}

// mountManagerAdapter 把 mount.Manager 的值类型转换成 api 层值类型。
// mount 包不能 import api（分层），api 也不能 import mount，故适配放在 app。
//
// store 只用于回填契约的只读派生字段 `Mount.cacheUsed`（按账号+相对路径汇总
// cache_entries）；mount.Manager 不关心缓存占用，也不该被拖进缓存依赖。
type mountManagerAdapter struct {
	mgr   *mount.Manager
	store store.Store
}

// List 实现 api.MountsAPI。
func (a *mountManagerAdapter) List(ctx context.Context) ([]model.Mount, error) {
	rows, err := a.mgr.List(ctx)
	if rows == nil {
		rows = []model.Mount{}
	}
	if err != nil {
		return rows, err
	}
	for i := range rows {
		if err := a.decorateMountUsage(ctx, &rows[i]); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// decorateMountUsage 回填 `Mount.cacheUsed`（该挂载盘当前缓冲占用，字节）。
//
// 口径（与 store.CacheEntryStore.SumBytesByAccountPath 一致）：
//   - 账号 ID 取挂载行本身，相对路径取挂载的 cloudPath；
//   - cloudPath 为空 = 账号根 → 该账号全部条目；
//   - 只统计 state IN ('cached','partial')；node_id 为 NULL 的孤儿行只进账号根口径。
//
// 读失败直接返回错误而不是填 0：宁可让用户看到 500（能被发现并重试），
// 也不要让一个"占用 0 字节"的假数字出现在 UI 上被当成真的。
func (a *mountManagerAdapter) decorateMountUsage(ctx context.Context, row *model.Mount) error {
	if a == nil || row == nil || a.store == nil {
		return nil
	}
	used, err := a.store.CacheEntries().SumBytesByAccountPath(ctx, row.AccountID, row.CloudRelPath)
	if err != nil {
		return err
	}
	row.CacheUsed = used
	return nil
}

// Create 实现 api.MountsAPI。
//
// 契约的 fallbackLetters 是 **array of string**，而 DB 列 mounts.fallback_letters 是
// 逗号分隔字符串（mount.splitLetters 按 , ; 空格 | 切分）：数组 ↔ 字符串的转换只在
// fallbackLettersCSV 一处做（Create 与 Patch 共用），不让 api 层知道存储格式，
// 也不让 mount 包知道 wire 格式。
func (a *mountManagerAdapter) Create(ctx context.Context, req api.MountCreateReq) (*model.Mount, error) {
	row, err := a.mgr.Create(ctx, mount.CreateRequest{
		AccountID: req.AccountID, CloudRelPath: req.CloudPath,
		DriveLetter: req.DriveLetter, VolumeLabel: req.VolumeLabel,
		Mode: req.Mode, AutoMount: autoMountOrTrue(req.AutoMount),
		FallbackLetters: fallbackLettersCSV(req.FallbackLetters),
		CacheLimit:      cacheLimitOrDefault(req.CacheLimit),
	})
	if err != nil {
		return nil, err
	}
	if err := a.decorateMountUsage(ctx, row); err != nil {
		return nil, err
	}
	return row, nil
}

// defaultMountCacheLimit 是契约 `cacheLimit` 的默认值（-1 = 跟随全局上限）。
// 与 api 层同名常量刻意各写一份：api 层是 wire 默认值，这里是"如果调用方没归一"的兜底，
// 两处都指向同一个契约条款，值必须是 -1。
const defaultMountCacheLimit int64 = -1

// cacheLimitOrDefault 落地契约 `cacheLimit default: -1`（-1 = 跟随全局上限）。
func cacheLimitOrDefault(p *int64) int64 {
	if p == nil {
		return defaultMountCacheLimit
	}
	return *p
}

// fallbackLettersCSV 把契约的数组折成 DB 列的逗号分隔串（唯一转换点）。
// 空/未提供 → ""，与"没有回退链"一致。
func fallbackLettersCSV(letters []string) string {
	if len(letters) == 0 {
		return ""
	}
	return strings.Join(letters, ",")
}

// autoMountOrTrue 落地契约的 `autoMount default: true`。
// handler 已归一，这里再兜一层：任何直接调用适配器的路径（未来的实现、测试）
// 都不会因为漏判 nil 把"未指定"变成"不自动挂载"。
func autoMountOrTrue(p *bool) bool {
	if p == nil {
		return true
	}
	return *p
}

// Letters 实现 api.MountsAPI。
func (a *mountManagerAdapter) Letters(ctx context.Context) (*api.LetterView, error) {
	view, err := a.mgr.Letters(ctx)
	if err != nil {
		return nil, err
	}
	return &api.LetterView{Used: view.Used, Available: view.Available}, nil
}

// Patch 实现 api.MountsAPI。
//
// fallbackLetters 与 Create 共用 fallbackLettersCSV：nil（未提供）→ 不改；
// 显式 []（空数组）→ 清空回退链；非空 → 折串落库。
func (a *mountManagerAdapter) Patch(ctx context.Context, id string, req api.MountPatchReq) (*model.Mount, error) {
	var fallback *string
	if req.FallbackLetters != nil {
		csv := fallbackLettersCSV(*req.FallbackLetters)
		fallback = &csv
	}
	row, err := a.mgr.Patch(ctx, id, mount.PatchRequest{
		DriveLetter: req.DriveLetter, VolumeLabel: req.VolumeLabel, Mode: req.Mode,
		AutoMount: req.AutoMount, CacheLimit: req.CacheLimit, FallbackLetters: fallback,
	})
	if err != nil {
		return nil, err
	}
	if err := a.decorateMountUsage(ctx, row); err != nil {
		return nil, err
	}
	return row, nil
}

// Delete 实现 api.MountsAPI。
func (a *mountManagerAdapter) Delete(ctx context.Context, id string, purgeCache bool) (*api.MountDeleteResult, error) {
	res, err := a.mgr.Delete(ctx, id, purgeCache)
	if err != nil {
		return nil, err
	}
	return &api.MountDeleteResult{ReleasedLetter: res.ReleasedLetter, PurgeCache: res.PurgeCache}, nil
}

// Mount 实现 api.MountsAPI。
func (a *mountManagerAdapter) Mount(ctx context.Context, id string) (*api.TaskState, error) {
	task, err := a.mgr.Mount(ctx, id)
	if err != nil {
		return nil, err
	}
	return &api.TaskState{TaskID: task.TaskID, State: task.State, Progress: task.Progress,
		Size: task.Size, Error: task.Error}, nil
}

// Unmount 实现 api.MountsAPI。
func (a *mountManagerAdapter) Unmount(ctx context.Context, id string) (*api.TaskState, error) {
	task, err := a.mgr.Unmount(ctx, id)
	if err != nil {
		return nil, err
	}
	return &api.TaskState{TaskID: task.TaskID, State: task.State, Progress: task.Progress,
		Size: task.Size, Error: task.Error}, nil
}

// 编译期断言：适配器完整满足 api 层窄接口。
var (
	_ api.MountsAPI = (*mountManagerAdapter)(nil)
)
