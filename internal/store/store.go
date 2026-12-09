// Package store 定义索引与元数据存储的唯一门面（SDD §7.1）。
//
// 分层约束：
//   - store 只依赖 model；具体实现在 internal/store/sqlite（或未来的 memory）；
//   - 上层（sync / transport / api）只通过本包的接口访问数据库，
//     禁止出现 *sql.DB，从而保证"换实现只改一处"（§3.3 的可逆性论证）。
//
// 并发模型（P0 约束 §17.2）：所有写操作必须经单写者，读走独立连接池。
package store

import (
	"context"
	"errors"

	"github.com/cloudsync/drive/internal/model"
)

// 存储层哨兵错误（调用方用 errors.Is 判别，避免字符串比对）。
//
// 为什么单独定义而不是直接用 model.ErrNotFound：
// "没查到"与"查到了但已被软删"在同步语义上是两件事——
// 前者要新建本地条目，后者说明云端/本地有一侧删过，必须走删除传播而不是重建。
var (
	// ErrNodeNotFound 表示该 (account_id, cloud_id) 在索引里不存在。
	ErrNodeNotFound = errors.New("store: 节点不存在")
	// ErrNodeTrashed 表示节点存在但已被软删（is_trashed=1）。
	ErrNodeTrashed = errors.New("store: 节点已软删")
	// ErrTransferNotFound 表示传输任务不存在。
	ErrTransferNotFound = errors.New("store: 传输任务不存在")
	// ErrConcurrentModified 表示乐观并发校验失败（updated_at 已被别人改过）。
	ErrConcurrentModified = errors.New("store: 记录已被并发修改")
)

// NodePage 是一页目录枚举结果（游标分页，禁止 OFFSET）。
type NodePage struct {
	Items      []model.Node
	NextCursor string
	HasMore    bool
}

// ListQuery 是目录枚举的查询参数。
//
// ParentID 为 nil 表示账号根（对应 DDL 的 parent_id IS NULL）。
type ListQuery struct {
	AccountID string
	ParentID  *int64
	Cursor    string
	Limit     int
	// WithTotal 为 true 时额外返回精确总数（仅对 ≤2 万条目开放，FR-72）。
	WithTotal bool
}

// SearchScope 是搜索的账号范围（与 openapi /files/search 的 scope 对齐）。
type SearchScope string

// 搜索范围枚举。
const (
	// SearchScopeDir 是某目录的整棵子树（按 rel_path 前缀表达，不依赖 parent_id）。
	SearchScopeDir SearchScope = "dir"
	// SearchScopeAccount 是单账号。
	SearchScopeAccount SearchScope = "account"
	// SearchScopeAll 是跨账号。
	SearchScopeAll SearchScope = "all"
)

// NodeSearchQuery 是 nodes 表前缀搜索的参数。
type NodeSearchQuery struct {
	// Scope 决定附加条件（见 SearchScope）。
	Scope SearchScope
	// AccountID 在 Scope=All 时忽略，其余两档必填。
	AccountID string
	// ParentRelPath 是 Scope=Dir 的子树根（账号内相对路径；自身不计入结果）。
	ParentRelPath string
	// Keyword 必须已由调用方折叠为 name_lower 的形态（model.LowerASCII）。
	Keyword string
	// Limit 是"期望返回的条数"，实现内部另加 1 做截断探测。
	Limit int
}

// NodeSearchResult 是搜索的返回（Truncated 由 LIMIT+1 探测得出）。
type NodeSearchResult struct {
	Items     []model.Node
	Truncated bool
}

