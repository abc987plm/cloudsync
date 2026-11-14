package model

// NodeOrigin 表示条目元数据的来源（DDL nodes.origin）。
type NodeOrigin string

// 元数据来源枚举。
const (
	// OriginCloudScan 来自云端扫描（对账/列目录）。
	OriginCloudScan NodeOrigin = "cloud_scan"
	// OriginLocalScan 来自本地扫描。
	OriginLocalScan NodeOrigin = "local_scan"
	// OriginUserAction 由用户操作产生（上传、新建目录）。
	OriginUserAction NodeOrigin = "user_action"
)

// Node 是 nodes 表的行结构（云端元数据树的唯一事实来源）。
//
// 字段与 DDL 一一对应；json tag 与 openapi FileEntry 对齐的部分是**契约**，改动需同步 openapi。
// 约定：-1 表示"未知"（size / child_count），0 表示"确实为 0"。
type Node struct {
	ID            int64      `json:"nodeId"`
	AccountID     string     `json:"-"`
	ParentID      *int64     `json:"-"`
	RelPath       string     `json:"path"`
	RelPathHash   int64      `json:"-"`
	Name          string     `json:"name"`
	NameLower     string     `json:"-"`
	NameSort      string     `json:"-"`
	LocalName     *string    `json:"localName,omitempty"`
	IsDir         bool       `json:"isDir"`
	Size          int64      `json:"size"`
	SizeKnown     bool       `json:"sizeKnown"`
	MtimeCloud    int64      `json:"mtimeCloud"`
	CtimeCloud    int64      `json:"-"`
	CloudID       string     `json:"-"`
	CloudParentID string     `json:"-"`
	HashCloud     string     `json:"hashCloud,omitempty"`
	HashAlgo      string     `json:"hashAlgo,omitempty"`
	IsReadonly    bool       `json:"readonly"`
	IsTrashed     bool       `json:"-"`
	ChildCount    int64      `json:"-"`
	DirLoadedAt   int64      `json:"-"`
	DirEtag       string     `json:"-"`
	Origin        NodeOrigin `json:"-"`
	CreatedAt     int64      `json:"createdAt"`
	UpdatedAt     int64      `json:"updatedAt"`
}

// CloudEntry 是驱动 List/Stat 返回的云端条目（驱动层的稳定契约，SDD §5.1）。
//
// 与 Node 的分工：Node 是**索引里的行**（含本地派生字段如 local_name），
// CloudEntry 是**驱动吐出来的原始元数据**（不含任何本地概念）。
type CloudEntry struct {
	Name       string `json:"name"`
	IsDir      bool   `json:"isDir"`
	Size       int64  `json:"size"`
	SizeKnown  bool   `json:"sizeKnown"`
	Mtime      int64  `json:"mtime"`
	CreatedAt  int64  `json:"createdAt"`
	CloudID    string `json:"cloudId,omitempty"`
	ParentID   string `json:"parentId,omitempty"`
	Hash       string `json:"hash,omitempty"`
	HashAlgo   string `json:"hashAlgo,omitempty"`
	IsTrashed  bool   `json:"isTrashed"`
	IsReadonly bool   `json:"readonly"`
	// RawAttrs 存驱动私有字段（baidu 的 fs_id、aliyun 的 file_id 等），上层禁止解读。
	RawAttrs map[string]string `json:"rawAttrs,omitempty"`
}

// ToNode 把云端条目转成索引行（accountID / parentID / relPath 由调用方补齐）。
func (e CloudEntry) ToNode(accountID string, parentID *int64, relPath string, now int64) Node {
	sz := e.Size
	if !e.SizeKnown {
		sz = -1
	}
	n := Node{
		AccountID:  accountID,
		ParentID:   parentID,
		RelPath:    relPath,
		Name:       e.Name,
		NameLower:  LowerASCII(e.Name),
		NameSort:   NaturalKey(e.Name),
		IsDir:      e.IsDir,
		Size:       sz,
		SizeKnown:  e.SizeKnown,
		MtimeCloud: e.Mtime,
		CtimeCloud: e.CreatedAt,
		CloudID:    e.CloudID,
		HashCloud:  e.Hash,
		HashAlgo:   e.HashAlgo,
		IsReadonly: e.IsReadonly,
		IsTrashed:  e.IsTrashed,
		ChildCount: -1,
		Origin:     OriginCloudScan,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	n.CloudParentID = e.ParentID
	return n
}

// Page 是驱动的分页请求（SDD §5.1）。
type Page struct {
	// Cursor 为空表示首页；内容不透明，由各驱动自行编码。
	Cursor string `json:"cursor"`
	// Limit 默认 200，上限 1000。
	Limit int `json:"limit"`
}

// PageDefaultLimit 是列表默认每页条数。
const PageDefaultLimit = 200

// PageMaxLimit 是列表每页条数上限。
const PageMaxLimit = 1000

// NormalizeLimit 把 Limit 钳制到 [1, PageMaxLimit]，0 → 默认值。
func (p Page) NormalizeLimit() int {
	if p.Limit <= 0 {
		return PageDefaultLimit
	}
	if p.Limit > PageMaxLimit {
		return PageMaxLimit
	}
	return p.Limit
}

// ListResult 是驱动 List 的返回。
type ListResult struct {
	Entries    []CloudEntry `json:"entries"`
	NextCursor string       `json:"nextCursor,omitempty"`
	// Total 为 -1 表示未知（多数云盘不返回精确总数）。
	Total   int64 `json:"total"`
	HasMore bool  `json:"hasMore"`
}

// DeltaCursor 是增量拉取的游标（SRS FR-34）。
//
// 不支持的驱动返回 ErrUnsupported，上层退化为周期扫描（SnapshotDelta）。
type DeltaCursor struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// DeltaBudget 限制单次增量拉取的规模，防止首轮 delta 拉全库打爆内存（增量设计 §6.6）。
type DeltaBudget struct {
	// MaxItems 默认 2000；0 表示不限（仅测试用）。
	MaxItems int `json:"maxItems"`
	// Timeout 默认 30s。
	Timeout int64 `json:"timeoutMs"`
}

// DeltaResult 是增量拉取的返回。
type DeltaResult struct {
	Added      []CloudEntry `json:"added"`
	Modified   []CloudEntry `json:"modified"`
	Removed    []string     `json:"removed"`
	NextCursor DeltaCursor  `json:"nextCursor"`
	Truncated  bool         `json:"truncated"`
}

// ByteRange 表示一个半开区间的字节范围 [Start, Start+Length)。
type ByteRange struct {
	Start  int64 `json:"start"`
	Length int64 `json:"length"`
}

// Valid 判断区间是否合法（非负且长度 > 0）。
func (r ByteRange) Valid() bool { return r.Start >= 0 && r.Length > 0 }

// End 返回区间结束位置（不含）。
func (r ByteRange) End() int64 { return r.Start + r.Length }
