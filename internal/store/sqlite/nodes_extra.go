package sqlite

// 本文件是 nodes 表的"第二组"accessor：按 cloud_id 查、软删/恢复、写入目录枚举摘要。
//
// 拆出独立文件的原因：nodes.go 已是 500 行（游标分页 + 批量 upsert），
// 再塞会撞 600 行上限；且这一组的语义（墓碑/软删）与"索引写入"是两个关注点。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// GetByCloudID 实现 store.NodeStore。
//
// 查询走 idx_nodes_cloud_id（account_id, cloud_id 部分索引），
// 因此必须带上 account_id —— 不同账号的 cloud_id 可能重号（如自建 WebDAV 用路径当 ID）。
func (s *nodeStore) GetByCloudID(ctx context.Context, accountID, cloudID string) (*model.Node, error) {
	if accountID == "" || cloudID == "" {
		return nil, store.ErrNodeNotFound
	}
	row := s.db.read.QueryRowContext(ctx,
		"SELECT "+nodeColumns+" FROM nodes WHERE account_id = ? AND cloud_id = ? LIMIT 1",
		accountID, cloudID)
	node, err := scanNode(row)
	if err != nil {
		// scanNode 把 sql.ErrNoRows 转成了 STORE_NOT_FOUND，这里换成"可 errors.Is"的哨兵，
		// 并通过包装保留原始 AppError（上层既可用 Is 判别，也能拿到错误码）。
		if errors.Is(err, sql.ErrNoRows) || model.CodeOf(err) == model.CodeStoreNotFound {
			return nil, model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
				"云端条目未索引 account=%s cloudID=%s", accountID, cloudID)
		}
		return nil, err
	}
	if node.IsTrashed {
		// 必须是"查到但已软删"的独立信号：调用方要据 size/hash 判断是删除传播还是重建。
		return node, model.Wrap(model.CodeStoreNotFound, store.ErrNodeTrashed,
			"云端条目已软删 account=%s cloudID=%s", accountID, cloudID)
	}
	return node, nil
}

// SoftDelete 实现 store.NodeStore。
//
// 目录会连带整棵子树：用 rel_path 前缀匹配（避免递归 CTE 的深度限制与额外查询）。
// 前缀匹配用 ESCAPE 处理含 '%'/'_' 的路径段，否则 "a_b" 会误删 "axb" 子树。
func (s *nodeStore) SoftDelete(ctx context.Context, id int64, deletedAt int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			accountID string
			relPath   string
			isDir     int
		)
		err := tx.QueryRowContext(ctx,
			"SELECT account_id, rel_path, is_dir FROM nodes WHERE id = ?", id).
			Scan(&accountID, &relPath, &isDir)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.Wrap(model.CodeStoreNotFound, store.ErrNodeNotFound,
					"软删失败：节点不存在 id=%d", id)
			}
			return model.Wrap(model.CodeStoreIO, err, "读取待软删节点失败")
		}

		if _, err := tx.ExecContext(ctx,
			"UPDATE nodes SET is_trashed = 1, updated_at = ? WHERE id = ?", deletedAt, id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "软删节点失败 id=%d", id)
		}
		if isDir == 0 {
			return nil
		}
		// 子树：rel_path LIKE 'relPath/%'（自身已在上面处理）。
		prefix := escapeLike(relPath) + "/%"
		if _, err := tx.ExecContext(ctx,
			`UPDATE nodes SET is_trashed = 1, updated_at = ?
			 WHERE account_id = ? AND rel_path LIKE ? ESCAPE '\' AND is_trashed = 0`,
			deletedAt, accountID, prefix); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "软删子树失败 path=%s", relPath)
		}
		return nil
	})
}

// RestoreSoftDeleted 实现 store.NodeStore。
//
// 只恢复该节点自身，不恢复子树：部分子项可能已被"删除传播"永久移除，
// 盲目恢复会造出"父目录回来了但子项缺失"的假象——由上层按需逐个恢复。
func (s *nodeStore) RestoreSoftDeleted(ctx context.Context, id int64) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"UPDATE nodes SET is_trashed = 0, updated_at = ? WHERE id = ? AND is_trashed = 1",
			nowMillis(), id)
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "恢复软删节点失败 id=%d", id)
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			// 可能不存在，也可能本来就没被删：都不算错误（幂等恢复）。
			return nil
		}
		return nil
	})
}

