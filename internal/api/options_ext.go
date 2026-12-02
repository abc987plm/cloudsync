// SPDX-License-Identifier: AGPL-3.0-or-later
// options_ext.go —— M3 缓存/挂载 API 的注入面（T-20a）。
//
// 分层约束：本文件只依赖 model 与值类型，不 import internal/cache / internal/mount /
// internal/winfs（与 handlers_catalog.go:15-21 同款）。生产实现由 app/api_adapters.go
// 注入；本批只加注入面，14 条路由属 T-23，不在此注册。
package api

import (
	"context"

	"github.com/cloudsync/drive/internal/model"
)

// CacheStatus 是 GET /cache/status 的返回（model 包目前无此类型，故定义在 api 值类型面）。
type CacheStatus struct {
	Root        string              `json:"root"`
	UsedBytes   int64               `json:"usedBytes"`
	LimitBytes  int64               `json:"limitBytes"`
	HitRate7d   float64             `json:"hitRate7d"`
	CachedFiles int64               `json:"cachedFiles"`
	PerSyncRoot []SyncRootCacheStat `json:"perSyncRoot"`
	TopTypes    []TypeCacheStat     `json:"topTypes"`
	Largest     []LargestCacheEntry `json:"largest"`
}

// SyncRootCacheStat 是单同步盘的缓存占用摘要。
type SyncRootCacheStat struct {
	SyncRootID string `json:"syncRootId"`
	Bytes      int64  `json:"bytes"`
	Files      int64  `json:"files"`
}

// TypeCacheStat 是按文件类型的占用摘要。
type TypeCacheStat struct {
	Ext   string `json:"ext"`
	Bytes int64  `json:"bytes"`
}

// LargestCacheEntry 是最大缓存条目摘要。
type LargestCacheEntry struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// CacheSettingsResult 是 PATCH /cache/settings 的返回。
type CacheSettingsResult struct {
	Root      string             `json:"root"`
	Limit     int64              `json:"limit"`
	Policy    string             `json:"policy"`
	Weights   map[string]float64 `json:"weights"`
	UpdatedAt int64              `json:"updatedAt"`
}

// EvictPreview 是 POST /cache/evict 的影响面预览（确认令牌载荷来源）。
type EvictPreview struct {
	Scope      string   `json:"scope"`
	Value      string   `json:"value"`
	Candidates int64    `json:"candidates"`
	Bytes      int64    `json:"bytes"`
	Paths      []string `json:"paths"`
}

// EvictResult 是一次淘汰执行结果。
type EvictResult struct {
	Evicted    int64 `json:"evicted"`
	FreedBytes int64 `json:"freedBytes"`
	Skipped    int64 `json:"skipped"`
}

// TaskState 是 hydrate/mount 异步任务的通用状态面。
type TaskState struct {
	TaskID   string `json:"taskId"`
	State    string `json:"state"`
	Progress int64  `json:"progress"`
	Size     int64  `json:"size"`
	Error    string `json:"error,omitempty"`
}

// ReleaseResult 是 POST /cache/release（脱水）的返回。
type ReleaseResult struct {
	Paths      []string `json:"paths"`
	FreedBytes int64    `json:"freedBytes"`
	Failed     []string `json:"failed,omitempty"`
}

// PinResult 是 POST /cache/pins 的批量返回。
type PinResult struct {
	Pinned []string `json:"pinned"`
	Failed []string `json:"failed,omitempty"`
}

// MountCreateReq 是 POST /mounts 的请求面（T-22 实现、T-23 接线）。
type MountCreateReq struct {
	AccountID       string `json:"accountId"`
	CloudPath       string `json:"cloudPath"`
	DriveLetter     string `json:"driveLetter"`
	VolumeLabel     string `json:"volumeLabel"`
	Mode            string `json:"mode"`
	AutoMount       bool   `json:"autoMount"`
	FallbackLetters string `json:"fallbackLetters"`
	CacheLimit      int64  `json:"cacheLimit"`
}

// MountPatchReq 是 PATCH /mounts/{id} 的请求面。
type MountPatchReq struct {
	DriveLetter string  `json:"driveLetter,omitempty"`
	VolumeLabel *string `json:"volumeLabel,omitempty"`
	Mode        string  `json:"mode,omitempty"`
	AutoMount   *bool   `json:"autoMount,omitempty"`
	CacheLimit  *int64  `json:"cacheLimit,omitempty"`
}

// MountDeleteResult 是 DELETE /mounts/{id} 的返回。
type MountDeleteResult struct {
	ReleasedLetter string `json:"releasedLetter"`
	PurgeCache     bool   `json:"purgeCache"`
}

// LetterView 是 GET /mounts/letters 的返回；空集合必须 [] 不能 nil。
type LetterView struct {
	Used      []string `json:"used"`
	Available []string `json:"available"`
}

// CacheAPI 是 T-23 handlers_cache 的后端窄接口。
type CacheAPI interface {
	Status(ctx context.Context) (*CacheStatus, error)
	UpdateSettings(ctx context.Context, root string, limit int64, policy string,
		weights map[string]float64) (*CacheSettingsResult, error)
	EvictPreview(ctx context.Context, scope, value string) (*EvictPreview, error)
	Evict(ctx context.Context, scope, value, confirmToken string) (*EvictResult, error)
	Hydrate(ctx context.Context, path string) (*TaskState, error)
	Release(ctx context.Context, paths []string) (*ReleaseResult, error)
	Pin(ctx context.Context, paths []string, expireAtMs int64) (*PinResult, error)
	Unpin(ctx context.Context, path string) (int64, error)
}

// MountsAPI 是 T-23 handlers_mounts 的后端窄接口。
type MountsAPI interface {
	List(ctx context.Context) ([]model.Mount, error)
	Create(ctx context.Context, req MountCreateReq) (*model.Mount, error)
	Letters(ctx context.Context) (*LetterView, error)
	Patch(ctx context.Context, id string, req MountPatchReq) (*model.Mount, error)
	Delete(ctx context.Context, id string, purgeCache bool) (*MountDeleteResult, error)
	Mount(ctx context.Context, id string) (*TaskState, error)
	Unmount(ctx context.Context, id string) (*TaskState, error)
}
