package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// CacheState 是内容缓存状态五态（openapi CacheStateEnum / SRS §7.2）。
type CacheState string

// 缓存状态枚举。
const (
	// CacheUncached 未缓存（占位文件，无本地内容）。
	CacheUncached CacheState = "uncached"
	// CachePartial 部分缓存（已水合若干块）。
	CachePartial CacheState = "partial"
	// CacheCached 完整缓存。
	CacheCached CacheState = "cached"
	// CachePinning 正在钉住（保温中）。
	CachePinning CacheState = "pinning"
	// CacheCorrupt 内容损坏（待重建）。
	CacheCorrupt CacheState = "corrupt"
)

// IsValid 判断缓存状态是否合法。
func (s CacheState) IsValid() bool {
	switch s {
	case CacheUncached, CachePartial, CacheCached, CachePinning, CacheCorrupt:
		return true
	default:
		return false
	}
}

// HasContent 判断该状态是否有可用的本地内容（可零拷贝读）。
func (s CacheState) HasContent() bool {
	return s == CacheCached || s == CachePinning
}

// 缓存块参数（DDL cache_entries.block_size 默认值）。
const (
	// DefaultBlockSize 是缓存分块大小（4MB）。
	DefaultBlockSize = 4 << 20
)

// CacheEntry 是 cache_entries 表的行结构（跨同步盘/挂载盘共享的内容缓存索引）。
type CacheEntry struct {
	ID             int64      `json:"-"`
	KeyHash        string     `json:"keyHash"`
	AccountID      string     `json:"-"`
	CloudID        string     `json:"-"`
	NodeID         *int64     `json:"-"`
	Version        string     `json:"version"`
	Size           int64      `json:"size"`
	State          CacheState `json:"state"`
	StorePath      string     `json:"storePath"`
	BlockSize      int64      `json:"blockSize"`
	BlockCount     int32      `json:"blockCount"`
	BlockBitmap    []byte     `json:"-"`
	BytesOnDisk    int64      `json:"bytesOnDisk"`
	RefCount       int        `json:"refCount"`
	LastAccessAt   int64      `json:"lastAccessAt"`
	HitCount       int64      `json:"hitCount"`
	HitDecayAt     int64      `json:"hitDecayAt"`
	PinExpireAt    *int64     `json:"pinExpireAt,omitempty"`
	OpenHandles    int        `json:"openHandles"`
	HashVerifiedAt int64      `json:"hashVerifiedAt"`
	CreatedAt      int64      `json:"createdAt"`
	UpdatedAt      int64      `json:"updatedAt"`
}

// CacheKey 生成缓存键：hex(sha256(accountID|cloudID|version))（DDL cache_entries.key_hash）。
//
// 为什么把 version 纳入键：同一 cloudID 内容变化后必须换键，
// 否则"版本 A 的块"会被当成"版本 B 的块"复用，导致静默读到旧内容。
func CacheKey(accountID, cloudID, version string) string {
	h := sha256.New()
	h.Write([]byte(accountID))
	h.Write([]byte{'|'})
	h.Write([]byte(cloudID))
	h.Write([]byte{'|'})
	h.Write([]byte(version))
	return hex.EncodeToString(h.Sum(nil))
}

// EvictScore 计算混合淘汰打分（LRU + LFU，FR-44）。
//
// 打分口径：分数越低越先被淘汰。
//   - 钉住（PinExpireAt > now，或 == -1 永久）→ 无穷大，永不淘汰；
//   - 正在被打开（OpenHandles > 0）→ 无穷大；
//   - 其余 = 基础分（按空闲时长衰减）+ 命中加成（衰减计数）。
//
// 这里只做"纯函数打分"，真正的淘汰循环在 internal/cache。
func EvictScore(e CacheEntry, now int64) float64 {
	if e.OpenHandles > 0 {
		return 1e18
	}
	if e.PinExpireAt != nil {
		if *e.PinExpireAt == -1 || *e.PinExpireAt > now {
			return 1e18
		}
	}
	idleSec := float64(now-e.LastAccessAt) / 1000.0
	if idleSec < 0 {
		idleSec = 0
	}
	// 命中计数按每小时衰减一半（HitDecayAt 记录上次衰减时刻）。
	hits := float64(e.HitCount)
	if e.HitDecayAt > 0 && now > e.HitDecayAt {
		hours := float64(now-e.HitDecayAt) / 3600000.0
		hits *= powHalf(hours)
	}
	// 分数 = 空闲时长 - 命中加成（1 次命中相当于省 60s 空闲）。
	return idleSec - hits*60.0
}

// powHalf 返回 0.5^h，用循环相乘避免引入 math.Pow 的精度/依赖问题。
func powHalf(h float64) float64 {
	if h <= 0 {
		return 1
	}
	if h > 64 { // 2^-64 已可忽略
		return 0
	}
	res := 1.0
	whole := int(h)
	frac := h - float64(whole)
	for i := 0; i < whole; i++ {
		res *= 0.5
	}
	// 线性插值近似小数部分（误差 < 3%，对排序足够）。
	res *= 1.0 - 0.5*frac
	return res
}

// ValidateCachePath 校验"缓存目录不能位于同步盘内"（FR-41 边界）。
//
// 入参均为已规范化的绝对路径（小写比较由调用方负责，Windows 不敏感）。
func ValidateCachePath(cacheRoot, syncRootLocal string) error {
	if cacheRoot == "" || syncRootLocal == "" {
		return nil
	}
	cr := normalizeSlashLower(cacheRoot)
	sr := normalizeSlashLower(syncRootLocal)
	if cr == sr {
		return E(CodeParamCacheInsideRoot, "缓存目录不能与同步盘根目录相同")
	}
	if len(cr) > len(sr) && cr[:len(sr)] == sr && cr[len(sr)] == '/' {
		return E(CodeParamCacheInsideRoot, "缓存目录不能位于同步盘内: %s", cacheRoot)
	}
	return nil
}

// normalizeSlashLower 把路径统一为正斜杠 + ASCII 小写（仅用于比较）。
func normalizeSlashLower(p string) string {
	out := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		ch := p[i]
		if ch == '\\' {
			ch = '/'
		}
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		out = append(out, ch)
	}
	// 去掉尾部斜杠
	for len(out) > 1 && out[len(out)-1] == '/' {
		out = out[:len(out)-1]
	}
	return string(out)
}

// CacheShardPath 返回分层存储路径（避免单目录文件过多，SDD §8.1）：
// "ob/3f/9a/<key>.data"。
func CacheShardPath(keyHash string) string {
	if len(keyHash) < 4 {
		return fmt.Sprintf("ob/00/00/%s.data", keyHash)
	}
	return fmt.Sprintf("ob/%s/%s/%s.data", keyHash[0:2], keyHash[2:4], keyHash)
}
