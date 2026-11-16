// Package delta 实现 FR-34 增量拉取的统一抽象（增量设计 §6.6/§6.6.1）。
//
// 两个实现共用一个 Source 接口，上层 reconcile 只消费 Batch，不关心数据从哪来：
//   - Provider 型：云端真 delta（如 OneDrive deltaLink），MVP 内无真实数据源，
//     由本包测试的 ProviderStubSource 做契约级验证（§6.6.2 豁免条款）；
//   - Snapshot 型：SnapshotDelta——已有的「扫描式对账」在 DeltaSource 接口下的实现名，
//     4 个 P0 驱动（阿里/百度/WebDAV/天翼）全部走这条路径。
//
// 分层约束：本包只依赖 model；对 sync 引擎的接线（游标持久化、批次消费）在 T-40/T-41。
package delta

import (
	"context"
	"errors"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// Kind 是增量源的类型（§6.6.1：Provider=云端真 delta；Snapshot=本地快照差分）。
type Kind string

// 两种增量源类型。
const (
	// KindProvider 云端提供 delta 游标（deltaLink / sync-token）。
	KindProvider Kind = "provider"
	// KindSnapshot 全量快照差分产生的"等价增量"。
	KindSnapshot Kind = "snapshot"
)

// ErrCursorExpired 表示 Provider 型游标已被云端失效（§6.6.2 分支①第 2 条语义）。
// 调用方收到后必须降级为全量扫描（Start 重开 + 全量差分），且不得重复处理已处理项。
var ErrCursorExpired = errors.New("delta: 游标已失效，需全量降级")

// 默认参数（§6.6.1 SnapshotSource 定义）。
const (
	// DefaultFullScanEvery 周期全量校验间隔（漏判兜底第 1 条）。
	DefaultFullScanEvery = 7 * 24 * time.Hour
	// DefaultFullScanEveryN 连续多少次增量后强制一次全量（与周期先到者生效）。
	DefaultFullScanEveryN = 20
)

// SyncRootRef 标识一个对账范围：某账号（某空间）下绑定的云端子树。
type SyncRootRef struct {
	// AccountID 是账号 ID（nodes 基线与 List 的命名空间）。
	AccountID string
	// SpaceID 是空间 ID（多空间驱动非空；仅语义标注，路径仍以 RootRel 为准）。
	SpaceID string
	// RootRel 是同步盘绑定的云端子树（账号内相对路径，含空间段）；"" 表示账号根。
	RootRel string
}

// Baseline 是基线条目的最小比较键（nodes 表的窄投影）。
type Baseline struct {
	// Etag 是目录指纹（dir_etag）；文件条目通常为空。
	Etag  string
	Size  int64
	Mtime int64
	Hash  string
	IsDir bool
}

// NodeIndex 是基线读取接口（nodes 表的窄投影，由 store 层适配）。
//
// 基线 = 上一次批次应用后的 nodes 状态；本包只读，基线写入由引擎在
// 应用批次时经既有 Upsert/UpdateChildCount 路径完成（T-40 接线）。
type NodeIndex interface {
	// DirEtag 返回目录当前记录的指纹；ok=false 表示从未扫描过。
	DirEtag(ctx context.Context, accountID, dirRel string) (etag string, ok bool)
	// Children 返回目录下已知子条目的基线，**键为子项名（dir 内，不含路径）**。
	// 目录不存在或从未加载时返回空 map（视为全量新增）。
	Children(ctx context.Context, accountID, dirRel string) (map[string]Baseline, error)
}

// Lister 是驱动目录枚举的窄接口（dir 为账号内相对路径，跟随分页游标）。
type Lister interface {
	List(ctx context.Context, dir string, page model.Page) (*model.ListResult, error)
}

// DirProber 返回云端目录的当前指纹（dir_etag 语义，通常由 Stat 实现）。
//
// 增量路径用它做**目录级短路**：探测值与基线一致 → 整目录跳过、不发子项请求
// （§6.6 退化路径工程保障第 1 条）。实现方可返回 nil 表示不支持探测，
// 此时增量退化为逐目录列举（正确性不变，成本升高）。
type DirProber interface {
	DirEtag(ctx context.Context, dirRel string) (etag string, err error)
}

// Cursor 是增量拉取的游标（持久化由调用方负责）。
//
// Provider 型：Value 承载 deltaLink/sync-token，其余字段未用。
// Snapshot 型：ScanEpoch/LastFullScanAt/Seq 承载 (scanEpoch, lastFullScanAt) 语义，
// Queue/Dir/LastRel 是 BFS 分页续拉的断点（Truncated 后原样传回即可续拉）。
type Cursor struct {
	Kind Kind `json:"kind"`
	// Value 是 Provider 型的 deltaLink；Snapshot 型未用。
	Value          string `json:"value,omitempty"`
	AccountID      string `json:"accountId,omitempty"`
	SpaceID        string `json:"spaceId,omitempty"`
	RootRel        string `json:"rootRel,omitempty"`
	ScanEpoch      int64  `json:"scanEpoch,omitempty"`
	LastFullScanAt int64  `json:"lastFullScanAt,omitempty"`
	// Seq 是上次全量以来完成的增量轮数（达到 fullScanEveryN 触发全量）。
	Seq int `json:"seq,omitempty"`
	// Mid 为 true 表示 Dir 指向的目录尚未扫完（Truncated 续拉断点）。
	Mid bool `json:"mid,omitempty"`
	// Queue/Dir/LastRel 是 Snapshot 型的分页续拉断点。
	Queue   []string `json:"queue,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	LastRel string   `json:"lastRel,omitempty"`
}

// Change 是一条云端变更：Rel 是相对 SyncRootRef.RootRel 的路径（含空间段），
// Entry 是云端元数据。Added/Modified 必须成对携带路径——消费面（reconcile）
// 要靠 Rel 定位基线行，单独的 CloudEntry 无法还原其目录归属。
type Change struct {
	Rel   string           `json:"rel"`
	Entry model.CloudEntry `json:"entry"`
}

// Batch 是一批变更（reconcile 消费面的唯一输入形状，§6.6.1 语义等价性表）。
type Batch struct {
	// Added 是云端新出现的条目（基线中不存在）。
	Added []Change `json:"added"`
	// Modified 是云端已变化条目（大小/mtime/哈希任一变化）。
	Modified []Change `json:"modified"`
	// Removed 是云端消失条目的相对路径（tombstone；按 FR-36 走回收站而非直删）。
	Removed []string `json:"removed"`
	// Truncated 为 true 表示预算耗尽未扫完，调用方用返回的 Cursor 续拉。
	Truncated bool `json:"truncated"`
}

// IsEmpty 判断批次是否没有任何变更。
func (b Batch) IsEmpty() bool {
	return len(b.Added) == 0 && len(b.Modified) == 0 && len(b.Removed) == 0
}

// Len 返回批次内的变更条目总数。
func (b Batch) Len() int { return len(b.Added) + len(b.Modified) + len(b.Removed) }

// Source 是增量拉取的统一接口（§6.6.1 DeltaSource）。
//
// 调用规约：
//  1. Start 一次 → 循环 Next 直到 Truncated=false；
//  2. 全部消费完后 Commit 持久化游标；中途失败可直接 Start 重开（全量降级）；
//  3. Next 的入参 Cursor 必须来自 Start 或上一次 Next 的返回值。
type Source interface {
	// Kind 返回增量源类型。
	Kind() Kind
	// Start 返回初始游标（Provider=deltaLink 首页；Snapshot=全新扫描轮次）。
	Start(ctx context.Context, root SyncRootRef) (Cursor, error)
	// Next 拉一批变化；budget 超限时返回 Truncated=true 与续拉游标。
	Next(ctx context.Context, cur Cursor, budget model.DeltaBudget) (Batch, Cursor, error)
	// Commit 提交游标（Provider 实现在此持久化 deltaLink；Snapshot 实现校验后返回，
	// nodes 基线的落盘由引擎在应用批次时完成）。
	Commit(ctx context.Context, cur Cursor) error
}

// joinRel 拼接两段相对路径（任一为空返回另一段）。
func joinRel(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "/" + b
	}
}

// budgetOf 把 model.DeltaBudget 规范化为本包使用的数值（0 值给默认）。
func budgetOf(b model.DeltaBudget) (maxItems int, timeout time.Duration) {
	maxItems = b.MaxItems
	if maxItems <= 0 {
		maxItems = 0 // 不限（仅测试与全量小库场景）
	}
	timeout = time.Duration(b.Timeout) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return maxItems, timeout
}

// withBudgetCtx 在 ctx 无 deadline 时按预算加上超时（返回的 cancel 必须调用）。
func withBudgetCtx(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if _, has := ctx.Deadline(); has || timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}
