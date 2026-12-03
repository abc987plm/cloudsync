// SPDX-License-Identifier: AGPL-3.0-or-later
// cacheentries.go —— cache_entries 表的实现（T-18，SDD §8 / FR-47/48）。
//
// 所有写经 db.wr 单写者；读走 db.read 连接池。时间戳单位统一为 UnixMilli。
// 计数面字段（hit_count / open_handles / ref_count）不通过 Upsert 改，
// 一律走专用原子方法，避免"读改写"丢失并发更新（§17.2）。
package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// cacheEntryStore 实现 store.CacheEntryStore。
type cacheEntryStore struct{ db *DB }

// 读侧列清单（与 model.CacheEntry 字段一一对应）。
const cacheEntryCols = `id, key_hash, account_id, COALESCE(cloud_id,''), node_id,
	version, size, state, store_path, block_size, block_count,
	block_bitmap, bytes_on_disk, ref_count, last_access_at, hit_count,
	hit_decay_at, pin_expire_at, open_handles, hash_verified_at, created_at, updated_at`

// Upsert 按 key_hash 幂等写入。
func (s *cacheEntryStore) Upsert(ctx context.Context, e *model.CacheEntry) error {
	if e == nil || e.KeyHash == "" {
		return model.E(model.CodeParamInvalid, "缓存条目的 key_hash 不得为空")
	}
	if e.CreatedAt == 0 || e.UpdatedAt == 0 {
		return model.E(model.CodeParamInvalid, "缓存条目的 created_at/updated_at 不得为 0")
	}
	if !e.State.IsValid() {
		return model.E(model.CodeParamInvalid, "缓存状态未登记: %q", e.State)
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO cache_entries
			(key_hash, account_id, cloud_id, node_id, version, size, state, store_path,
			 block_size, block_count, block_bitmap, bytes_on_disk, ref_count, last_access_at,
			 hit_count, hit_decay_at, pin_expire_at, open_handles, hash_verified_at,
			 created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(key_hash) DO UPDATE SET
			 account_id=excluded.account_id, cloud_id=excluded.cloud_id, node_id=excluded.node_id,
			 version=excluded.version, size=excluded.size, state=excluded.state,
			 store_path=excluded.store_path, block_size=excluded.block_size,
			 block_count=excluded.block_count, block_bitmap=excluded.block_bitmap,
			 bytes_on_disk=excluded.bytes_on_disk, last_access_at=excluded.last_access_at,
			 hit_decay_at=excluded.hit_decay_at, pin_expire_at=excluded.pin_expire_at,
			 hash_verified_at=excluded.hash_verified_at, updated_at=excluded.updated_at`,
			e.KeyHash, e.AccountID, nullString(e.CloudID), nullableInt64(e.NodeID),
			e.Version, e.Size, string(e.State), e.StorePath,
			e.BlockSize, e.BlockCount, e.BlockBitmap, e.BytesOnDisk, e.RefCount,
			e.LastAccessAt, e.HitCount, e.HitDecayAt, nullableInt64(e.PinExpireAt),
			e.OpenHandles, e.HashVerifiedAt, e.CreatedAt, e.UpdatedAt)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入缓存条目失败: %s", e.KeyHash)
		}
		return nil
	})
}

// Get 按 key_hash 读取。
func (s *cacheEntryStore) Get(ctx context.Context, keyHash string) (*model.CacheEntry, error) {
	row := s.db.read.QueryRowContext(ctx, `SELECT `+cacheEntryCols+` FROM cache_entries WHERE key_hash=?`, keyHash)
	e, err := scanCacheEntry(row)
	if err == sql.ErrNoRows {
		return nil, model.E(model.CodeStoreNotFound, "缓存条目不存在: %s", keyHash)
	}
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "读取缓存条目失败: %s", keyHash)
	}
	return e, nil
}

// ListEvictCandidates SQL 粗筛（SDD §8.3，LIMIT 2000 避免全表打分）。
func (s *cacheEntryStore) ListEvictCandidates(ctx context.Context, cutoffMs int64, limit int) ([]model.CacheEntry, error) {
	if limit <= 0 || limit > 2000 {
		limit = 2000
	}
	nowMs := nowMillis()
	rows, err := s.db.read.QueryContext(ctx, `SELECT `+cacheEntryCols+` FROM cache_entries
		WHERE state IN ('cached','partial') AND open_handles=0
		  AND (pin_expire_at IS NULL OR pin_expire_at < ?)
		  AND last_access_at < ?
		ORDER BY last_access_at ASC LIMIT ?`, nowMs, cutoffMs, limit)
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "查询淘汰候选失败")
	}
	defer rows.Close()
	out := make([]model.CacheEntry, 0)
	for rows.Next() {
		e, scanErr := scanCacheEntry(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// AdjustHandles 原子增减 open_handles，返回调整后的值（不允许为负）。
func (s *cacheEntryStore) AdjustHandles(ctx context.Context, keyHash string, delta int) (int, error) {
	var after int
	err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var cur int
		if err := tx.QueryRowContext(ctx,
			`SELECT open_handles FROM cache_entries WHERE key_hash=?`, keyHash).Scan(&cur); err != nil {
			if err == sql.ErrNoRows {
				return model.E(model.CodeStoreNotFound, "缓存条目不存在: %s", keyHash)
			}
			return model.Wrap(model.CodeStoreIO, err, "读取 open_handles 失败")
		}
		next := cur + delta
		if next < 0 {
			next = 0
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE cache_entries SET open_handles=?, updated_at=? WHERE key_hash=?`,
			next, nowMillis(), keyHash); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新 open_handles 失败")
		}
		after = next
		return nil
	})
	return after, err
}

