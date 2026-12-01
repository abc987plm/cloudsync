// batch.go：files 组批量端点（delete/move/copy/tree/search）的对外数据结构。
//
// 这些类型是 openapi 的形状（`BatchResult` / `ConfirmImpact` 的数据源 / tree 节点 /
// 搜索结果），JSON tag 必须与契约逐字一致——改字段名等于改契约。
package model

// BatchItemError 是 BatchResult.failed 的元素（openapi 的内联对象）。
type BatchItemError struct {
	Path string `json:"path"`
	Code string `json:"code"`
	Msg  string `json:"msg"`
}

// BatchResult 是 delete/move/copy 共用的批量结果（openapi BatchResult）。
//
// 粒度约定：Succeeded/Failed 的元素是**用户提交的那个 path**，不是递归展开后的条目。
// 理由：失败重试由 UI 按 failed[].path 重发；若按展开后的文件粒度，重试会重发
// 用户从未"提交过"的子路径（`a/b.txt`），语义上那是服务端自己的分解步骤。
type BatchResult struct {
	Succeeded []string         `json:"succeeded"`
	Failed    []BatchItemError `json:"failed"`
}

// EmptyBatchResult 返回已初始化切片的空结果（保证 JSON 是 [] 而不是 null）。
func EmptyBatchResult() *BatchResult {
	return &BatchResult{Succeeded: []string{}, Failed: []BatchItemError{}}
}

// MoveResult 是 POST /files/move 的响应体（BatchResult + relayTaskIds）。
//
// RelayTaskIDs 本期恒为空：跨账号移动在 relay 中转引擎建好之前被请求级拒绝
// （见增量设计 §R5.6），字段保留是为了契约形状稳定，不是"未填充的待办"。
type MoveResult struct {
	BatchResult
	RelayTaskIDs []string `json:"relayTaskIds"`
}

// EmptyMoveResult 返回形状完整的空结果（relayTaskIds 为 [] 而不是 null）。
func EmptyMoveResult() *MoveResult {
	return &MoveResult{BatchResult: *EmptyBatchResult(), RelayTaskIDs: []string{}}
}

// CopyResult 是 POST /files/copy 的响应体。
//
// Degraded 只在"无原生复制、服务端真的降级为下载→上传并成功"时为 true。
// 本期没有该降级实现，故恒为 false；无原生复制时逐条 failed（不谎报）。
type CopyResult struct {
	BatchResult
	Degraded bool `json:"degraded"`
}

// EmptyCopyResult 返回形状完整的空结果。
func EmptyCopyResult() *CopyResult {
	return &CopyResult{BatchResult: *EmptyBatchResult(), Degraded: false}
}

// MoveConflictPolicy 是 move/copy 的**批内**冲突策略（openapi conflictPolicy）。
//
// 与 model.ConflictPolicy（keep_both/local_win/cloud_win/manual，同步冲突裁决）
// 是两件事：前者管"这次移动遇到同名目标怎么办"，后者管"双端都改了留谁"。
// 因此单开类型、绝不复用，避免读者把两个语义混为一谈。
type MoveConflictPolicy string

// 批内冲突策略枚举。
const (
	// MoveConflictSkip 目标已存在时不调用驱动，直接计为成功（已是期望状态）。
	MoveConflictSkip MoveConflictPolicy = "skip"
	// MoveConflictOverwrite 目标是文件时先删后移动；目标是目录时该条失败。
	MoveConflictOverwrite MoveConflictPolicy = "overwrite"
	// MoveConflictRename 探测 `name (n).ext` 直到不冲突。
	MoveConflictRename MoveConflictPolicy = "rename"
	// MoveConflictAsk 是默认值：批量端点无法逐条交互，该条降级为失败。
	MoveConflictAsk MoveConflictPolicy = "ask"
)

// IsValid 判断策略是否合法（空串视为未指定，由调用方回落默认值）。
func (p MoveConflictPolicy) IsValid() bool {
	switch p {
	case MoveConflictSkip, MoveConflictOverwrite, MoveConflictRename, MoveConflictAsk:
		return true
	}
	return p == ""
}

// Normalize 把空串折成默认策略（ask）：契约 default=ask，前端省略字段时
// 服务端必须与显式传 ask 等价，否则"省略"会变成"跳过冲突探测"。
func (p MoveConflictPolicy) Normalize() MoveConflictPolicy {
	if p == "" {
		return MoveConflictAsk
	}
	return p
}

// TreeNode 是 GET /files/tree 的节点。
type TreeNode struct {
	// Path 是完整虚拟路径（/drive/account/relpath，段已转义），前端按 path 建树。
	Path string `json:"path"`
	Name string `json:"name"`
	// IsDir 是对 openapi tree 节点的**兼容性扩充**（契约当前未声明）。
	// depth=2 的扁平列表没有它就无法区分"空目录"与"文件"——见增量设计 §8 U1。
	IsDir bool `json:"isDir"`
	// HasChildren 对目录恒为 true（乐观）。索引的 child_count 在对账 poll 路径
	// 缺失，取 false 会让用户永远看不到可展开的目录（不可恢复的 UI 缺陷），
	// true 只多一次展开请求（展开为空即折叠）。
	HasChildren bool `json:"hasChildren"`
	// CacheState 仅当条目落在同步盘内时为真实值，盘外恒 "uncached"。
	CacheState string `json:"cacheState"`
}

// TreeResult 是 GET /files/tree 的响应体。
type TreeResult struct {
	Nodes []TreeNode `json:"nodes"`
}

// SearchItem 是搜索命中的一条（openapi FileEntry 形状）。
//
// 内嵌 Node 复用 FileEntry 的字段与 json tag；外层 Path **遮蔽**内嵌的
// RelPath（Node 的 `json:"path"`）——编码同名字段时最外层生效，因此这里输出
// 的是完整虚拟路径。这个"遮蔽"是刻意设计，改名或删字段都会破坏契约形状。
type SearchItem struct {
	Node
	Path string `json:"path"`
}

// SearchResult 是 GET /files/search 的响应体。
type SearchResult struct {
	Items      []SearchItem `json:"items"`
	Truncated  bool         `json:"truncated"`
	MaxResults int          `json:"maxResults"` // 恒等于 sqlite.SearchMaxResults()，前端禁止硬编码
}