// NodeStore 是 nodes 表的读写接口。
type NodeStore interface {
	// Upsert 按 (account_id, rel_path_hash) 幂等写入，返回节点自增 ID。
	Upsert(ctx context.Context, n *model.Node) (int64, error)
	// UpsertBatch 在一个事务内批量写入（批量大小由实现按 500 切分）。
	UpsertBatch(ctx context.Context, nodes []model.Node) error
	// GetByID 按主键读取。
	GetByID(ctx context.Context, id int64) (*model.Node, error)
	// GetByPath 按 (account_id, rel_path) 读取。
	GetByPath(ctx context.Context, accountID, relPath string) (*model.Node, error)
	// List 游标分页枚举某个父目录下的子项。
	List(ctx context.Context, q ListQuery) (*NodePage, error)
	// CountChildren 返回某目录的直接子项数（用作 child_count 兜底）。
	CountChildren(ctx context.Context, accountID string, parentID *int64) (int64, error)
	// DeleteByID 删除单个节点（级联删除 sync_state）。
	DeleteByID(ctx context.Context, id int64) error
	// DeleteByAccount 清空某账号的全部节点（重建索引用）。
	DeleteByAccount(ctx context.Context, accountID string) (int64, error)
	// GetByCloudID 按 (account_id, cloud_id) 读取（走 idx_nodes_cloud_id）。
	//
	// 返回约定：
	//   - 不存在        → (nil, ErrNodeNotFound)
	//   - 存在但已软删  → (node, ErrNodeTrashed)，node 仍返回，便于上层读 size/hash 做墓碑比对
	//   - 存在且有效    → (node, nil)
	GetByCloudID(ctx context.Context, accountID, cloudID string) (*model.Node, error)
	// SoftDelete 软删（is_trashed=1，updated_at=deletedAt）。
	//
	// 目录会连带整棵子树一起软删（按 rel_path 前缀，同账号内），
	// 否则子项会变成"父级已删但自己还在"的孤儿，后续 List 会返回幽灵条目。
	SoftDelete(ctx context.Context, id int64, deletedAt int64) error
	// RestoreSoftDeleted 撤销软删（ConflictService 的"保留云端版本"会用到）。
	RestoreSoftDeleted(ctx context.Context, id int64) error
	// UpdateChildCount 写入目录的子项数与枚举时刻（child_count=-1 表示未完全加载）。
	UpdateChildCount(ctx context.Context, id int64, childCount int64, loadedAt int64, etag string) error
	// UpdateChildCountByPath 批量写目录摘要并回填子项 parent_id（对账专用，T-14）。
	//
	// 与逐条 UpdateChildCount 等价，但一次提交多目录：对账全量扫描 1.2 万目录
	// 若逐目录提交独立写事务，按唯一写者攒批窗口就是 1.2 万 × 200ms ≈ 40 分钟；
	// 批量后降为 O(目录数/500) 次事务。
	//
	// 每条 DirMarker 做两件事（同一事务内，保证原子）：
	//  1. 把 ChildRelPaths 列出的子项行 parent_id 回填为本目录（延迟挂父：
	//     子行落库时父行可能尚未提交，故扫描期 parent_id 留空、随标记统一回填）；
	//  2. 写目录摘要 child_count / dir_loaded_at / dir_etag。
	//
	// 调用方必须保证相关子项行已落库（先刷 nodes 批再刷标记）；按 500 条切片
	// 分事务提交（SDD 长事务禁令）。幂等：子项已有 parent_id 时不重写。
	UpdateChildCountByPath(ctx context.Context, accountID string, markers []DirMarker) error
	// Search 按 name_lower 前缀检索（GET /files/search 的数据源，M3）。
	//
	// 语义：前缀匹配（不做中缀/模糊，那需要 FTS5，留 M5）；`is_trashed=1` 的行
	// 一律不返回；排序与 List 一致（is_dir DESC, name_sort ASC, id ASC）。
	// 全仓只有 sqlite.nodeStore 一个实现，加方法不破坏任何 fake。
	Search(ctx context.Context, q NodeSearchQuery) (*NodeSearchResult, error)
}

// DirMarker 是 UpdateChildCountByPath 的单条载荷（目录摘要 + 子项挂父）。
type DirMarker struct {
	// RelPath 是目录的账号级云端相对路径（含同步盘前缀；根可为 ""）。
	RelPath string
	// ChildCount 是本次列举到的直接子项数。
	ChildCount int64
	// LoadedAt 是本轮扫描时间戳（dir_loaded_at，断点续跑的跳过依据）。
	LoadedAt int64
	// Etag 是枚举来源标识（"reconcile"/"poll"）；空串不清空旧值。
	Etag string
	// ChildRelPaths 是本次列举到的直接子项的 rel_path（挂父回填用）。
	// 空表示只写目录摘要、不动子项。
	ChildRelPaths []string
}

// AccountStore 是 accounts 表的读写接口。凭证本体不在此（见 secrets.dat）。
type AccountStore interface {
	Create(ctx context.Context, a *model.Account) error
	Get(ctx context.Context, id string) (*model.Account, error)
	GetByAlias(ctx context.Context, alias string) (*model.Account, error)
	List(ctx context.Context) ([]model.Account, error)
	// UpdateStatus 只更新状态与说明（由 AccountService.applyAccountStatus 统一调用）。
	UpdateStatus(ctx context.Context, id string, status model.AccountStatus, detail string) error
	// UpdateProtocol 更新当前生效协议与用户锁定位（T-37 双协议降级，selector 迁移后调用）。
	UpdateProtocol(ctx context.Context, id string, protocol model.ProtocolID, locked bool) error
	// UpdateCaps 写入探测后的能力快照与探测时刻。
	UpdateCaps(ctx context.Context, id string, caps *model.Capability, probedAt int64) error
	// UpdateProbeState 更新探测记账列（T-39：probe_* / captcha_* / cred_kind 等）。
	// 零值字段不覆盖（部分更新语义：只写调用方显式赋值的列）。
	UpdateProbeState(ctx context.Context, id string, p ProbeStateUpdate) error
	UpdateQuota(ctx context.Context, id string, q model.Quota) error
	// UpdateAlias 更新账号别名（改名的持久化落点；唯一性由调用方先查 GetByAlias 保证）。
	UpdateAlias(ctx context.Context, id, alias string) error
	Delete(ctx context.Context, id string) error
}