// RecordAccess 记录访问（命中记账，惰性与 DB 同步由 stats flusher 调用）。
func (s *cacheEntryStore) RecordAccess(ctx context.Context, keyHash string, atMs, hitCountMilli, hitDecayMs int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE cache_entries
			SET last_access_at=?, hit_count=?, hit_decay_at=?, updated_at=? WHERE key_hash=?`,
			atMs, hitCountMilli, hitDecayMs, nowMillis(), keyHash)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "记录缓存访问失败")
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return model.E(model.CodeStoreNotFound, "缓存条目不存在: %s", keyHash)
		}
		return nil
	})
}

// SetPin 设置/清除 pin_expire_at。
func (s *cacheEntryStore) SetPin(ctx context.Context, keyHash string, expireAtMs *int64, atMs int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE cache_entries SET pin_expire_at=?, updated_at=? WHERE key_hash=?`,
			nullableInt64(expireAtMs), atMs, keyHash)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "设置 pin 失败")
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return model.E(model.CodeStoreNotFound, "缓存条目不存在: %s", keyHash)
		}
		return nil
	})
}

// MarkEvicted 淘汰落库，同事务清 sync_state 的缓存面（SDD §8.3 步骤 c/d）。
func (s *cacheEntryStore) MarkEvicted(ctx context.Context, keyHash string, atMs int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var nodeID sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT node_id FROM cache_entries WHERE key_hash=?`, keyHash).Scan(&nodeID); err != nil {
			if err == sql.ErrNoRows {
				return model.E(model.CodeStoreNotFound, "缓存条目不存在: %s", keyHash)
			}
			return model.Wrap(model.CodeStoreIO, err, "淘汰前读取 node_id 失败")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cache_entries SET
			state='uncached', bytes_on_disk=0, block_bitmap=NULL, block_count=0,
			open_handles=0, updated_at=? WHERE key_hash=?`, atMs, keyHash); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "淘汰落库失败")
		}
		if nodeID.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET cache_state='uncached', cached_bytes=0, updated_at=?
				WHERE node_id=?`, atMs, nodeID.Int64); err != nil {
				return model.Wrap(model.CodeStoreIO, err, "清理 sync_state 缓存面失败")
			}
		}
		return nil
	})
}

// MarkVersionCorrupt 版本失效（FR-48）：旧 key 置 corrupt + ref_count=0，交淘汰器回收。
func (s *cacheEntryStore) MarkVersionCorrupt(ctx context.Context, keyHash string, atMs int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cache_entries SET state='corrupt', ref_count=0, updated_at=?
			WHERE key_hash=?`, atMs, keyHash)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "标记缓存版本失效失败")
		}
		return nil
	})
}

