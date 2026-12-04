// Package sqlite 是 store.Store 的 SQLite 实现（modernc.org/sqlite，纯 Go，无需 cgo）。
//
// 并发模型（SDD §7.1 / §7.4）：
//   - 写：唯一写者 goroutine + 有界队列（容量 1024），攒批 500 或 200ms 提交一次；
//   - 读：独立连接池（min(4, NumCPU)），WAL 下读写不互斥。
//
// 为什么必须单写者：SQLite 在 WAL 下只允许一个写事务，多 goroutine 直接写会触发
// SQLITE_BUSY 重试风暴，把 1 万事件/s 的解压场景打成 IO 抖动。
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动（CGO_ENABLED=0 可用）
)

// 驱动名与连接池常量。
const (
	driverName = "sqlite"

	// writeQueueSize 是写队列容量（SDD §7.1 规定 4096，主理人本轮裁定 1024）。
	writeQueueSize = 1024
	// writeBatchMax 是单事务最多攒的写请求数。
	writeBatchMax = 500
	// writeFlushInterval 是攒批的总等待窗口（并发突发下单批的存活上限）。
	writeFlushInterval = 200 * time.Millisecond
	// writeIdleFlush 是"空闲即刷"窗口：一批等不到新请求就立刻提交，
	// 避免串行调用方吃满攒批总窗口（否则每次独立写事务固定延迟 200ms）。
	writeIdleFlush = 10 * time.Millisecond
)

// Options 是打开索引库的参数。
type Options struct {
	// Path 是 index.db 的完整路径。
	Path string
	// ReadConns 是读连接池大小；0 表示 min(4, NumCPU)。
	ReadConns int
	// Logger 可为 nil（测试场景）。
	Logger *slog.Logger
	// SkipQuickCheck 为 true 时跳过启动自检（基准测试用）。
	SkipQuickCheck bool
}

// DB 是 SQLite 版 Store 的实现。
type DB struct {
	path  string
	read  *sql.DB
	write *sql.DB
	wr    *writer
	log   *slog.Logger

	nodes          *nodeStore
	accounts       *accountStore
	syncRoot       *syncRootStore
	settings       *settingStore
	audit          *auditLogStore
	usn            *usnStore
	selfWrite      *selfWriteStore
	syncState      *syncStateStore
	conflicts      *conflictStore
	transfers      *transferStore
	chunks         *chunkStore
	spaces         *accountSpaceStore
	probes         *authProbeStore
	protocolEvents *protocolEventStore
	sources        *driverSourceStore
	cacheEntries   *cacheEntryStore
	pinRecords     *pinStore
	mounts         *mountStore
	verifyJobs     *verifyJobStore
}

// Open 打开（必要时创建）索引库，执行自检与迁移，并启动写者 goroutine。
func Open(ctx context.Context, opts Options) (*DB, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return nil, model.E(model.CodeStoreIO, "索引库路径不得为空")
	}
	if opts.ReadConns <= 0 {
		opts.ReadConns = min(4, runtime.NumCPU())
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if dir := filepath.Dir(opts.Path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, model.Wrap(model.CodeStoreIO, err, "创建索引目录失败: %s", dir)
		}
	}

	read, err := sql.Open(driverName, buildDSN(opts.Path, false))
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "打开读连接失败")
	}
	read.SetMaxOpenConns(opts.ReadConns)
	read.SetMaxIdleConns(opts.ReadConns)
	read.SetConnMaxLifetime(0)

	write, err := sql.Open(driverName, buildDSN(opts.Path, true))
	if err != nil {
		_ = read.Close()
		return nil, model.Wrap(model.CodeStoreIO, err, "打开写连接失败")
	}
	// 唯一写者：写连接池只允许 1 条连接，与 writer goroutine 一一对应。
	write.SetMaxOpenConns(1)
	write.SetMaxIdleConns(1)
	write.SetConnMaxLifetime(0)

	db := &DB{path: opts.Path, read: read, write: write, log: opts.Logger}

	if err := db.bootstrap(ctx, opts); err != nil {
		_ = read.Close()
		_ = write.Close()
		return nil, err
	}

	db.wr = newWriter(write, opts.Logger)
	db.nodes = &nodeStore{db: db}
	db.accounts = &accountStore{db: db}
	db.syncRoot = &syncRootStore{db: db}
	db.settings = &settingStore{db: db}
	db.audit = &auditLogStore{db: db}
	db.usn = &usnStore{db: db}
	db.selfWrite = &selfWriteStore{db: db}
	db.syncState = &syncStateStore{db: db}
	db.conflicts = &conflictStore{db: db}
	db.transfers = &transferStore{db: db}
	db.chunks = &chunkStore{db: db}
	db.spaces = &accountSpaceStore{db: db}
	db.probes = &authProbeStore{db: db}
	db.protocolEvents = &protocolEventStore{db: db}
	db.sources = &driverSourceStore{db: db}
	db.cacheEntries = &cacheEntryStore{db: db}
	db.pinRecords = &pinStore{db: db}
	db.mounts = &mountStore{db: db}
	db.verifyJobs = &verifyJobStore{db: db}
	return db, nil
}

