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
	return &M3Backends{
		CacheAPI:       NewCacheAPIAdapter(cm, hm, in.Store),
		MountsAPI:      NewMountsAPIAdapter(&mountManagerAdapter{mgr: mm}),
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
type mountManagerAdapter struct{ mgr *mount.Manager }

// List 实现 api.MountsAPI。
func (a *mountManagerAdapter) List(ctx context.Context) ([]model.Mount, error) {
	rows, err := a.mgr.List(ctx)
	if rows == nil {
		rows = []model.Mount{}
	}
	return rows, err
}

// Create 实现 api.MountsAPI。
//
// 契约的 fallbackLetters 是 **array of string**，而 DB 列 mounts.fallback_letters 是
// 逗号分隔字符串（mount.splitLetters 按 , ; 空格 | 切分）：数组 ↔ 字符串的转换只在
// fallbackLettersCSV 一处做（Create 与 Patch 共用），不让 api 层知道存储格式，
// 也不让 mount 包知道 wire 格式。
func (a *mountManagerAdapter) Create(ctx context.Context, req api.MountCreateReq) (*model.Mount, error) {
	return a.mgr.Create(ctx, mount.CreateRequest{
		AccountID: req.AccountID, CloudRelPath: req.CloudPath,
		DriveLetter: req.DriveLetter, VolumeLabel: req.VolumeLabel,
		Mode: req.Mode, AutoMount: autoMountOrTrue(req.AutoMount),
		FallbackLetters: fallbackLettersCSV(req.FallbackLetters), CacheLimit: req.CacheLimit,
	})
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
	return a.mgr.Patch(ctx, id, mount.PatchRequest{
		DriveLetter: req.DriveLetter, VolumeLabel: req.VolumeLabel, Mode: req.Mode,
		AutoMount: req.AutoMount, CacheLimit: req.CacheLimit, FallbackLetters: fallback,
	})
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