// ProbeStateUpdate 是探测记账的增量更新（T-39，authprobe.Loop 的落库面）。
//
// 用指针字段表达"该列是否要写"：nil = 保持原值。这使得探测循环可以
// 只更新发生变化的部分（如 OK 时只清计数 + 写 last_probe_ok_at），
// 避免并发探测与手动触发之间互相覆盖。
type ProbeStateUpdate struct {
	// Status 与 Detail 可选（nil = 不改状态）。
	Status *model.AccountStatus `json:"-"`
	Detail *string              `json:"-"`
	// CredKind 可选（创建后一般不变，重新授权时可能变化）。
	CredKind *model.CredentialKind `json:"-"`
	// ProbeIntervalSec 覆盖探测周期（nil = 不改；0 = 恢复默认周期）。
	ProbeIntervalSec *int `json:"-"`
	ProbeFailStreak  *int `json:"-"`
	NetFailStreak    *int `json:"-"`
	// LastProbeAt / LastProbeOKAt（Unix ms；nil = 不写）。
	LastProbeAt   *int64 `json:"-"`
	LastProbeOKAt *int64 `json:"-"`
	// CaptchaChallenges1h / CaptchaWindowStartAt（验证码窗口计数）。
	CaptchaChallenges1h  *int   `json:"-"`
	CaptchaWindowStartAt *int64 `json:"-"`
	// MembershipTier（unknown|normal|vip；nil = 不改）。
	MembershipTier *string `json:"-"`
}

// SyncRootStore 是 sync_roots 表的读写接口。
type SyncRootStore interface {
	Create(ctx context.Context, r *model.SyncRoot) error
	Get(ctx context.Context, id string) (*model.SyncRoot, error)
	List(ctx context.Context) ([]model.SyncRoot, error)
	ListByAccount(ctx context.Context, accountID string) ([]model.SyncRoot, error)
	UpdateState(ctx context.Context, id string, state model.SyncRootState, pausedBy model.PausedBy, code, detail string) error
	// UpdateDirection 修改同步方向（T-16 方向切换的落库点；校验由 API 层做）。
	UpdateDirection(ctx context.Context, id string, d model.Direction) error
	// Update 部分更新同步盘属性（nil 字段不改）。返回更新后的行，便于 API 直出。
	//
	// **不碰** state / paused_by / error_* / usn_* / last_reconcile_at —— 那些
	//
	//	是运行时状态，由 UpdateState / UpdateUSNCursor 负责；把配置更新与状态
	//
	// 更新混在一条 UPDATE 里，会让"改个排除规则"意外清掉错误信息。
	//
	// 行不存在时错误可被 errors.Is(err, ErrNodeNotFound) 识别（与 Get 同口径的
	// CodeStoreNotFound）；空更新（SyncRootUpdate{}）不写库、直接返回当前行。
	Update(ctx context.Context, id string, u model.SyncRootUpdate) (*model.SyncRoot, error)
	UpdateUSNCursor(ctx context.Context, id string, journalID uint64, cursor int64, at int64) error
	Delete(ctx context.Context, id string) error
}

// SettingStore 是 settings 表的 KV 接口（运行期设置，事务化热更新）。
type SettingStore interface {
	Get(ctx context.Context, key, scope string) (string, error)
	Set(ctx context.Context, key, scope, value string) error
	List(ctx context.Context, scope string) (map[string]string, error)
	Delete(ctx context.Context, key, scope string) error
}

// AuditLogStore 是 audit_log 表的追加/查询接口。
type AuditLogStore interface {
	Append(ctx context.Context, e *model.AuditEntry) error
	// List 按过滤条件做 keyset 分页，返回本页条目与下一页游标。
	//
	// 第 2 个返回值是 wire 形态的游标 `"<at>|<id>"`，空串 = 无更多。
	// 不分页条件 → 首页；排序固定 `at DESC, id DESC`（同毫秒靠 id 定序，
	// 否则游标会漏行/重复行）。
	List(ctx context.Context, f model.AuditFilter) ([]model.AuditEntry, string, error)
}

// USNIndexStore 是 usn_frn_index 表的读写接口（ADR-02 的 FRN 上溯索引）。
type USNIndexStore interface {
	// Upsert 批量写入 FRN 条目（同一 (volume_id, frn) 覆盖写）。
	Upsert(ctx context.Context, entries []model.USNFrnEntry) error
	// LookupByFRN 按 (volume_id, frn) 读取单条。
	LookupByFRN(ctx context.Context, volumeID, frn uint64) (*model.USNFrnEntry, error)
	// LookupChildren 返回某目录 FRN 下的直接子项（建立整目录索引时用）。
	LookupChildren(ctx context.Context, volumeID, parentFRN uint64) ([]model.USNFrnEntry, error)
	// DeleteByVolume 清理整卷（卷卸载或换盘时必须调用，否则 FRN 会串卷）。
	DeleteByVolume(ctx context.Context, volumeID uint64) (int64, error)
	// Count 返回行数（自检与容量估算）。
	Count(ctx context.Context) (int64, error)
}

// SelfWriteStore 是 self_writes 表的读写接口（ADR-02 回环抑制票据的持久化层）。
//
// 语义（SDD §4.2.2）：仅保留"未封票"与"120s 内封票"的票据；
// Suppressor 负责清理，存储层只做 CRUD。
type SelfWriteStore interface {
	// Put 批量写入票据（ID 由实现按自增主键回填）。
	Put(ctx context.Context, tickets []*model.SelfWrite) error
	// Seal 封票（写 seal_usn；票已不存在时静默成功）。
	Seal(ctx context.Context, id uint64, sealUSN int64) error
	// Delete 按 id 批量删除（票据消费/过期后的清理）。
	Delete(ctx context.Context, ids []uint64) error
	// ListAll 列出全部票据（重启恢复用；活跃票据量级 ≤ 千，全量即可）。
	ListAll(ctx context.Context) ([]model.SelfWrite, error)
}

