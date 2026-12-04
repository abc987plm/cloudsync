// SPDX-License-Identifier: AGPL-3.0-or-later
// api_adapters.go —— 把领域管理器适配成 api 层的窄接口（M3 T-20a/T-21 注入面）。
//
// 本批只装配适配，不注册 14 条路由（T-23）。所有时间字段均为 Unix 毫秒，
// 空集合一律 make(...,0)，错误统一 model.E / model.Wrap。
package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/hydrate"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// CacheAPIAdapter 实现 api.CacheAPI（生产装配点；本批由 Deps 注入，默认 nil）。
type CacheAPIAdapter struct {
	Cache    *cache.Manager
	Hydrator *hydrate.Manager
	Store    store.Store
	Verifier *cache.Verifier
	Now      func() int64
}

// NewCacheAPIAdapter 构造缓存 API 适配器。
//
// 校验器在这里一并构造：它需要的两样东西（条目存储 + 缓存布局）恰好都来自
// 本适配器已有的依赖，不必让装配层再多传一个参数——多传一个参数就多一处
// 「某个测试忘了传 → 校验一路 SYS_NOT_BUILT」的机会。
func NewCacheAPIAdapter(cm *cache.Manager, hm *hydrate.Manager, st store.Store) *CacheAPIAdapter {
	a := &CacheAPIAdapter{Cache: cm, Hydrator: hm, Store: st,
		Now: func() int64 { return time.Now().UnixMilli() }}
	if cm != nil && st != nil {
		a.Verifier = cache.NewVerifier(st.CacheEntries(), cm.Layout(), nil)
		// 作业持久化面（FR-47 断点续传）：装配了它，重启后作业可查、可从 cursor 续传；
		// 未装配（老测试）则退化为纯内存，行为与 v8 前一致。
		a.Verifier.SetJobStore(st.VerifyJobs())
	}
	return a
}

func (a *CacheAPIAdapter) now() int64 {
	if a != nil && a.Now != nil {
		return a.Now()
	}
	return time.Now().UnixMilli()
}

// Status 汇总缓存占用（perSyncRoot/topTypes 的数据库聚合属 T-23 handler 细化，
// 这里给出零值空切片，绝不返回 nil）。
//
// Watermark 按《开发规格文档.md》§1.3「水位」的定义计算（触发 95% / 目标 90%），
// 与 cache.Config.EvictTrigger/EvictTarget 同源；Policy 取当前生效的淘汰策略。
func (a *CacheAPIAdapter) Status(ctx context.Context) (*api.CacheStatus, error) {
	// QA 发现："假设 Store 非 nil"——工厂必须完整注入 Cache+Hydrator+Store；
	// 任缺其一返回可判定的 SYS_NOT_BUILT，绝不 nil panic。
	if a == nil || a.Cache == nil || a.Store == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存管理器或存储未装配")
	}
	used, err := a.Store.CacheEntries().SumBytesOnDisk(ctx)
	if err != nil {
		return nil, err
	}
	limit := a.Cache.Limit()
	return &api.CacheStatus{
		Root: a.Cache.Layout().Root, UsedBytes: used, LimitBytes: limit,
		Watermark: watermarkToken(used, limit), Policy: a.Cache.Policy(),
		PerSyncRoot: make([]api.SyncRootCacheStat, 0),
		TopTypes:    make([]api.TypeCacheStat, 0),
		Largest:     make([]api.LargestCacheEntry, 0),
	}, nil
}

// 水位阈值常量：《开发规格文档.md》§1.3「水位（Watermark）」= 触发水位 95%、目标水位 90%。
// 与 cache.DefaultConfig 的 EvictTrigger(0.95)/EvictTarget(0.90) 必须同值，否则
// 「UI 说 near_full、淘汰器却还没开始动」这种自相矛盾会出现。
const (
	watermarkNearFullRatio = 0.90
	watermarkFullRatio     = 0.95
)

// watermarkToken 把 (used, limit) 映射成 openapi 的 watermark 枚举。
// limit <= 0（未配置上限）视为 normal：没有比例可比，绝不输出负比例算出的 full。
func watermarkToken(used, limit int64) string {
	if limit <= 0 || used <= 0 {
		return "normal"
	}
	ratio := float64(used) / float64(limit)
	switch {
	case ratio >= watermarkFullRatio:
		return "full"
	case ratio >= watermarkNearFullRatio:
		return "near_full"
	default:
		return "normal"
	}
}

