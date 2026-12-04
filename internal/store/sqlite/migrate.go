package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// supportedUserVersion 是本程序内置的最高迁移版本。
//
// v1：初版全量 schema（T-02/T-05）。
// v2：sync_state 业务键修正（T-13：node_id 允许 0、唯一键改 (sync_root_id, rel_path)）。
// v3：conflicts 路径索引（T-15：ConflictOpen 判定按 (root, rel_path, state) 精确查）。
// v4：sync_state 路径索引（T-16：状态列表游标分页，全量/筛选两形态都走索引）。
// v5：驱动矩阵扩展（T-35：drives/accounts 加列、nodes/sync_roots/mounts/transfer_tasks
//
//	加 space_id 冗余列、account_spaces/auth_probes/driver_sources 三新表、
//	空间索引 + root 回填；全部 ADD/CREATE/UPDATE，无表重建）。
//
// v6：protocol_events 切换审计表（T-37：双协议降级/恢复的时间线证据，FR-1B）。
// v7：nodes 搜索索引（M3 GET /files/search：idx_nodes_name 的最左前缀是 parent_id，
// 服务不了按 name_lower 的跨目录前缀检索，故新增 idx_nodes_search(name_lower)）。
// v8：placeholder_pin 映射表（M3 T-21：CfAPI 的 pin 挂在文件路径上，
// cache_entries.pin_expire_at 挂在 key_hash 上；切换引擎时双向核对必须能按路径定位 key）。
// mounts 表已在 0001_init.sql:277 存在，v8 不重复建表（T-22 直接填实现即可）。
// v9：verify_jobs 校验作业进度表（M5 FR-47：作业状态落表、重启可查、从 cursor 断点续传；
// 此前作业只在内存，重启即丢、GET 404）。
const supportedUserVersion = 9

// migrationFS 内嵌全部迁移脚本（规则 1：脚本内嵌，文件名单调递增）。
//
//go:embed migrations/*.sql
var migrationFS embed.FS

// SupportedUserVersion 返回本程序支持的数据库 schema 版本（诊断包与 /system/info 使用）。
func SupportedUserVersion() int { return supportedUserVersion }

// Migrate 把库从当前 user_version 迁移到 supportedUserVersion。
//
// 规则（SDD §7.5）：
//  1. 用 PRAGMA user_version 记录版本，不额外建 migrations 表（避免鸡生蛋）；
//  2. 每个迁移在**单个事务**内执行，失败回滚；
//  3. 迁移前自动备份 index.db → index.db.bak.v{old}（保留最近 2 个）；
//  4. 只允许向前兼容的 DDL（新增表/列/索引）。
//
// 返回迁移前的版本号。
func Migrate(ctx context.Context, db *sql.DB, dbPath string, log *slog.Logger) (int, error) {
	if log == nil {
		log = slog.Default()
	}
	var cur int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&cur); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "读取 user_version 失败")
	}
	if cur > supportedUserVersion {
		return cur, model.E(model.CodeSysDBVersionTooNew,
			"索引版本 %d 高于本程序支持的 %d", cur, supportedUserVersion)
	}
	if cur == supportedUserVersion {
		return cur, nil
	}
	from := cur
	files, err := migrationFiles()
	if err != nil {
		return from, err
	}
	for _, f := range files {
		v, ok := versionOf(f)
		if !ok {
			return from, model.E(model.CodeSysDBMigrationFailed, "迁移文件名不合规: %s", f)
		}
		if v <= cur {
			continue
		}
		if v != cur+1 {
			return from, model.E(model.CodeSysDBMigrationFailed,
				"迁移版本不连续：当前 %d，遇到 %s", cur, f)
		}
		// 迁移前备份（只对已有数据的库做，空库没必要留垃圾）。
		if cur > 0 && dbPath != "" {
			if bErr := backupDB(dbPath, cur); bErr != nil {
				return from, model.Wrap(model.CodeSysDBMigrationFailed, bErr, "迁移前备份失败")
			}
		}
		if err := applyMigration(ctx, db, f, v); err != nil {
			return from, err
		}
		log.InfoContext(ctx, "store.migration_applied", "file", f, "version", v)
		cur = v
	}
	return from, nil
}