// SyncStateStore 是 sync_state 表的读写接口（条目级同步状态，SRS §7.1/§7.2）。
//
// 语义：以 (sync_root_id, rel_path) 为业务键（同一文件在同一同步盘内唯一）；
// node_id 仅作关联展示，允许 0（对账尚未建立关联时）。
type SyncStateStore interface {
	// Upsert 按 (sync_root_id, rel_path) 幂等写入（存在则覆盖状态面字段）。
	Upsert(ctx context.Context, row *model.SyncStateRow) error
	// Get 按 (sync_root_id, rel_path) 读取；不存在返回 ErrNodeNotFound。
	Get(ctx context.Context, syncRootID, relPath string) (*model.SyncStateRow, error)
	// GetByNodeID 按 nodes.id 读取（`POST /sync-entries/{nodeId}/retry|ignore|unignore`
	// 的唯一入口：契约路径参数是 node_id，而本表主键是 (sync_root_id, rel_path)）。
	//
	// 返回约定：不存在（或 nodeID <= 0，即对账尚未建立关联的行）→ ErrNodeNotFound。
	// node_id 在库内不唯一（历史上允许 0），实现取最小 id 的那一行以保证确定性。
	GetByNodeID(ctx context.Context, nodeID int64) (*model.SyncStateRow, error)
	// CountByState 按 sync_state 分组计数（条目列表的状态徽标 `data.counts`）。
	//
	// syncRootID 为空串表示全库（跨盘累加由调用方决定；这里全库一次查完）。
	// 返回的 map 只包含**出现过**的状态；调用方负责剔除 StateUnset（"")。
	CountByState(ctx context.Context, syncRootID string) (map[model.SyncState]int64, error)
	// UpdateState 只更新状态面：sync_state + transfer_state + error 面 + updated_at。
	//
	// 这是状态机的唯一落库入口（engine 调用）；行为字段（base_*/cache_*）
	// 由传输完成回调经 Upsert 更新，两者不允许混写。
	UpdateState(ctx context.Context, syncRootID, relPath string,
		st model.SyncState, transfer model.TransferSubState,
		errorCode, errorDetail string, at int64) error
	// UpsertBatch 批量幂等写入（按 500 行切片提交，SDD 长事务禁令）。
	// 对账批量落库用（T-14）；行为与逐行 Upsert 完全一致。
	UpsertBatch(ctx context.Context, rows []model.SyncStateRow) error
	// ListByState 列举某同步盘处于指定状态的行（删除传播消费 pending_delete，
	// T-15）。按 updated_at ASC 返回（先进先出，避免饿死早到的待处理项）；
	// limit <= 0 用 500。
	ListByState(ctx context.Context, syncRootID string, st model.SyncState, limit int) ([]model.SyncStateRow, error)
	// ListPage 游标分页 + 状态筛选（T-16 验收⑤，openapi GET /sync-roots/{id}/states）。
	//
	// cursor 为上一页最后一行的 rel_path（字典序续读；空串 = 从头）；
	// status 为合法 SyncState 字符串时只返回该状态（空串 = 全部）。
	// 返回 (rows, nextCursor)：nextCursor 非空表示还有下一页（把它作为
	// 下一次调用的 cursor 即可）；行按 rel_path 字典序排列。
	ListPage(ctx context.Context, syncRootID, status, cursor string, limit int) ([]model.SyncStateRow, string, error)
	// Delete 删除单行（内置临时项的陈旧行清理，P0 十四轮）。
	Delete(ctx context.Context, syncRootID, relPath string) error
	// DeleteByRoot 清空某同步盘的全部状态行（解绑时）。
	DeleteByRoot(ctx context.Context, syncRootID string) (int64, error)
	// Count 返回行数（自检用）。
	Count(ctx context.Context) (int64, error)
}