// UpdateSettings 变更缓存上限并立即触发淘汰（FR-41）。
// 返回契约形状 {used, limit, evictPreview:{bytes, entries}}：evictPreview 取变更后
// 淘汰器的待淘汰规模（cache.Manager.EvictPreview → EvictReport.Bytes/Candidates），
// 让 UI 能直接显示「这次降上限将清掉多少」。
func (a *CacheAPIAdapter) UpdateSettings(ctx context.Context, root string, limit int64,
	policy string, weights map[string]float64) (*api.CacheSettingsResult, error) {

	if a == nil || a.Cache == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存管理器未装配")
	}
	if err := a.Cache.SetLimit(ctx, limit); err != nil {
		return nil, err
	}
	if root != "" {
		if err := a.Cache.Layout().ValidateAgainstSyncRoots([]string{root}); err != nil {
			return nil, err
		}
	}
	out := &api.CacheSettingsResult{
		Limit: a.Cache.Limit(), Root: a.Cache.Layout().Root, Policy: policy,
		Weights: weights, UpdatedAt: a.now(),
	}
	if a.Store != nil {
		used, err := a.Store.CacheEntries().SumBytesOnDisk(ctx)
		if err != nil {
			return nil, err
		}
		out.Used = used
	}
	if rep, err := a.Cache.EvictPreview(ctx); err == nil && rep != nil {
		out.EvictPreview = api.SettingsEvictPreview{Bytes: rep.Bytes, Entries: rep.Candidates}
	}
	return out, nil
}

// EvictPreview 返回影响面（确认令牌由 T-23 handler 签发）。
func (a *CacheAPIAdapter) EvictPreview(ctx context.Context, _, _ string) (*api.EvictPreview, error) {
	if a == nil || a.Cache == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存管理器未装配")
	}
	rep, err := a.Cache.EvictPreview(ctx)
	if err != nil {
		return nil, err
	}
	return &api.EvictPreview{
		Candidates: rep.Candidates, Bytes: rep.Bytes, Paths: make([]string, 0),
	}, nil
}

// Evict 执行淘汰（confirmToken 的校验属 T-23 handler，adapter 不做二次状态源）。
func (a *CacheAPIAdapter) Evict(ctx context.Context, _, _, _ string) (*api.EvictResult, error) {
	if a == nil || a.Cache == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存管理器未装配")
	}
	rep, err := a.Cache.Evictor().Run(ctx, 0)
	if err != nil && rep.Evicted == 0 {
		return nil, err
	}
	return &api.EvictResult{
		Evicted: rep.Evicted, FreedBytes: rep.FreedBytes, Skipped: rep.Skipped,
	}, nil
}

// Hydrate 按虚拟路径回源；本地路径先经 placeholder_pin / cache_entries 反查。
func (a *CacheAPIAdapter) Hydrate(ctx context.Context, path string) (*api.TaskState, error) {
	req, err := a.requestForPath(ctx, path, true)
	if err != nil {
		return nil, err
	}
	task, err := a.HydrateManager().Hydrate(ctx, req)
	if err != nil {
		return nil, err
	}
	snap := task.Snapshot()
	return &api.TaskState{
		TaskID: snap.KeyHash, State: string(snap.State),
		Progress: snap.Progress, Size: snap.Size,
	}, nil
}

// Release 脱水并释放占用。
func (a *CacheAPIAdapter) Release(ctx context.Context, paths []string) (*api.ReleaseResult, error) {
	out := &api.ReleaseResult{Paths: make([]string, 0, len(paths)), Failed: make([]string, 0)}
	if a == nil || a.Hydrator == nil {
		return nil, model.ErrNotBuilt.WithMsg("回源管理器未装配")
	}
	for _, p := range paths {
		ref, err := a.refForPath(ctx, p)
		if err != nil {
			out.Failed = append(out.Failed, p)
			continue
		}
		freed, err := a.Hydrator.Dehydrate(ctx, ref.KeyHash, ref.AbsPath)
		if err != nil {
			out.Failed = append(out.Failed, p)
			continue
		}
		out.FreedBytes += freed
		out.Paths = append(out.Paths, p)
	}
	return out, nil
}

// Pin 批量钉住；expireAtMs=-1 表示永久，>0 为 Unix 毫秒。
func (a *CacheAPIAdapter) Pin(ctx context.Context, paths []string, expireAtMs int64) (*api.PinResult, error) {
	out := &api.PinResult{Pinned: make([]string, 0, len(paths)), Failed: make([]string, 0)}
	if a == nil || a.Hydrator == nil {
		return nil, model.ErrNotBuilt.WithMsg("回源管理器未装配")
	}
	st := pinstate.State{
		Pinned: true, ExpireAtMs: expireAtMs, Permanent: expireAtMs == -1, Source: "db",
	}
	for _, p := range paths {
		ref, err := a.refForPath(ctx, p)
		if err == nil {
			err = a.Hydrator.Pin(ctx, ref, st)
		}
		if err != nil {
			out.Failed = append(out.Failed, p)
			continue
		}
		out.Pinned = append(out.Pinned, p)
	}
	return out, nil
}

