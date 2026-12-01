//go:build heavy

package sqlite

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

// TestHeavyMigrationMatrixV4toV5 验收③的量级证明：
// v4 库灌入 2000 账号 + 200 万 nodes（accounts/nodes 两表都到量级），
// 4→5 迁移（加列 + 建索引 + 全表回填 + root 空间补录）必须在 60s 预算内完成。
//
// 运行：go test ./internal/store/sqlite/ -tags heavy -run TestHeavyMigrationMatrix -v
func TestHeavyMigrationMatrixV4toV5(t *testing.T) {
	const (
		nodeTotal = 2_000_000
		accTotal  = 2_000
		batch     = 20_000
		budget    = 60 * time.Second
	)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "heavy-matrix.db")
	raw := openRawDB(t, path)

	// ① 构造 v4 底座。
	files, err := migrationFiles()
	if err != nil {
		t.Fatalf("枚举迁移失败: %v", err)
	}
	for _, f := range files {
		v, ok := versionOf(f)
		if !ok || v > 4 {
			continue
		}
		if err := applyMigration(ctx, raw, f, v); err != nil {
			t.Fatalf("应用迁移 %s 失败: %v", f, err)
		}
	}

	// ② 灌数据：drives 1 行（accounts 外键目标）→ accounts 一次事务 → nodes 分批事务。
	now := time.Now().UnixMilli()
	if _, err := raw.ExecContext(ctx, `INSERT INTO drives (drive_id, name, impl_version, default_caps, created_at, updated_at)
		VALUES ('mock','Mock','1.0.0','{}',?,?)`, now, now); err != nil {
		t.Fatalf("插入 drives 失败: %v", err)
	}
	insAcc, err := raw.PrepareContext(ctx, `INSERT INTO accounts
		(id, drive_id, alias, alias_lower, secret_ref, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("预编译 accounts 失败: %v", err)
	}
	defer func() { _ = insAcc.Close() }()
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开事务失败: %v", err)
	}
	for i := 0; i < accTotal; i++ {
		id := fmt.Sprintf("acc-%04d", i)
		if _, err := tx.StmtContext(ctx, insAcc).ExecContext(ctx,
			id, "mock", id, id, "secrets:"+id, now, now); err != nil {
			t.Fatalf("插入 account %s 失败: %v", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交 accounts 失败: %v", err)
	}

	insNode, err := raw.PrepareContext(ctx, `INSERT INTO nodes
		(account_id, rel_path, rel_path_hash, name, name_lower, name_sort,
		 is_dir, size, origin, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,1,?,?)`)
	if err != nil {
		t.Fatalf("预编译 nodes 失败: %v", err)
	}
	defer func() { _ = insNode.Close() }()

	seedStart := time.Now()
	for done := 0; done < nodeTotal; {
		n := batch
		if nodeTotal-done < n {
			n = nodeTotal - done
		}
		btx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("开 nodes 事务失败: %v", err)
		}
		st := btx.StmtContext(ctx, insNode)
		for k := 0; k < n; k++ {
			seq := done + k
			acc := fmt.Sprintf("acc-%04d", seq%accTotal)
			rel := fmt.Sprintf("p%03d/f%08d.dat", seq%997, seq)
			name := fmt.Sprintf("f%08d.dat", seq)
			if _, err := st.ExecContext(ctx, acc, rel, seq, name, name, name, 0, 4096, now, now); err != nil {
				_ = btx.Rollback()
				t.Fatalf("插入 node #%d 失败: %v", seq, err)
			}
		}
		if err := btx.Commit(); err != nil {
			t.Fatalf("提交 nodes 批失败: %v", err)
		}
		done += n
	}
	seedDur := time.Since(seedStart)
	t.Logf("灌入完成：%d 账号 + %d 节点，耗时 %s", accTotal, nodeTotal, seedDur)

	// ③ 迁移 4→5 并计时（含迁移前自动备份）。
	migStart := time.Now()
	from, err := Migrate(ctx, raw, path, slog.Default())
	migDur := time.Since(migStart)
	if err != nil {
		t.Fatalf("v4→v5 迁移失败: %v", err)
	}
	if from != 4 {
		t.Fatalf("迁移起点应为 4，实际 %d", from)
	}
	t.Logf("迁移 4→5 耗时: %s（预算 %s）", migDur, budget)
	if migDur > budget {
		t.Fatalf("迁移耗时 %s 超过 60s 预算", migDur)
	}

	// ④ 结果校验：版本、回填覆盖、root 空间补录、新索引存在。
	//
	// 版本号断言跟 SupportedUserVersion() 走，不写死数字：Migrate 的语义是"跑到
	// 最新"，写死 5 只会在每次新增迁移后变成一条指着错数字的假失败（与
	// migrate0005_test.go:142 同写法）。
	var v int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != SupportedUserVersion() {
		t.Fatalf("迁移后应为 user_version=%d，实际 %d err=%v", SupportedUserVersion(), v, err)
	}
	var backfilled int64
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM nodes WHERE space_id = 'root'`).Scan(&backfilled); err != nil {
		t.Fatalf("统计回填失败: %v", err)
	}
	if backfilled != nodeTotal {
		t.Fatalf("nodes space_id 回填应覆盖全部 %d 行，实际 %d", nodeTotal, backfilled)
	}
	var spaces int64
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM account_spaces WHERE space_id = 'root'`).Scan(&spaces); err != nil {
		t.Fatalf("统计空间补录失败: %v", err)
	}
	if spaces != accTotal {
		t.Fatalf("root 空间补录应 %d 条，实际 %d", accTotal, spaces)
	}
	var idx int64
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_nodes_space','idx_tt_space','idx_spaces_segment','idx_probes_account','idx_sources_tier')`).
		Scan(&idx); err != nil {
		t.Fatalf("检查索引失败: %v", err)
	}
	if idx != 5 {
		t.Fatalf("5 个新索引应全部建立，实际 %d", idx)
	}
}