// bootstrap 做启动期的版本检查、损坏自检与迁移。
func (d *DB) bootstrap(ctx context.Context, opts Options) error {
	if err := d.read.PingContext(ctx); err != nil {
		return model.Wrap(model.CodeStoreUnavailable, err, "索引库不可读")
	}
	cur, err := readUserVersion(ctx, d.read)
	if err != nil {
		return err
	}
	// 降级打开高版本库：拒绝启动，禁止任何自动降级迁移（评审 P1-15）。
	if cur > supportedUserVersion {
		msg := fmt.Sprintf("索引由更新版本的程序创建（user_version=%d，本程序支持到 %d）", cur, supportedUserVersion)
		d.log.ErrorContext(ctx, "store.db_version_too_new",
			"cur", cur, "supported", supportedUserVersion, "path", d.path)
		return model.E(model.CodeSysDBVersionTooNew, "%s", msg)
	}
	if !opts.SkipQuickCheck {
		var res string
		// quick_check 比 integrity_check 快两个数量级，足以发现截断/坏页（NFR-24）。
		if qErr := d.read.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&res); qErr != nil {
			return model.Wrap(model.CodeSysIndexCorrupt, qErr, "索引库自检失败")
		}
		if strings.TrimSpace(res) != "ok" {
			return model.E(model.CodeSysIndexCorrupt, "索引库自检未通过: %s", res)
		}
	}
	if cur < supportedUserVersion {
		from, mErr := Migrate(ctx, d.write, d.path, d.log)
		if mErr != nil {
			return mErr
		}
		d.log.InfoContext(ctx, "store.migrated", "from", from, "to", supportedUserVersion)
	}
	return nil
}

// buildDSN 拼装连接串（PRAGMA 全项目唯一来源，SDD §3.3）。
//
// 写入用 _txlock=immediate：让 BEGIN 立即取写锁，避免"读锁升级写锁"时的
// SQLITE_BUSY_SNAPSHOT（在唯一写者下几乎不会触发，但作为安全网）。
func buildDSN(path string, writeConn bool) string {
	pragmas := []string{
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
		"_pragma=busy_timeout(5000)",
		"_pragma=foreign_keys(1)",
		"_pragma=cache_size(-32768)",
		"_pragma=mmap_size(134217728)",
		"_pragma=temp_store(memory)",
		"_pragma=wal_autocheckpoint(2000)",
	}
	if writeConn {
		pragmas = append(pragmas, "_txlock=immediate")
	}
	slash := filepath.ToSlash(path)
	// 只转义对 URI 有语义的字符；盘符与中文路径保持原样可被 SQLite 接受。
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23", " ", "%20").Replace(slash)
	u := url.URL{Scheme: "file", Opaque: escaped}
	return u.String() + "?" + strings.Join(pragmas, "&")
}