// SumBytesOnDisk 返回缓存实际占用（cached/partial 的 bytes_on_disk 之和）。
func (s *cacheEntryStore) SumBytesOnDisk(ctx context.Context) (int64, error) {
	var sum sql.NullInt64
	if err := s.db.read.QueryRowContext(ctx,
		`SELECT SUM(bytes_on_disk) FROM cache_entries WHERE state IN ('cached','partial')`).Scan(&sum); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计缓存占用失败")
	}
	if !sum.Valid {
		return 0, nil
	}
	return sum.Int64, nil
}

// SumBytesByAccountPath 汇总某账号内某个相对路径子树的已缓存字节
// （openapi `Mount.cacheUsed` 的数据源；口径见 store.CacheEntryStore 的接口注释）。
//
// 为什么必须 JOIN nodes：cache_entries 没有路径列，相对路径在 nodes.rel_path；
// 挂载盘只声明「账号 + 账号内相对路径」，所以要按 nodes.rel_path 前缀收敛。
//
// node_id 为 NULL 的行（nodes 行被删，ON DELETE SET NULL）没有路径信息，
// 前缀口径下**不计入**（只进账号根口径）——猜它属于哪个子树比少算更糟。
func (s *cacheEntryStore) SumBytesByAccountPath(ctx context.Context, accountID, relPathPrefix string) (int64, error) {
	if accountID == "" {
		return 0, model.E(model.CodeParamInvalid, "汇总缓存占用需要 account_id")
	}
	prefix := strings.Trim(relPathPrefix, "/")
	var sum sql.NullInt64
	if prefix == "" {
		if err := s.db.read.QueryRowContext(ctx,
			`SELECT SUM(bytes_on_disk) FROM cache_entries
			 WHERE account_id=? AND state IN ('cached','partial')`, accountID).Scan(&sum); err != nil {
			return 0, model.Wrap(model.CodeStoreIO, err, "汇总账号缓存占用失败: %s", accountID)
		}
	} else {
		// 前缀匹配：等于前缀本身（该目录节点）或以 "prefix/" 开头（其子树）。
		// LIKE 必须带 ESCAPE：目录名里的 % / _ 不能当通配符（同 pins 双解码那类
		// "路径里的特殊字符"缺陷，在存储层就先堵住）。
		pattern := escapeLike(prefix) + "/%"
		if err := s.db.read.QueryRowContext(ctx,
			`SELECT SUM(ce.bytes_on_disk) FROM cache_entries ce
			 JOIN nodes n ON n.id = ce.node_id
			 WHERE ce.account_id=? AND ce.state IN ('cached','partial')
			   AND (n.rel_path=? OR n.rel_path LIKE ? ESCAPE '\')`,
			accountID, prefix, pattern).Scan(&sum); err != nil {
			return 0, model.Wrap(model.CodeStoreIO, err, "汇总路径缓存占用失败: %s", relPathPrefix)
		}
	}
	if !sum.Valid {
		return 0, nil
	}
	return sum.Int64, nil
}

// escapeLike（见 nodes_extra.go:196）转义 LIKE 的 % _ \ 三个特殊字符，
// 与本文件的前缀匹配共用同一实现——不要在第二处再写一遍。