// ConflictStore 是 conflicts 表的读写接口（T-15，SDD DDL §9 + FR-35）。
type ConflictStore interface {
	// Create 写入冲突记录（ID 为空时由实现生成）；同组多行走多次调用。
	Create(ctx context.Context, rec *model.ConflictRecord) error
	// Get 按主键读取；不存在返回 ErrNodeNotFound。
	Get(ctx context.Context, id string) (*model.ConflictRecord, error)
	// GetOpenByPath 按 (root, rel_path) 读取 open 态记录（ConflictOpen 判定依据）。
	GetOpenByPath(ctx context.Context, syncRootID, relPath string) (*model.ConflictRecord, error)
	// ListOpen 列举某同步盘的 open 态冲突（冲突列表 API 的数据源），
	// 按 created_at ASC（先进先出）。
	ListOpen(ctx context.Context, syncRootID string) ([]model.ConflictRecord, error)
	// ListPage 游标分页 + 状态筛选（`GET /conflicts`，T-41 补齐）。
	//
	// 与 ListOpen 的分工：ListOpen 是 Reconciler 的"该盘还有哪些待裁决"内部
	// 查询（硬编码 open + LIMIT 1000），ListPage 是对外的分页面（任意状态、
	// 可跨盘）。两者互不替代，ListOpen 保留不动。
	//
	// 参数：
	//   - syncRootID 空串 = 全部盘（此时 idx_conflicts_open 的前缀失效、
	//     退化为全表扫描；冲突总量是个位数~百量级，可接受）；
	//   - st 空串 = 不过滤状态（调用方通常传 open）；
	//   - cursor 是上一页最后一个元素的 `createdAt|id`（见 NextConflictCursor）；
	//   - limit <= 0 用 100，上限 1000。
	//
	// 排序固定 (created_at ASC, id ASC)，游标即基于这两个键，保证翻页不重不漏。
	ListPage(ctx context.Context, syncRootID string, st model.ConflictState,
		cursor string, limit int) ([]model.ConflictRecord, string, error)
	// CountRecent 统计某条目在 [since, now] 窗口内产生的冲突记录数
	//（24h 冲突降级的计数口径，SRS §7.1 补充规则）。
	CountRecent(ctx context.Context, syncRootID, relPath string, sinceMs, nowMs int64) (int64, error)
	// Resolve 裁决：写 resolution / resolved_at 并把 state 置为
	// resolved（ignore 裁决置 ignored）；记录不存在或不处于 open 态
	// 返回 SYS_CONFLICT_GONE 语义错误（openapi 409）。
	Resolve(ctx context.Context, id string, res model.ConflictResolution, at int64) error
	// DeleteByRoot 清空某同步盘的冲突记录（解绑时；sync_roots 外键级联兜底）。
	DeleteByRoot(ctx context.Context, syncRootID string) (int64, error)
}

// TransferQuery 是传输任务查询参数。
type TransferQuery struct {
	// AccountID 为空表示不过滤账号。
	AccountID string
	// States 为空表示不过滤状态。
	States []model.TransferState
	// Limit 为 0 用默认 100，上限 1000。
	Limit int
}

// TransferTaskStore 是 transfer_tasks 表的读写接口（单线程引擎的持久化层）。
type TransferTaskStore interface {
	// Create 写入新任务（id 已存在则返回错误，便于发现重复入队）。
	Create(ctx context.Context, t *model.TransferTask) error
	// Get 读取单个任务。
	Get(ctx context.Context, id string) (*model.TransferTask, error)
	// List 按查询条件列举（按 priority DESC, created_at ASC，即队列顺序）。
	List(ctx context.Context, q TransferQuery) ([]model.TransferTask, error)
	// NextQueued 取下一个可执行任务（state=queued 且 next_retry_at 已到）。
	//
	// 单线程引擎只在"当前空闲"时调用一次，因此不需要 SKIP LOCKED 语义。
	NextQueued(ctx context.Context, now int64) (*model.TransferTask, error)
	// MarkRunning 把任务置为 running 并写 started_at（乐观并发：要求当前非 running）。
	MarkRunning(ctx context.Context, id string, startedAt int64) error
	// SaveProgress 写入已传字节数与分片位图（断点续传的关键落盘点）。
	SaveProgress(ctx context.Context, id string, uploadedBytes int64, bitmap []byte, session string, attempt int, nextRetryAt *int64) error
	// SetState 写入终态/中间态与错误信息。
	SetState(ctx context.Context, id string, state model.TransferState, code, detail string, finishedAt int64) error
	// ResetRunningToQueued 把遗留的 running 全部降级为 queued（进程重启恢复）。
	//
	// 返回受影响行数。为什么不继续跑 running：那个 goroutine 已经随进程消失，
	// 数据库里的 running 是"幽灵状态"，不降级会让任务永远卡住。
	ResetRunningToQueued(ctx context.Context) (int64, error)
	// CountByState 返回各状态任务数（托盘/UI 的总量展示）。
	CountByState(ctx context.Context) (map[model.TransferState]int64, error)
	// Delete 删除任务（连带 transfer_chunks）。
	Delete(ctx context.Context, id string) error
}

// TransferActiveKeyStore 是 TransferTaskStore 的**可选扩展**：一次问完
// 「该账号有哪些 FileKey 正处于活动态（queued/running）」。
//
// 为什么不复用 List：List 是队列视图，带 1000 行上限且按
// `priority DESC, created_at ASC` 截断。而同步层的在途判定需要**完整集合**——
// 一旦截断，「队列里明明有任务」就会被看成「队列里没有」，进而触发
// taskFor 的「陈旧活动态自愈」重复入队。2026-12-10 线上实测：
// 11,313 个文件被重复入队成 297,544 条 queued（单文件最多 33 条，跨 26 轮），
// 正是这个截断造成的（详见 CONTRACT-DELTA #38）。
//
// 做成可选接口而不是加进 TransferTaskStore：避免所有既有实现/测试假存储
// 被一次性打散（未实现时 transport 退回旧的 List 路径，语义不变）。
type TransferActiveKeyStore interface {
	// ActiveFileKeys 返回该账号活动态任务的**全部** FileKey（去重、忽略空键）。
	ActiveFileKeys(ctx context.Context, accountID string) ([]string, error)
}