// migrationFiles 返回按版本升序排列的迁移文件名（不含目录）。
func migrationFiles() ([]string, error) {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, model.Wrap(model.CodeSysDBMigrationFailed, err, "读取内嵌迁移目录失败")
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, model.E(model.CodeSysDBMigrationFailed, "没有任何内嵌迁移脚本")
	}
	return names, nil
}

// versionOf 从 "0001_init.sql" 解析出版本号 1。
func versionOf(name string) (int, bool) {
	if len(name) < 4 {
		return 0, false
	}
	v := 0
	for i := 0; i < 4; i++ {
		ch := name[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		v = v*10 + int(ch-'0')
	}
	return v, v > 0
}

// applyMigration 在单事务内执行一个迁移脚本并推进 user_version。
func applyMigration(ctx context.Context, db *sql.DB, name string, version int) error {
	raw, err := migrationFS.ReadFile("migrations/" + name)
	if err != nil {
		return model.Wrap(model.CodeSysDBMigrationFailed, err, "读取迁移脚本失败: %s", name)
	}
	stmts := splitStatements(string(raw))
	if len(stmts) == 0 {
		return model.E(model.CodeSysDBMigrationFailed, "迁移脚本没有可执行语句: %s", name)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return model.Wrap(model.CodeSysDBMigrationFailed, err, "开启迁移事务失败")
	}
	for i, stmt := range stmts {
		if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
			_ = tx.Rollback()
			return model.Wrap(model.CodeSysDBMigrationFailed, execErr,
				"迁移 %s 第 %d 条语句失败", name, i+1)
		}
	}
	// user_version 只能用字面量（PRAGMA 不接受参数绑定），version 来自内嵌文件名，无注入风险。
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		_ = tx.Rollback()
		return model.Wrap(model.CodeSysDBMigrationFailed, err, "设置 user_version 失败")
	}
	if err := tx.Commit(); err != nil {
		return model.Wrap(model.CodeSysDBMigrationFailed, err, "提交迁移事务失败")
	}
	return nil
}

// splitStatements 把 SQL 脚本切成单条语句。
//
// 为什么要自己切：modernc 的 Exec 对多语句的支持随版本变化，且"部分执行成功"
// 会让迁移处于半个状态。切分后逐条执行 + 单事务，语义最确定。
// 解析规则：跳过 "--" 行注释；单引号内的 ';' 不算分隔符；空语句丢弃。
func splitStatements(script string) []string {
	var (
		out     []string
		cur     strings.Builder
		inQuote bool
	)
	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(script); i++ {
		ch := script[i]
		if !inQuote && ch == '-' && i+1 < len(script) && script[i+1] == '-' {
			// 跳到行尾
			for i < len(script) && script[i] != '\n' {
				i++
			}
			cur.WriteByte('\n')
			continue
		}
		if ch == '\'' {
			inQuote = !inQuote
			cur.WriteByte(ch)
			continue
		}
		if ch == ';' && !inQuote {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return out
}

// backupDB 把 index.db 复制为 index.db.bak.v{old}，并只保留最近 2 个备份。
func backupDB(dbPath string, oldVersion int) error {
	src, err := os.Open(dbPath)
	if err != nil {
		return fmt.Errorf("打开索引库失败: %w", err)
	}
	defer func() { _ = src.Close() }()
	dstPath := fmt.Sprintf("%s.bak.v%d", dbPath, oldVersion)
	dst, err := os.Create(dstPath)
	if err != nil {
		return fmt.Errorf("创建备份失败: %w", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return fmt.Errorf("复制备份失败: %w", err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("关闭备份文件失败: %w", err)
	}
	pruneBackups(dbPath, 2)
	return nil
}

// pruneBackups 只保留最近 keep 个 index.db.bak.v* 备份。
func pruneBackups(dbPath string, keep int) {
	dir := filepath.Dir(dbPath)
	base := filepath.Base(dbPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		name string
		mod  int64
	}
	items := make([]item, 0, 4)
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), base+".bak.v") {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil {
			continue
		}
		items = append(items, item{name: e.Name(), mod: info.ModTime().UnixNano()})
	}
	if len(items) <= keep {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod > items[j].mod })
	for i := keep; i < len(items); i++ {
		_ = os.Remove(filepath.Join(dir, items[i].name)) // 清理失败不影响主流程
	}
}