// readUserVersion 读取 PRAGMA user_version。
func readUserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var v int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "读取 user_version 失败")
	}
	return v, nil
}

// Nodes 实现 store.Store。
func (d *DB) Nodes() store.NodeStore { return d.nodes }

// Accounts 实现 store.Store。
func (d *DB) Accounts() store.AccountStore { return d.accounts }

// SyncRoots 实现 store.Store。
func (d *DB) SyncRoots() store.SyncRootStore { return d.syncRoot }

// Settings 实现 store.Store。
func (d *DB) Settings() store.SettingStore { return d.settings }

// AuditLog 实现 store.Store。
func (d *DB) AuditLog() store.AuditLogStore { return d.audit }

// USNIndex 实现 store.Store。
func (d *DB) USNIndex() store.USNIndexStore { return d.usn }

// SelfWrites 实现 store.Store。
func (d *DB) SelfWrites() store.SelfWriteStore { return d.selfWrite }

// SyncStates 实现 store.Store。
func (d *DB) SyncStates() store.SyncStateStore { return d.syncState }

// Conflicts 实现 store.Store。
func (d *DB) Conflicts() store.ConflictStore { return d.conflicts }

// Transfers 实现 store.Store。
func (d *DB) Transfers() store.TransferTaskStore { return d.transfers }

// Chunks 实现 store.Store。
func (d *DB) Chunks() store.TransferChunkStore { return d.chunks }

// Spaces 实现 store.Store。
func (d *DB) Spaces() store.AccountSpaceStore { return d.spaces }

// AuthProbes 实现 store.Store。
func (d *DB) AuthProbes() store.AuthProbeStore { return d.probes }

// ProtocolEvents 实现 store.Store。
func (d *DB) ProtocolEvents() store.ProtocolEventStore { return d.protocolEvents }

// DriverSources 实现 store.Store。
func (d *DB) DriverSources() store.DriverSourceStore { return d.sources }

// CacheEntries 实现 store.Store（T-18 cache_entries 数据面）。
func (d *DB) CacheEntries() store.CacheEntryStore { return d.cacheEntries }

// PinRecords 实现 store.Store（M3 T-21 路径↔key 映射）。
func (d *DB) PinRecords() store.PinStore { return d.pinRecords }

// Mounts 实现 store.Store（表已在 0001 建好，实现供 T-22 使用）。
func (d *DB) Mounts() store.MountStore { return d.mounts }

// VerifyJobs 实现 store.Store（FR-47 校验作业断点续传，migration v9）。
func (d *DB) VerifyJobs() store.VerifyJobStore { return d.verifyJobs }

// SchemaVersion 实现 store.Store。
func (d *DB) SchemaVersion(ctx context.Context) (int, error) {
	return readUserVersion(ctx, d.read)
}

// Ping 实现 store.Store。
func (d *DB) Ping(ctx context.Context) error {
	if err := d.read.PingContext(ctx); err != nil {
		return model.Wrap(model.CodeStoreUnavailable, err, "读连接不可用")
	}
	return nil
}

// Checkpoint 执行 WAL 截断（优雅退出与 24h 维护使用）。
func (d *DB) Checkpoint(ctx context.Context) error {
	if _, err := d.write.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "WAL 检查点失败")
	}
	if _, err := d.write.ExecContext(ctx, "PRAGMA optimize"); err != nil {
		// optimize 失败不影响正确性，仅影响查询计划质量。
		d.log.WarnContext(ctx, "store.optimize_failed", "err", err.Error())
	}
	return nil
}

// Close 实现 store.Store：先停写者（把队列排干），再关连接池。
func (d *DB) Close() error {
	var errs []error
	if d.wr != nil {
		if err := d.wr.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.write != nil {
		if err := d.write.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.read != nil {
		if err := d.read.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Path 返回索引库文件路径（诊断包用）。
func (d *DB) Path() string { return d.path }