// Unpin 解除钉住并返回释放的字节数（未缓存时返回 0）。
func (a *CacheAPIAdapter) Unpin(ctx context.Context, path string) (int64, error) {
	if a == nil || a.Hydrator == nil || a.Store == nil {
		return 0, model.ErrNotBuilt.WithMsg("回源管理器或存储未装配")
	}
	ref, err := a.refForPath(ctx, path)
	if err != nil {
		return 0, err
	}
	var freed int64
	if entry, e := a.Store.CacheEntries().Get(ctx, ref.KeyHash); e == nil {
		freed = entry.BytesOnDisk
	}
	if err := a.Hydrator.Unpin(ctx, ref); err != nil {
		return 0, err
	}
	return freed, nil
}

// HydrateManager 返回注入的回源管理器（nil 时 ErrNotBuilt）。
func (a *CacheAPIAdapter) HydrateManager() *hydrate.Manager {
	if a == nil || a.Hydrator == nil {
		return nil
	}
	return a.Hydrator
}

// ---- FR-47 缓存完整性校验（M5）----
//
// 三个方法都只是把 api 值类型 ↔ cache.VerifySnapshot 互相搬运；校验逻辑本身
// 全在 internal/cache/verify.go（限速、并发位、取消、纠正动作都在那里）。
// 这里不做任何"顺手补点信息"的事：验证器算不出的东西 handler 也不该编。

// VerifyStart 受理一次校验作业，返回 202 所需的 jobId。
func (a *CacheAPIAdapter) VerifyStart(ctx context.Context, mode string) (*api.VerifyJobView, error) {
	v, err := a.verifier()
	if err != nil {
		return nil, err
	}
	snap, err := v.Start(ctx, mode)
	if err != nil {
		return nil, err
	}
	return &api.VerifyJobView{JobID: snap.JobID}, nil
}

// VerifyProgress 返回作业进度（未知 jobId → 404）。
func (a *CacheAPIAdapter) VerifyProgress(_ context.Context, jobID string) (*api.VerifyProgressView, error) {
	v, err := a.verifier()
	if err != nil {
		return nil, err
	}
	snap, err := v.Progress(jobID)
	if err != nil {
		return nil, err
	}
	return &api.VerifyProgressView{
		Phase: snap.Phase, Checked: snap.Checked,
		Inconsistent: snap.Inconsistent, EtaMs: snap.EtaMs,
	}, nil
}

// VerifyCancel 取消运行中的作业（已结束 → 409）。
func (a *CacheAPIAdapter) VerifyCancel(_ context.Context, jobID string) (*api.VerifyCancelView, error) {
	v, err := a.verifier()
	if err != nil {
		return nil, err
	}
	snap, err := v.Cancel(jobID)
	if err != nil {
		return nil, err
	}
	return &api.VerifyCancelView{
		JobID: snap.JobID, Phase: snap.Phase,
		Checked: snap.Checked, Inconsistent: snap.Inconsistent,
	}, nil
}

// verifier 返回校验器；未装配缓存管理器（无 layout）时给可判定的 SYS_NOT_BUILT。
func (a *CacheAPIAdapter) verifier() (*cache.Verifier, error) {
	if a == nil || a.Verifier == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存校验器未装配")
	}
	return a.Verifier, nil
}

// requestForPath 把虚拟路径解析成回源请求。
func (a *CacheAPIAdapter) requestForPath(ctx context.Context, path string, virtual bool) (hydrate.HydrateRequest, error) {
	if a == nil || a.Store == nil {
		return hydrate.HydrateRequest{}, model.ErrNotBuilt.WithMsg("存储未装配")
	}
	if !virtual || !strings.HasPrefix(path, "/") {
		ref, err := a.refForPath(ctx, path)
		if err != nil {
			return hydrate.HydrateRequest{}, err
		}
		entry, err := a.Store.CacheEntries().Get(ctx, ref.KeyHash)
		if err != nil {
			return hydrate.HydrateRequest{}, err
		}
		return hydrate.HydrateRequest{
			Path: path, AccountID: entry.AccountID, CloudID: entry.CloudID,
			Version: entry.Version, Size: entry.Size,
		}, nil
	}
	cp, err := model.ParseCloudPath(path)
	if err != nil {
		return hydrate.HydrateRequest{}, err
	}
	accountID := cp.Account
	if acc, accErr := a.Store.Accounts().GetByAlias(ctx, cp.Account); accErr == nil {
		accountID = acc.ID
	}
	node, err := a.Store.Nodes().GetByPath(ctx, accountID, cp.RelPath)
	if err != nil {
		return hydrate.HydrateRequest{}, err
	}
	if node.CloudID == "" || node.IsDir {
		return hydrate.HydrateRequest{}, model.E(model.CodeCloudNotFound, "路径不是可回源文件: %s", path)
	}
	size := node.Size
	if size < 0 {
		size = 0
	}
	return hydrate.HydrateRequest{
		Path: path, AccountID: accountID, CloudID: node.CloudID,
		Version: fmt.Sprintf("%d:%d", node.MtimeCloud, node.Size),
		Size:    size, CloudPath: cp,
	}, nil
}

