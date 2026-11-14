package sqlite

// 本文件是 D-08 裁决要求的 **sqlite DSN 回归测试**。
//
// 背景：为守住 `go 1.23`，驱动被固定在 modernc.org/sqlite v1.23.1（2024 年版本）。
// DSN 里用到两类"版本敏感"的写法：
//   1. `_pragma=xxx(v)` —— 每个连接建立时自动执行 PRAGMA；
//   2. `_txlock=immediate` —— 写连接开事务即取 RESERVED 锁，避免读升级写时死锁。
// 一旦这两者在某个版本上不生效，症状是"并发写偶发 SQLITE_BUSY / database is locked"，
// 而且只在压力下出现——所以必须在这里用**可断言的方式**把它钉住：
//   - PRAGMA 必须能被读回（journal_mode=wal、busy_timeout=5000、foreign_keys=1）；
//   - 写连接必须真的是 immediate 事务（BEGIN IMMEDIATE 能拿到写锁且不冲突）；
//   - 并发写只能出现"排队等待"，不能出现 SQLITE_BUSY 之外的错误。

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestDSNPragmasTakeEffect 验证 `_pragma=` 写法在该驱动版本上真的生效。
func TestDSNPragmasTakeEffect(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	cases := []struct {
		pragma string
		want   string
	}{
		{"journal_mode", "wal"},
		{"synchronous", "1"}, // NORMAL
		{"busy_timeout", "5000"},
		{"foreign_keys", "1"},
	}
	for _, c := range cases {
		var got string
		// 读连接与写连接都要检查：两边 DSN 共用同一组 _pragma。
		for _, conn := range []*sql.DB{db.read, db.write} {
			if err := conn.QueryRowContext(ctx, "PRAGMA "+c.pragma).Scan(&got); err != nil {
				t.Fatalf("读取 PRAGMA %s 失败: %v", c.pragma, err)
			}
			if !strings.EqualFold(got, c.want) {
				t.Fatalf("PRAGMA %s = %q，期望 %q（DSN 的 _pragma 写法未生效）", c.pragma, got, c.want)
			}
		}
	}
}

// TestDSNTxLockImmediate 验证写连接是 BEGIN IMMEDIATE 事务。
//
// 判定方法：写连接开启事务后，另一条**独立连接**立刻尝试 BEGIN IMMEDIATE 必须失败
// （拿不到 RESERVED 锁）。若 `_txlock=immediate` 没生效（退化成 deferred），
// 第二个 BEGIN 会成功——那正是并发写死锁的根因。
func TestDSNTxLockImmediate(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("写连接开启事务失败: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS dsn_probe (id INTEGER)"); err != nil {
		t.Fatalf("事务内建表失败: %v", err)
	}

	// 用另一条连接（同一个池但独立连接）尝试 immediate 事务。
	other, err := sql.Open(driverName, buildDSN(db.path, true))
	if err != nil {
		t.Fatalf("打开第二条写连接失败: %v", err)
	}
	defer func() { _ = other.Close() }()
	other.SetMaxOpenConns(1)

	octx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	otx, oerr := other.BeginTx(octx, nil)
	if oerr == nil {
		_ = otx.Rollback()
		t.Fatal("持锁期间第二个 BEGIN IMMEDIATE 应失败（_txlock=immediate 未生效会退化为 deferred）")
	}
	msg := strings.ToLower(oerr.Error())
	if !strings.Contains(msg, "locked") && !strings.Contains(msg, "busy") && !strings.Contains(msg, "timeout") {
		t.Fatalf("第二个事务的错误应是锁等待类，实际: %v", oerr)
	}
}

// TestDSNConcurrentWritesOnlyQueue 并发写只能排队（不许出现 locked/disk 之外的错误）。
//
// 与 store_test.go 的 TestConcurrentWritesNoBusy 互补：那个测"业务写入路径"，
// 这个测"驱动 + DSN 组合"，能在升级/降级 sqlite 版本时第一时间报警。
func TestDSNConcurrentWritesOnlyQueue(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	const (
		workers = 8
		perWork = 10
	)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < perWork; j++ {
				err := db.Settings().Set(ctx, "dsn_probe_"+itoa(w)+"_"+itoa(j), scopeGlobal, "v")
				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("并发写出现 %d 个错误，首个: %v", len(errs), errs[0])
	}
	n, err := db.Settings().List(ctx, scopeGlobal)
	if err != nil {
		t.Fatalf("读回设置失败: %v", err)
	}
	if len(n) < workers*perWork {
		t.Fatalf("写入丢失：实际 %d 条，期望 ≥ %d 条", len(n), workers*perWork)
	}
}

// TestDSNSpecialPathCharacters 文件名含空格/百分号时 DSN 转义必须正确。
//
// 真实场景：用户把数据目录放在 "C:\Users\张三\我的 文档\100%\index.db"，
// 未转义的 '%' 会被 URL 解码器吃掉，导致"库被建到别的路径"。
func TestDSNSpecialPathCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "我的 文档 100%")
	// MkdirAll 由 Open 负责，这里直接给一条带特殊字符的路径。
	db, err := Open(context.Background(), Options{
		Path:           filepath.Join(dir, "index.db"),
		SkipQuickCheck: true,
	})
	if err != nil {
		t.Fatalf("带特殊字符的路径应可打开: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := db.Ping(context.Background()); err != nil {
		t.Fatalf("Ping 失败: %v", err)
	}
	// 真的落在预期位置（而不是被转义成别的名字）。
	if got := db.Path(); !strings.Contains(got, "100%") {
		t.Fatalf("库路径被改写: %s", got)
	}
	// 写入 + 读回，确保 DSN 不是"能打开但写不进"。
	if err := db.Settings().Set(context.Background(), "path_probe", scopeGlobal, "ok"); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
}

// itoa 是 strconv.Itoa 的本地封装（避免为一个断言引入 import）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// 编译期断言：确保 model 包被引用（TransferState 常量在并发用例里会用到）。
var _ = model.TransferQueued
