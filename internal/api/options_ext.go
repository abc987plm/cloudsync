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

// CacheStatus 是 GET /cache/status 的返回（openapi `CacheStatus`）。
//
// Watermark/Policy 的取值域与依据：
//   - watermark ∈ normal|near_full|full，阈值来自《开发规格文档.md》§1.3 术语「水位」：
//     「触发水位 95%、目标水位 90%」——与 cache.Config.EvictTrigger(0.95)/EvictTarget(0.90)
//     同源。计算口径：used/limit >= 95% → full，>= 90% → near_full，否则 normal；
//     limit <= 0（未装配上限）视为 normal，绝不用负数比例撒谎。
//   - policy ∈ lru|lfu|hybrid，取自缓存管理器当前生效的淘汰策略（cache.Manager.Policy()），
//     不是编一个常量：本期打分器是 recency+frequency+size 的混合打分，故是 hybrid。
type CacheStatus struct {
	Root        string              `json:"root"`
	UsedBytes   int64               `json:"usedBytes"`
	LimitBytes  int64               `json:"limitBytes"`
	Watermark   string              `json:"watermark"`
	Policy      string              `json:"policy"`
	HitRate7d   float64             `json:"hitRate7d"`
	CachedFiles int64               `json:"cachedFiles"`
	PerSyncRoot []SyncRootCacheStat `json:"perSyncRoot"`
	TopTypes    []TypeCacheStat     `json:"topTypes"`
	Largest     []LargestCacheEntry `json:"largest"`
}

// SyncRootCacheStat 是单同步盘的缓存占用摘要（openapi perSyncRoot 项：
// `{syncRootId, usedBytes, limitBytes}`）。Files 是对契约的兼容性扩充
// （契约未声明，但文件数对「大量小文件把缓存挤满」这类诊断不可替代）。
type SyncRootCacheStat struct {
	SyncRootID string `json:"syncRootId"`
	UsedBytes  int64  `json:"usedBytes"`
	LimitBytes int64  `json:"limitBytes"`
	Files      int64  `json:"files"`
}

// TypeCacheStat 是按文件类型的占用摘要（openapi topTypes 项：`{ext, bytes, count}`）。
type TypeCacheStat struct {
	Ext   string `json:"ext"`
	Bytes int64  `json:"bytes"`
	Count int64  `json:"count"`
}

// LargestCacheEntry 是最大缓存条目摘要（openapi largest 项：
// `{path, bytes, lastAccessAt}`）。LastAccessAt 拿不到时填 0（契约未要求可空，
// 0 表示未知），绝不编造时间戳。
type LargestCacheEntry struct {
	Path         string `json:"path"`
	Bytes        int64  `json:"bytes"`
	LastAccessAt int64  `json:"lastAccessAt"`
}

// SettingsEvictPreview 是 PATCH /cache/settings 200 的 evictPreview（契约 {bytes, entries}）。
//
// 与 POST /cache/evict 的 EvictPreview 刻意分开：后者是「影响面 + 候选路径」的确认载荷，
// 前者只是「变更上限后已满足的淘汰规模」，两者字段集合不同，混用会让人误以为有 Paths。
type SettingsEvictPreview struct {
	Bytes   int64 `json:"bytes"`
	Entries int64 `json:"entries"`
}