// UpdateChildCount 实现 store.NodeStore。
//
// child_count = -1 表示"目录未完全枚举"；0 与负数在 UI 上语义不同，
// 所以调用方必须显式传 -1 而不是 0 来表达未知。
func (s *nodeStore) UpdateChildCount(ctx context.Context, id int64, childCount int64, loadedAt int64, etag string) error {
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var etagArg any
		if etag != "" {
			etagArg = etag
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE nodes SET child_count = ?, dir_loaded_at = ?, dir_etag = ?, updated_at = ?
			 WHERE id = ?`,
			childCount, loadedAt, etagArg, nowMillis(), id); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "更新目录摘要失败 id=%d", fmt.Sprint(id))
		}
		return nil
	})
}

// UpdateChildCountByPath 实现 store.NodeStore（对账批量写目录摘要 + 子项挂父）。
//
// 全部定位走 rel_path_hash（唯一索引），不扫 rel_path 字符串；
// 每 500 条 marker 一个事务（SDD 长事务禁令）。
func (s *nodeStore) UpdateChildCountByPath(ctx context.Context, accountID string, markers []store.DirMarker) error {
	if accountID == "" {
		return model.E(model.CodeParamInvalid, "nodes: UpdateChildCountByPath 缺少 account_id")
	}
	if len(markers) == 0 {
		return nil
	}
	const batch = 500
	for start := 0; start < len(markers); start += batch {
		end := start + batch
		if end > len(markers) {
			end = len(markers)
		}
		chunk := markers[start:end]
		if err := s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
			for i := range chunk {
				m := &chunk[i]
				// 1) 子项挂父：parent_id IS NULL 的子行回填（幂等，重扫不重写）。
				//    父行不存在时子查询返回 NULL → 置回 NULL，无外键风险。
				if len(m.ChildRelPaths) > 0 {
					hashes := make([]int64, 0, len(m.ChildRelPaths))
					for _, childRel := range m.ChildRelPaths {
						hashes = append(hashes, HashNodePath(accountID, childRel))
					}
					q := `UPDATE nodes SET parent_id = (
							SELECT p.id FROM nodes p
							 WHERE p.account_id = ? AND p.rel_path_hash = ?),
							updated_at = ?
						  WHERE account_id = ? AND rel_path_hash IN (` + placeholders(len(hashes)) + `)
							AND parent_id IS NULL`
					args := make([]any, 0, 3+len(hashes)+1)
					args = append(args, accountID, HashNodePath(accountID, m.RelPath), nowMillis(), accountID)
					for _, h := range hashes {
						args = append(args, h)
					}
					if _, err := tx.ExecContext(ctx, q, args...); err != nil {
						return model.Wrap(model.CodeStoreIO, err, "回填子项父级失败 dir=%s", m.RelPath)
					}
				}
				// 2) 目录摘要。
				var etagArg any
				if m.Etag != "" {
					etagArg = m.Etag
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE nodes SET child_count = ?, dir_loaded_at = ?, dir_etag = ?, updated_at = ?
					 WHERE account_id = ? AND rel_path_hash = ?`,
					m.ChildCount, m.LoadedAt, etagArg, nowMillis(), accountID,
					HashNodePath(accountID, m.RelPath)); err != nil {
					return model.Wrap(model.CodeStoreIO, err, "批量更新目录摘要失败 dir=%s", m.RelPath)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// nowMillis 返回当前毫秒时间戳（全库统一的时间单位）。
func nowMillis() int64 { return time.Now().UnixMilli() }

// escapeLike 转义 LIKE 的通配符（配合 ESCAPE '\' 使用）。
func escapeLike(s string) string {
	out := make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '%', '_':
			out = append(out, '\\', s[i])
		default:
			out = append(out, s[i])
		}
	}
	return string(out)
}
