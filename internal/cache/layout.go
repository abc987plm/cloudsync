// Package cache 实现内容缓存子系统的数据面（SDD §8 / T-18）。
//
// 分层约束：本包只依赖 internal/model 与 internal/store，不 import api/service。
// SQLite 的 cache_entries 是唯一事实源，所有写经 store 单写者。
// 时钟通过 Clock 注入，便于用压缩时钟验证 24h/30min 级的淘汰与命中率。
package cache

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// Key 是内容缓存键（SDD §8.2）。Version 变化 → 新 key → 旧条目 corrupt 交淘汰器回收，
// 绝不原地覆盖（避免正在读的句柄读到新旧混合内容）。
type Key struct {
	AccountID string
	CloudID   string // 有 cloud_id 用它；无（WebDAV）用 rel_path
	Version   string // mtime:size 或云端 etag/revision
}

// Hash 返回 hex(sha256(accountID|cloudID|version))（64 hex chars）。
func (k Key) Hash() string {
	return model.CacheKey(k.AccountID, k.CloudID, k.Version)
}

// Validate 校验键的必填字段。
func (k Key) Validate() error {
	if strings.TrimSpace(k.AccountID) == "" {
		return model.E(model.CodeParamInvalid, "缓存键的 account_id 不得为空")
	}
	if strings.TrimSpace(k.CloudID) == "" {
		return model.E(model.CodeParamInvalid, "缓存键的 cloud_id 不得为空")
	}
	return nil
}

// PathFor 返回分层存储相对路径（SDD §8.1）：objects/<key[0:2]>/<key[2:4]>/<key>.data。
// 65536 个叶子目录，单目录 ≤5000 文件（NTFS 枚举性能临界值）。
func PathFor(keyHash string) string {
	if len(keyHash) < 4 {
		return path.Join("objects", "00", "00", keyHash+".data")
	}
	return path.Join("objects", keyHash[0:2], keyHash[2:4], keyHash+".data")
}

// PartPathFor 返回部分水合（稀疏 .part）相对路径，与 .data 同目录同前缀。
func PartPathFor(keyHash string) string {
	return strings.TrimSuffix(PathFor(keyHash), ".data") + ".part"
}

// LeafDir 返回 key 所在的叶子目录相对路径（用于单目录文件数门禁）。
func LeafDir(keyHash string) string {
	if len(keyHash) < 4 {
		return path.Join("objects", "00", "00")
	}
	return path.Join("objects", keyHash[0:2], keyHash[2:4])
}

// AbsPath 把相对存储路径拼到缓存根下（统一正斜杠 → 本地路径分隔符）。
func AbsPath(root, rel string) string {
	return filepath.Join(root, filepath.FromSlash(rel))
}

// DefaultCacheRoot 返回默认缓存根（%LOCALAPPDATA%\CloudSyncDrive\cache）。
func DefaultCacheRoot() string {
	base := ""
	if v := getenvLocalAppData(); v != "" {
		base = v
	} else if v := getenvHome(); v != "" {
		base = filepath.Join(v, ".cloudsync-drive")
	} else {
		base = "."
	}
	return filepath.Join(base, "CloudSyncDrive", "cache")
}

// Layout 是缓存根目录布局的封装（纯文件系统结构，无状态写入）。
type Layout struct{ Root string }

// NewLayout 构造布局；root 为空时用默认缓存根。
func NewLayout(root string) *Layout {
	if root == "" {
		root = DefaultCacheRoot()
	}
	return &Layout{Root: filepath.Clean(root)}
}

// DataPath / PartPath / TmpDir 返回绝对路径。
func (l *Layout) DataPath(keyHash string) string { return AbsPath(l.Root, PathFor(keyHash)) }
func (l *Layout) PartPath(keyHash string) string { return AbsPath(l.Root, PartPathFor(keyHash)) }
func (l *Layout) TmpDir() string                 { return filepath.Join(l.Root, "tmp") }
func (l *Layout) LockPath() string               { return filepath.Join(l.Root, ".lock") }

// Ensure 创建 objects/、tmp/ 与 .lock，并拒绝缓存根下出现回收站目录（§8.1 P1-13 整改）。
func (l *Layout) Ensure() error {
	if err := mkdirAll(l.Root); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "创建缓存根失败: %s", l.Root)
	}
	if err := mkdirAll(l.TmpDir()); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "创建缓存临时区失败")
	}
	if err := writeFileIfAbsent(l.LockPath(), []byte("cloudsync-cache-lock\n")); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "创建缓存锁文件失败")
	}
	// 缓存根下不得有回收站目录：唯一回收站位置是同步盘内 .cloudsync-trash/（§9.5）。
	for _, name := range []string{"recycle", "recycle_bin", "trash", ".cloudsync-trash", "$RECYCLE.BIN"} {
		p := filepath.Join(l.Root, name)
		if isDir(p) {
			return model.E(model.CodeParamInvalid,
				"缓存根下不得存在回收站目录 %q（唯一回收站位置是同步盘内 .cloudsync-trash/）", name)
		}
	}
	return nil
}

// ValidateAgainstSyncRoots 校验缓存根不与任何同步盘本地路径嵌套（FR-41 边界）。
func (l *Layout) ValidateAgainstSyncRoots(syncLocalPaths []string) error {
	for _, sp := range syncLocalPaths {
		if err := model.ValidateCachePath(l.Root, sp); err != nil {
			return err
		}
	}
	return nil
}

// ShardCount 返回在当前布局下把 n 个 key 均匀分布后单目录最大文件数的上界估计（门禁⑥）。
// 每层 256 分支 → 叶子目录数 = 65536；上界 = ceil(n/65536)+1（余量 1 给哈希不均）。
func ShardCount(n int64) int64 {
	const leaves = 256 * 256
	if n <= 0 {
		return 0
	}
	q := n / leaves
	if n%leaves != 0 {
		q++
	}
	return q + 1
}

// String 便于诊断。
func (l *Layout) String() string { return fmt.Sprintf("cache.Layout{root=%s}", l.Root) }