// TransferChunkStore 是 transfer_chunks 表的读写接口。
type TransferChunkStore interface {
	// PutChunks 批量写入分片明细（按 (task_id, part_no) 覆盖写）。
	PutChunks(ctx context.Context, chunks []model.Chunk) error
	// ListChunks 按 part_no 升序返回任务的全部分片。
	ListChunks(ctx context.Context, taskID string) ([]model.Chunk, error)
	// UpdateChunk 更新单个分片状态（done 时写 etag）。
	UpdateChunk(ctx context.Context, taskID string, partNo int32, state, etag string, attempts int, now int64) error
	// CountByState 返回某任务各状态的分片数。
	CountByState(ctx context.Context, taskID string) (map[string]int64, error)
}

// AccountSpaceStore 是 account_spaces 表的读写接口（T-35 多空间元数据的唯一事实来源）。
//
// path_segment 的账号内唯一性由 DDL 的 idx_spaces_segment 唯一索引兜底；
// 段冲突在写入层返回参数错误（上层无需提前查重也可安全调用）。
type AccountSpaceStore interface {
	// Upsert 按 (account_id, space_id) 幂等写入。
	Upsert(ctx context.Context, sp *model.AccountSpace) error
	// Get 按 (account_id, space_id) 读取；不存在返回 CodeStoreNotFound。
	Get(ctx context.Context, accountID, spaceID string) (*model.AccountSpace, error)
	// GetBySegment 按虚拟路径第 3 段反查空间（区分"空间根 vs 普通目录"的判定源）。
	GetBySegment(ctx context.Context, accountID, pathSegment string) (*model.AccountSpace, error)
	// List 列举某账号的全部空间（按 space_id 排序）。
	List(ctx context.Context, accountID string) ([]model.AccountSpace, error)
	// DeleteByAccount 清空某账号的空间元数据（账号删除时外键级联兜底）。
	DeleteByAccount(ctx context.Context, accountID string) (int64, error)
	// Count 返回总行数（自检与迁移验证用）。
	Count(ctx context.Context) (int64, error)
}

// AuthProbeStore 是 auth_probes 表的追加/查询接口（SessionCookie 型驱动的探测记账）。
//
// 保留 7 天（model.ProbeRetention），由调用方（app.checkpoint，每 6h）调 PruneBefore；
// 记录只含 verdict 与错误面，绝不含凭证内容（FR-17 脱敏边界）。
type AuthProbeStore interface {
	// Append 追加一行探测记录（ID 回填自增主键）。
	Append(ctx context.Context, r *model.AuthProbeRecord) error
	// ListRecent 返回某账号在 [sinceMs, +∞) 的记录，按 at DESC；limit<=0 用 100，上限 1000。
	ListRecent(ctx context.Context, accountID string, sinceMs, limit int64) ([]model.AuthProbeRecord, error)
	// PruneBefore 删除 beforeMs 之前的记录，返回删除行数。
	PruneBefore(ctx context.Context, beforeMs int64) (int64, error)
	// Count 返回总行数。
	Count(ctx context.Context) (int64, error)
}

// ProtocolEventStore 是 protocol_events 表的追加/查询接口（T-37，FR-1B 切换审计）。
//
// 追加型审计表：只有 Append 与查询，没有 Update/Delete（审计语义）；
// 行随账号删除级联清理。行只含协议标识与原因码，绝不含凭证（FR-17）。
type ProtocolEventStore interface {
	// Append 追加一行迁移审计（ID 回填自增主键）。
	Append(ctx context.Context, ev *model.ProtocolEvent) error
	// ListRecent 返回某账号在 [sinceMs, +∞) 的审计行，按 at DESC；limit<=0 用 100，上限 1000。
	ListRecent(ctx context.Context, accountID string, sinceMs, limit int64) ([]model.ProtocolEvent, error)
	// Count 返回总行数（自检用）。
	Count(ctx context.Context) (int64, error)
}

// DriverSourceStore 是 driver_sources 表的读写接口（驱动来源与许可证，CI/UI 双读）。
//
// 不加外键：TierOptional 驱动在安装前可能不在 drives 表中。
type DriverSourceStore interface {
	// Upsert 按 drive_id 覆盖写。
	Upsert(ctx context.Context, src *model.DriverSource) error
	// Get 按 drive_id 读取；不存在返回 CodeStoreNotFound。
	Get(ctx context.Context, driveID string) (*model.DriverSource, error)
	// List 列举全部驱动来源（按 drive_id 排序）。
	List(ctx context.Context) ([]model.DriverSource, error)
	// ListByTier 按分级列举（idx_sources_tier 命中）。
	ListByTier(ctx context.Context, tier string) ([]model.DriverSource, error)
	// Count 返回总行数。
	Count(ctx context.Context) (int64, error)
}

