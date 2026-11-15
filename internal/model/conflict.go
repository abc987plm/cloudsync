package model

// conflict.go：冲突记录（SDD DDL conflicts 表 / SRS FR-35）。
//
// conflicts 表在迁移 0001 就已建好（T-02）；本文件是该表的行模型与
// 状态/裁决枚举。策略本身（ConflictPolicy）定义在 syncroot.go。

// ConflictState 是冲突记录的状态。
type ConflictState string

// 冲突记录状态枚举（DDL conflicts.state）。
const (
	// ConflictOpen 待裁决（sync_state 处于 conflict 的依据）。
	ConflictOpen ConflictState = "open"
	// ConflictResolved 已裁决（resolution 已写入）。
	ConflictResolved ConflictState = "resolved"
	// ConflictIgnored 用户点了「忽略」。
	ConflictIgnored ConflictState = "ignored"
)

// ConflictResolution 是冲突的裁决结果（openapi：local_win / cloud_win /
// keep_both / ignore，SDD §12 API 64）。
type ConflictResolution string

// 裁决枚举。
const (
	// ResolveLocalWin 以本地为准（本地内容覆盖云端）。
	ResolveLocalWin ConflictResolution = "local_win"
	// ResolveCloudWin 以云端为准（云端内容覆盖本地）。
	ResolveCloudWin ConflictResolution = "cloud_win"
	// ResolveKeepBoth 维持保留两者现状（副本与原名并存）。
	ResolveKeepBoth ConflictResolution = "keep_both"
	// ResolveIgnore 忽略（条目转 ignored）。
	ResolveIgnore ConflictResolution = "ignore"
)

// IsValid 判断裁决枚举是否合法。
func (r ConflictResolution) IsValid() bool {
	return r == ResolveLocalWin || r == ResolveCloudWin ||
		r == ResolveKeepBoth || r == ResolveIgnore
}

// ConflictRecord 是 conflicts 表的行模型。
type ConflictRecord struct {
	ID         string `json:"id"`
	SyncRootID string `json:"-"`
	NodeID     int64  `json:"-"`
	RelPath    string `json:"relPath"`
	// GroupID 把同一冲突产生的多行（原名 + 副本）归为一组。
	GroupID string `json:"groupId"`

	LocalMtime int64  `json:"localMtime"`
	LocalSize  int64  `json:"localSize"`
	LocalHash  string `json:"localHash,omitempty"`
	CloudMtime int64  `json:"cloudMtime"`
	CloudSize  int64  `json:"cloudSize"`
	CloudHash  string `json:"cloudHash,omitempty"`
	BaseHash   string `json:"baseHash,omitempty"`

	// KeepCopyPath 是 keep_both 时本地副本的相对路径（空 = 无副本）。
	KeepCopyPath string `json:"keepCopyPath,omitempty"`

	Strategy   ConflictPolicy     `json:"strategy"`
	State      ConflictState      `json:"state"`
	Resolution ConflictResolution `json:"resolution,omitempty"`
	ResolvedAt int64              `json:"resolvedAt,omitempty"`
	CreatedAt  int64              `json:"createdAt"`
}