// CacheSettingsResult 是 PATCH /cache/settings 的返回。
//
// **wire 形状必须与契约一致**：`data: {used, limit, evictPreview:{bytes, entries}}`。
// 注意请求字段是 `limitBytes`、响应字段是 `limit`——契约本身如此，别「统一」掉。
//
// Root/Policy/Weights/UpdatedAt 保留为 Go 字段但 `json:"-"`：它们是内部诊断信息，
// 契约的 200 响应没有声明，输出出去就是「契约未声明的多余字段」；同时保留字段名
// 是因为既有构造方（app 适配器、api 测试桩）按名赋值，删字段会是无谓的连锁改动。
type CacheSettingsResult struct {
	Used         int64                `json:"used"`
	Limit        int64                `json:"limit"`
	EvictPreview SettingsEvictPreview `json:"evictPreview"`
	Root         string               `json:"-"`
	Policy       string               `json:"-"`
	Weights      map[string]float64   `json:"-"`
	UpdatedAt    int64                `json:"-"`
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
//
// 契约 required 只有 `cloudPath` + `driveLetter`；`accountId` 是**可选**的：
// 缺省时由 handler 从 cloudPath 的第二段推导（见 handlers_mounts.go deriveMountAccountID）。
// `fallbackLetters` 在契约里是 **array**（不是逗号分隔字符串）——DB 列存的是字符串，
// 转换只在 app 适配器一处做（mount.CreateRequest 仍是 string）。
// MountCreateReq 是 POST /mounts 的请求面。
//
// 契约 required 只有 `cloudPath` + `driveLetter`；`accountId` 是**可选**的：
// 缺省时由 handler 从 cloudPath 的第二段推导（见 handlers_mounts.go normalizeMountTarget）。
// 两处「wire 类型必须照契约走」的细节：
//   - `autoMount` 用 `*bool`：契约 default=true，而 Go 的 bool 零值是 false——
//     用 bool 会让"客户端省略该字段"被存成 false，与契约正好相反。nil = 未提供 = true。
//   - `fallbackLetters` 是 **array**（不是逗号分隔字符串）——DB 列存的是字符串，
//     转换只在 app 适配器一处做（mount.CreateRequest 仍是 string）。
//   - `cacheLimit` 用 `*int64`：契约 `default: -1`（-1 = 跟随全局上限）。
//     用 int64 会让"省略该字段"被存成 0，而 0 会读成"缓存上限为零"，
//     与契约默认值正好相反。
type MountCreateReq struct {
	AccountID       string   `json:"accountId"`
	CloudPath       string   `json:"cloudPath"`
	DriveLetter     string   `json:"driveLetter"`
	VolumeLabel     string   `json:"volumeLabel"`
	Mode            string   `json:"mode"`
	AutoMount       *bool    `json:"autoMount"`
	FallbackLetters []string `json:"fallbackLetters"`
	CacheLimit      *int64   `json:"cacheLimit"`
}

// MountPatchReq 是 PATCH /mounts/{id} 的请求面（nil 字段 = 不改）。
//
// FallbackLetters 用 `*[]string`：nil = 本次不改动回退链，显式 `[]` = 清空，
// 与 VolumeLabel/AutoMount/CacheLimit 的「nil 即不改」语义一致（否则无法表达"清空"）。
type MountPatchReq struct {
	DriveLetter     string    `json:"driveLetter,omitempty"`
	VolumeLabel     *string   `json:"volumeLabel,omitempty"`
	Mode            string    `json:"mode,omitempty"`
	AutoMount       *bool     `json:"autoMount,omitempty"`
	CacheLimit      *int64    `json:"cacheLimit,omitempty"`
	FallbackLetters *[]string `json:"fallbackLetters,omitempty"`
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

// VerifyJobView 是 POST /cache/verify 的 202 data：`{jobId}`。
type VerifyJobView struct {
	JobID string `json:"jobId"`
}

// VerifyProgressView 是 GET /cache/verify/{jobId} 的 data。
//
// **只发契约声明的四个字段**：`phase` 是自由字符串（实现给
// running/done/failed/canceled），`etaMs` 是预估剩余毫秒（0 = 未知或已结束）。
// 内部还有 total/mode 等诊断字段，但契约没声明——多发的字段就是客户端
// 不该依赖的第二份契约。
type VerifyProgressView struct {
	Phase        string `json:"phase"`
	Checked      int64  `json:"checked"`
	Inconsistent int64  `json:"inconsistent"`
	EtaMs        int64  `json:"etaMs"`
}

// VerifyCancelView 是 DELETE /cache/verify/{jobId} 的 data：`{jobId, phase, checked, inconsistent}`。
// phase 恒为 canceled（契约 enum [canceled]）；checked/inconsistent 是**取消那一刻**的计数，
// 已发现的损坏条目与其纠正动作全部保留（契约明确要求不丢弃）。
type VerifyCancelView struct {
	JobID        string `json:"jobId"`
	Phase        string `json:"phase"`
	Checked      int64  `json:"checked"`
	Inconsistent int64  `json:"inconsistent"`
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

	// 校验作业三条（M5 / FR-47）：POST 受理（202）、GET 轮询、DELETE 取消。
	VerifyStart(ctx context.Context, mode string) (*VerifyJobView, error)
	VerifyProgress(ctx context.Context, jobID string) (*VerifyProgressView, error)
	VerifyCancel(ctx context.Context, jobID string) (*VerifyCancelView, error)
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