// ListForVerify 按 id 键集分页列出「有本地内容」的条目（FR-47 校验作业的数据源）。
//
// 三条口径（改了就会漏扫或扫到不该动的行）：
//   - state IN ('cached','partial','pinning')：只有这三态有本地文件可比；uncached
//     本来就没内容、corrupt 已被判死，再校验一次只是浪费 I/O。
//   - open_handles=0：正在被读的条目并发改 state 会打架，留给下一轮校验。
//   - afterID 键集分页：见接口注释（OFFSET 会因并发增删而漏扫/重扫）。
func (s *cacheEntryStore) ListForVerify(ctx context.Context, afterID int64, limit int) ([]model.CacheEntry, int64, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	var total int64
	if afterID == 0 {
		if err := s.db.read.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM cache_entries
			 WHERE state IN ('cached','partial','pinning') AND open_handles=0`).Scan(&total); err != nil {
			return nil, 0, model.Wrap(model.CodeStoreIO, err, "统计待校验缓存条目失败")
		}
	}
	rows, err := s.db.read.QueryContext(ctx, `SELECT `+cacheEntryCols+` FROM cache_entries
		WHERE id > ? AND state IN ('cached','partial','pinning') AND open_handles=0
		ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, total, model.Wrap(model.CodeStoreIO, err, "查询待校验缓存条目失败")
	}
	defer rows.Close()
	out := make([]model.CacheEntry, 0, limit)
	for rows.Next() {
		e, scanErr := scanCacheEntry(rows)
		if scanErr != nil {
			return nil, total, scanErr
		}
		out = append(out, *e)
	}
	return out, total, rows.Err()
}

// MarkCorruptDropped 判死一条内容并同步清空记账（FR-47 校验的纠正动作）。
func (s *cacheEntryStore) MarkCorruptDropped(ctx context.Context, keyHash string, atMs int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var nodeID sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT node_id FROM cache_entries WHERE key_hash=?`, keyHash).Scan(&nodeID); err != nil {
			if err == sql.ErrNoRows {
				return model.E(model.CodeStoreNotFound, "缓存条目不存在: %s", keyHash)
			}
			return model.Wrap(model.CodeStoreIO, err, "校验纠错前读取 node_id 失败")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cache_entries SET
			state='corrupt', bytes_on_disk=0, block_count=0, block_bitmap=NULL,
			ref_count=0, open_handles=0, updated_at=? WHERE key_hash=?`, atMs, keyHash); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "标记缓存内容损坏失败")
		}
		if nodeID.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET cache_state='uncached', cached_bytes=0, updated_at=?
				WHERE node_id=?`, atMs, nodeID.Int64); err != nil {
				return model.Wrap(model.CodeStoreIO, err, "清理 sync_state 缓存面失败")
			}
		}
		return nil
	})
}

// Count 返回行数。
func (s *cacheEntryStore) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM cache_entries`).Scan(&n); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "统计缓存条目失败")
	}
	return n, nil
}

// Delete 删除一行。
func (s *cacheEntryStore) Delete(ctx context.Context, keyHash string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM cache_entries WHERE key_hash=?`, keyHash)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除缓存条目失败")
		}
		return nil
	})
}

// nullString 把空串转成 NULL（cloud_id 可选的语义）。
func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// scanCacheEntry 从 *sql.Row 或 *sql.Rows 扫描（两者都实现 Scan）。
type cacheScanner interface {
	Scan(dest ...any) error
}

func scanCacheEntry(row cacheScanner) (*model.CacheEntry, error) {
	var e model.CacheEntry
	var cloudID sql.NullString
	var nodeID, pinExpire sql.NullInt64
	var blockBitmap []byte
	var state string
	err := row.Scan(&e.ID, &e.KeyHash, &e.AccountID, &cloudID, &nodeID,
		&e.Version, &e.Size, &state, &e.StorePath, &e.BlockSize, &e.BlockCount,
		&blockBitmap, &e.BytesOnDisk, &e.RefCount, &e.LastAccessAt, &e.HitCount,
		&e.HitDecayAt, &pinExpire, &e.OpenHandles, &e.HashVerifiedAt, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, err
	}
	e.CloudID = cloudID.String
	if nodeID.Valid {
		v := nodeID.Int64
		e.NodeID = &v
	}
	if pinExpire.Valid {
		v := pinExpire.Int64
		e.PinExpireAt = &v
	}
	e.BlockBitmap = blockBitmap
	e.State = model.CacheState(state)
	return &e, nil
}