// refForPath 把本地绝对路径解析为 (AbsPath, KeyHash)：优先 pin 映射，
// 再按缓存条目的 StorePath 反查（T-23 handler 会先 url.PathUnescape）。
func (a *CacheAPIAdapter) refForPath(ctx context.Context, path string) (pinstate.PathRef, error) {
	if a == nil || a.Store == nil {
		return pinstate.PathRef{}, model.ErrNotBuilt.WithMsg("存储未装配")
	}
	ref := pinstate.PathRef{AbsPath: path}
	if rec, err := a.Store.PinRecords().Get(ctx, path); err == nil {
		ref.KeyHash = rec.KeyHash
		return ref, nil
	}
	// 反查缓存条目：cache_entries.store_path 存的是缓存内路径，
	// 这里用 pin 映射优先；未 pin 的路径交 T-23 的虚拟路径解析处理。
	return ref, model.E(model.CodeCloudNotFound, "路径未建立占位映射: %s", path)
}

// MountsAPIAdapter 是挂载 API 的透明适配器；T-22 的真实 mount.Manager
// 注入前一律返回 SYS_NOT_BUILT（不伪装成"配置成功但挂载失败"）。
type MountsAPIAdapter struct{ Delegate api.MountsAPI }

// NewMountsAPIAdapter 构造挂载适配器。
func NewMountsAPIAdapter(delegate api.MountsAPI) *MountsAPIAdapter {
	return &MountsAPIAdapter{Delegate: delegate}
}

func (a *MountsAPIAdapter) unavailable() error {
	return model.ErrNotBuilt.WithMsg("挂载管理器未装配（本构建或本阶段不含 WinFsp 挂载）")
}

// List 实现 api.MountsAPI。
func (a *MountsAPIAdapter) List(ctx context.Context) ([]model.Mount, error) {
	if a == nil || a.Delegate == nil {
		return nil, a.unavailable()
	}
	return a.Delegate.List(ctx)
}

// Create 实现 api.MountsAPI。
func (a *MountsAPIAdapter) Create(ctx context.Context, req api.MountCreateReq) (*model.Mount, error) {
	if a == nil || a.Delegate == nil {
		return nil, a.unavailable()
	}
	return a.Delegate.Create(ctx, req)
}

// Letters 实现 api.MountsAPI。
func (a *MountsAPIAdapter) Letters(ctx context.Context) (*api.LetterView, error) {
	if a == nil || a.Delegate == nil {
		return nil, a.unavailable()
	}
	return a.Delegate.Letters(ctx)
}

// Patch 实现 api.MountsAPI。
func (a *MountsAPIAdapter) Patch(ctx context.Context, id string, req api.MountPatchReq) (*model.Mount, error) {
	if a == nil || a.Delegate == nil {
		return nil, a.unavailable()
	}
	return a.Delegate.Patch(ctx, id, req)
}

// Delete 实现 api.MountsAPI。
func (a *MountsAPIAdapter) Delete(ctx context.Context, id string, purgeCache bool) (*api.MountDeleteResult, error) {
	if a == nil || a.Delegate == nil {
		return nil, a.unavailable()
	}
	return a.Delegate.Delete(ctx, id, purgeCache)
}

// Mount 实现 api.MountsAPI。
func (a *MountsAPIAdapter) Mount(ctx context.Context, id string) (*api.TaskState, error) {
	if a == nil || a.Delegate == nil {
		return nil, a.unavailable()
	}
	return a.Delegate.Mount(ctx, id)
}

// Unmount 实现 api.MountsAPI。
func (a *MountsAPIAdapter) Unmount(ctx context.Context, id string) (*api.TaskState, error) {
	if a == nil || a.Delegate == nil {
		return nil, a.unavailable()
	}
	return a.Delegate.Unmount(ctx, id)
}

// 编译期断言：适配器必须完整满足 api 层窄接口。
var (
	_ api.CacheAPI  = (*CacheAPIAdapter)(nil)
	_ api.MountsAPI = (*MountsAPIAdapter)(nil)
)