// CacheEntryStore 是 cache_entries 表的读写接口（T-18 内容缓存数据面，SDD §8 / FR-47/48）。
// 所有写经单写者；读走独立连接池。时间戳单位统一为 UnixMilli。
type CacheEntryStore interface {
	// Upsert 按 key_hash 幂等写入（存在则覆盖非计数面字段）。
	// 计数面（hit_count/open_handles/ref_count）用专用方法改，避免读改写丢失更新。
	Upsert(ctx context.Context, e *model.CacheEntry) error
	// Get 按 key_hash 读取；不存在返回 ErrNodeNotFound。
	Get(ctx context.Context, keyHash string) (*model.CacheEntry, error)
	// ListEvictCandidates SQL 粗筛淘汰候选（SDD §8.3）：
	// state IN ('cached','partial') AND open_handles=0 AND 未 pin 或已过期
	// AND last_access_at < cutoffMs（最近 1h 访问过的绝不淘汰），按 last_access_at ASC。
	ListEvictCandidates(ctx context.Context, cutoffMs int64, limit int) ([]model.CacheEntry, error)
	// AdjustHandles 原子增减 open_handles（可负），返回调整后的值。
	AdjustHandles(ctx context.Context, keyHash string, delta int) (int, error)
	// RecordAccess 记录一次访问：写 last_access_at / hit_count(×1000) / hit_decay_at。
	RecordAccess(ctx context.Context, keyHash string, atMs, hitCountMilli, hitDecayMs int64) error
	// SetPin 设置/清除 pin_expire_at（nil = 清除）。
	SetPin(ctx context.Context, keyHash string, expireAtMs *int64, atMs int64) error
	// MarkEvicted 淘汰落库：state=uncached, bytes_on_disk=0, block_bitmap=NULL；
	// 同事务清 sync_state 的 cache_state/cached_bytes（SDD §8.3 步骤 d）。
	MarkEvicted(ctx context.Context, keyHash string, atMs int64) error
	// MarkVersionCorrupt 版本失效：旧 key 置 state=corrupt, ref_count=0（FR-48）。
	MarkVersionCorrupt(ctx context.Context, keyHash string, atMs int64) error
	// SumBytesOnDisk 返回 SUM(bytes_on_disk) WHERE state IN ('cached','partial')。
	SumBytesOnDisk(ctx context.Context) (int64, error)
	// SumBytesByAccountPath 汇总**某账号内某个相对路径子树**的已缓存字节
	// （openapi `Mount.cacheUsed` 的数据源）。
	//
	// 口径（三条都必须一致，否则 UI 上的数字与真实占用对不上）：
	//   - 只统计 state IN ('cached','partial')：占位（uncached）没有本地内容、
	//     corrupt 的内容不可用，都不算占用；与 SumBytesOnDisk 同口径。
	//   - relPathPrefix == ""（账号根）→ 该账号**全部**条目；
	//     否则只算 rel_path 等于该前缀或以 "prefix/" 开头的节点 —— 前缀匹配必须
	//     转义 % _ \ 三个字符，否则目录名里的 % 会成为通配符（误把别的前缀算进来）。
	//   - cache_entries.node_id 允许为 NULL（nodes 行被删时 ON DELETE SET NULL）：
	//     这类行**没有路径信息**，无法判断是否落在子树内，因此只计入账号根口径，
	//     绝不猜。代价是"子树合计"可能略小于"账号合计"，这是诚实的下界。
	SumBytesByAccountPath(ctx context.Context, accountID, relPathPrefix string) (int64, error)
	// Count 返回行数（自检）。
	Count(ctx context.Context) (int64, error)
	// Delete 删除一行（一致性校验发现损坏时用）。
	Delete(ctx context.Context, keyHash string) error

	// ListForVerify 按 id 键集分页列出「有本地内容」的条目，供 cache/verify 逐条校验：
	// state IN ('cached','partial','pinning') AND open_handles=0，ORDER BY id ASC。
	//
	// 为什么用键集（id > afterID）而不是 OFFSET：校验是长跑作业，期间会有条目被
	// 淘汰/新增；OFFSET 分页在翻页时会把行整体挪位，导致**漏扫或重扫**，而 id 键集
	// 单调向前，永远不会回头也不会跳过未扫的行。
	//
	// total 只在 afterID==0 时返回满足条件的总行数（后续页返回 0）：ETA 需要总数，
	// 但每页都跑一次 COUNT 等于把全表数 N 遍。
	ListForVerify(ctx context.Context, afterID int64, limit int) (items []model.CacheEntry, total int64, err error)

	// MarkCorruptDropped 把条目判为内容损坏并清空其数据面记账：
	// state='corrupt', bytes_on_disk=0, block_count=0, block_bitmap=NULL, ref_count=0，
	// 同事务把 sync_state 的 cache_state='uncached'、cached_bytes=0（与 MarkEvicted 同款清理）。
	//
	// 与 MarkVersionCorrupt 的区别：后者只做「版本失效」标记，内容仍占盘、ref_count 归零
	// 交淘汰器回收；本方法用于 FR-47 校验发现**内容本身不可用**（文件缺失/截断/不可读）的场景，
	// 磁盘内容随即被删，所以占用记账必须同时归零，否则 usedBytes 会永远虚高。
	MarkCorruptDropped(ctx context.Context, keyHash string, atMs int64) error
}

