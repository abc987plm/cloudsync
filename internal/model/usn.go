package model

// USNFrnEntry 是 usn_frn_index 表的一行（ADR-02：FRN → (parent, name) 上溯索引）。
//
// 为什么需要这张表：Windows 的 USN 日志只给出 FRN（文件引用号），
// 而一次重命名会把"父目录 FRN + 新名字"记在同一批事件里；
// 只知道子项 FRN 时无法拼出完整路径。把 FRN→(parent_frn, name) 建成索引后，
// 从任意深度向上 walk 即可还原 rel_path，且每层都是 O(1) 主键查询。
//
// 生命周期：由 USN 消费者（M2 的 sync 包）增量维护；
// 卷句柄失效（卷卸载/换盘）时必须整表按 volume_id 清理，否则会串到别的卷。
type USNFrnEntry struct {
	// FRN 是文件引用号（卷内唯一）。
	FRN uint64 `json:"frn"`
	// VolumeID 是卷序列号（跨卷隔离，主键第一列）。
	VolumeID uint64 `json:"volumeId"`
	// ParentFRN 是父目录的 FRN；根目录的父 FRN 等于自身。
	ParentFRN uint64 `json:"parentFrn"`
	// Name 是该 FRN 对应的文件名（不含路径）。
	Name string `json:"name"`
	// IsDir 表示是否为目录。
	IsDir bool `json:"isDir"`
	// UpdatedUSN 是最后一次更新该行的 USN，用于"忽略更旧事件"的幂等保护。
	UpdatedUSN int64 `json:"updatedUsn"`
}
