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

// TestHeavyMigrationMatrixV4toLatest 验收③的量级证明：
// v4 库灌入 2000 账号 + 200 万 nodes（accounts/nodes 两表都到量级），
// 然后迁移到**最新版本**（当前 v7），必须在预算内完成。
//
// 为什么名字是 "toLatest" 而不是 "V4toV5"：`Migrate()` 的语义是"跑到最新"，
// 写死终点会让用例名与注释在每次新增迁移后变成假话（这条用例曾长期写
// "4→5" 而实际早就在跑 4→6）。终点用版本号表达必然过期，用"最新"才稳定。
//
// 这一段迁移路径实际包含三步（不是"一次迁移"）：
//   - v5：加列 + 空间索引 + 全表回填（nodes.space_id）+ root 空间补录；
//   - v6：protocol_events 建表（审计时间线）；
//   - v7：`CREATE INDEX idx_nodes_search ON nodes (name_lower)`——搜索索引，
//     见 migrations/0007_nodes_search_index.sql。
//
// 运行：go test ./internal/store/sqlite/ -tags heavy -run TestHeavyMigrationMatrixV4toLatest -v
func TestHeavyMigrationMatrixV4toLatest(t *testing.T) {
	const (
		nodeTotal = 2_000_000
		accTotal  = 2_000
		batch     = 20_000
		// budget 的口径：从 60s 抬到 150s，不是"卡性能"，是"防数量级退化"。
		//
		// 实测基线（本机，2000 账号 + 200 万 nodes 的同一份造数，逐步单独计时）：
		//
		//	v5 加列+空间索引+全表回填+root 补录   57.63s  ← 大头，O(N) 全表 UPDATE
		//	v6 protocol_events 建表               2.40ms  ← 空表，可忽略
		//	v7 CREATE INDEX idx_nodes_search      5.01s   ← O(N log N) 排序+落页
		//
		// 合计 v4→v6 = 57.63s、v4→v7 ≈ 62.6s；`Migrate()` 端到端两次实测：
		// **66.5s（机器空闲）与 86.6s（同时跑其它重型任务，造数从 4m17s 涨到 6m52s）**
		// ——该用例对机器负载敏感约 ±30%。差额约 4s 是迁移前的整库备份拷贝 +
		// pragma 开销，不在 applyMigration 内。
		//
		// 为什么不是 90s：90s 在满载下只剩 3.5s 余量，等于一条"看运气"的断言。
		// 偶发红比断得松更糟——它会训练人忽略红灯，最后没人看这条用例。
		// 150s ≈ 满载实测（86.6s）的 1.7 倍，仍能在**数量级劣化**时失败，例如把
		// v5 的回填写成逐行事务、或 v7 的索引变成"删了重建+全表重扫"。
		// 这条用例的价值是防数量级退化，不是卡 ±10% 性能。
		//
		// 若它开始偶发失败，判据是：**先在空闲机器上复跑一次，空闲态仍 > 100s
		// 才视为真实劣化**（>100s 已超出 ±30% 的负载抖动带）；否则先怀疑机器负载。
		//
		// 这是**测试预算的重标定，不是产品指标**：SRS 只有 NFR-53「升级不丢配置」，
		// 对迁移耗时没有硬约束。
		budget = 150 * time.Second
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

	// ③ 迁移 v4 → 最新（当前 v7）并计时（含迁移前自动备份）。
	migStart := time.Now()
	from, err := Migrate(ctx, raw, path, slog.Default())
	migDur := time.Since(migStart)
	if err != nil {
		t.Fatalf("v4→最新 迁移失败: %v", err)
	}
	if from != 4 {
		t.Fatalf("迁移起点应为 4，实际 %d", from)
	}
	t.Logf("迁移 v4→v%d 耗时: %s（预算 %s）", SupportedUserVersion(), migDur, budget)
	if migDur > budget {
		t.Fatalf("迁移耗时 %s 超过 %s 预算（v4→v%d：v5 回填 + v6 建表 + v7 大表建索引）",
			migDur, budget, SupportedUserVersion())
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