// PinStore 是 placeholder_pin 表的读写接口（M3 T-21）。
//
// 为什么独立于 CacheEntryStore：CfAPI 的 pin 以本地文件路径为键，
// cache_entries 的 pin 以 key_hash 为键；切换引擎时必须能双向映射。
// 时间口径：PinExpireAt = 0 未钉住 / -1 永久 / >0 Unix 毫秒。
type PinStore interface {
	// Upsert 按 file_path 幂等写入映射与到期时间。
	Upsert(ctx context.Context, rec *model.PinRecord) error
	// Get 按文件路径读取；不存在返回 CodeStoreNotFound 语义错误。
	Get(ctx context.Context, filePath string) (*model.PinRecord, error)
	// ListPinned 返回当前有效钉住（永久或到期时刻 > nowMs）的全部行；
	// 没有记录时返回空切片而非 nil。
	ListPinned(ctx context.Context, nowMs int64) ([]model.PinRecord, error)
	// Delete 删除映射（unpin）；不存在时静默成功。
	Delete(ctx context.Context, filePath string) error
}

// MountStore 是 mounts 表的读写接口（表建于 0001_init.sql:277，实现属 T-22）。
type MountStore interface {
	// Upsert 按 id 幂等写入配置与状态。
	Upsert(ctx context.Context, m *model.Mount) error
	// Get 按 id 读取；不存在返回 CodeStoreNotFound 语义错误。
	Get(ctx context.Context, id string) (*model.Mount, error)
	// List 返回全部挂载配置（按 created_at, id 排序）；空表返回空切片。
	List(ctx context.Context) ([]model.Mount, error)
	// UpdateState 只改运行态与错误面（卸载保留配置，不删行）。
	UpdateState(ctx context.Context, id string, state model.MountState, errorCode string,
		lastOnlineAtMs, atMs int64) error
	// Delete 删除配置行（仅在用户显式删除挂载时进行）。
	Delete(ctx context.Context, id string) error
}

// VerifyJobStore 是 verify_jobs 表的读写接口（FR-47 校验作业「落表 + 断点续传」，migration v9）。
//
// 作业进度是**唯一事实源**：进程重启后从这里恢复作业，而不是把它当成"可重跑的一次性扫描"。
// 时间口径统一 Unix 毫秒，0 = 未知/未结束。
type VerifyJobStore interface {
	// CreateVerifyJob 幂等写入一行（同 job_id 覆盖进度与阶段），受理新作业时调用。
	CreateVerifyJob(ctx context.Context, j *model.VerifyJob) error
	// GetVerifyJob 按 job_id 读取；不存在返回 ErrNodeNotFound（与其它 Get* 同口径，
	// 调用方 errors.Is 判别后翻译成端点契约要求的 CLOUD_NOT_FOUND）。
	GetVerifyJob(ctx context.Context, jobID string) (*model.VerifyJob, error)
	// UpdateVerifyJobProgress 落一页的进度（**每页一次，不是每条一次**）：
	// cursor/checked/inconsistent/total 以及本次写入时刻 atMs。
	UpdateVerifyJobProgress(ctx context.Context, jobID string, cursor, checked, inconsistent, total, atMs int64) error
	// FinishVerifyJob 置阶段；finishedAtMs = 0 表示非终态（续传回到 running），
	// 终态（done/failed/canceled/interrupted）传入结束时刻。
	FinishVerifyJob(ctx context.Context, jobID, phase string, finishedAtMs int64) error
	// ListUnfinishedVerifyJobs 返回 phase='running' 的作业，按 started_at 倒序（最新在前）；
	// limit <= 0 表示不限制。启动恢复据此把「running」一律改判 interrupted，
	// 并只自动续传最近若干个。
	ListUnfinishedVerifyJobs(ctx context.Context, limit int) ([]model.VerifyJob, error)
}

// Store 是索引存储的聚合根：一个实例对应一个 index.db。
type Store interface {
	// UpsertDrive 写入/更新驱动注册镜像（drives 表；账号行的外键目标）。
	UpsertDrive(ctx context.Context, driveID, name, implVersion string, caps model.Capability) error
	Nodes() NodeStore
	Accounts() AccountStore
	SyncRoots() SyncRootStore
	Settings() SettingStore
	AuditLog() AuditLogStore
	USNIndex() USNIndexStore
	SelfWrites() SelfWriteStore
	SyncStates() SyncStateStore
	Conflicts() ConflictStore
	Transfers() TransferTaskStore
	Chunks() TransferChunkStore
	Spaces() AccountSpaceStore
	AuthProbes() AuthProbeStore
	ProtocolEvents() ProtocolEventStore
	DriverSources() DriverSourceStore
	CacheEntries() CacheEntryStore
	// PinRecords 返回 placeholder_pin 映射表（M3 T-21）。
	PinRecords() PinStore
	// Mounts 返回 mounts 表（T-22 挂载实现的持久化面）。
	Mounts() MountStore
	// VerifyJobs 返回 verify_jobs 表（FR-47 校验作业断点续传的持久化面）。
	VerifyJobs() VerifyJobStore
	// SchemaVersion 返回当前库的 PRAGMA user_version。
	SchemaVersion(ctx context.Context) (int, error)
	// Ping 检查读写连通性（健康检查用）。
	Ping(ctx context.Context) error
	// Close 关闭写队列与连接池（幂等）。
	Close() error
}
