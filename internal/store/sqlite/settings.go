package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// scopeGlobal 是全局设置的默认作用域。
const scopeGlobal = "global"

// settingStore 实现 store.SettingStore。
//
// DDL 把 key 作为主键、scope 作为描述列，因此 key 本身必须全局唯一，
// 约定写法：scope 前缀进 key（如 "sync.defaultConcurrency"、"account:<id>.concurrency"），
// scope 列只用于按作用域批量读取。
type settingStore struct{ db *DB }

// Get 实现 store.SettingStore。
func (s *settingStore) Get(ctx context.Context, key, scope string) (string, error) {
	if scope == "" {
		scope = scopeGlobal
	}
	var value string
	err := s.db.read.QueryRowContext(ctx,
		"SELECT value FROM settings WHERE key = ? AND scope = ? LIMIT 1", key, scope).Scan(&value)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", model.E(model.CodeStoreNotFound, "设置项不存在: %s", key)
		}
		return "", model.Wrap(model.CodeStoreIO, err, "读取设置失败: %s", key)
	}
	return value, nil
}

// Set 实现 store.SettingStore。
func (s *settingStore) Set(ctx context.Context, key, scope, value string) error {
	if key == "" {
		return model.E(model.CodeParamInvalid, "设置键不得为空")
	}
	if scope == "" {
		scope = scopeGlobal
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, scope, updated_at)
			VALUES (?,?,?,?)
			ON CONFLICT (key) DO UPDATE SET value=excluded.value, scope=excluded.scope,
			updated_at=excluded.updated_at`, key, value, scope, time.Now().UnixMilli())
		if err != nil {
			return model.Wrap(model.CodeStoreIO, err, "写入设置失败: %s", key)
		}
		return nil
	})
}

// List 实现 store.SettingStore。
func (s *settingStore) List(ctx context.Context, scope string) (map[string]string, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if scope == "" {
		rows, err = s.db.read.QueryContext(ctx, "SELECT key, value FROM settings")
	} else {
		rows, err = s.db.read.QueryContext(ctx,
			"SELECT key, value FROM settings WHERE scope = ?", scope)
	}
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "列出设置失败")
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]string, 16)
	for rows.Next() {
		var k, v string
		if scanErr := rows.Scan(&k, &v); scanErr != nil {
			return nil, model.Wrap(model.CodeStoreIO, scanErr, "读取设置行失败")
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "遍历设置失败")
	}
	return out, nil
}

// Delete 实现 store.SettingStore。
func (s *settingStore) Delete(ctx context.Context, key, scope string) error {
	if scope == "" {
		scope = scopeGlobal
	}
	return s.db.wr.do(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM settings WHERE key = ? AND scope = ?", key, scope); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "删除设置失败: %s", key)
		}
		return nil
	})
}

// 编译期断言。
var _ store.SettingStore = (*settingStore)(nil)
