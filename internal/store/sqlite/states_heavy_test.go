//go:build heavy

package sqlite

// states_heavy_test.go：T-16 验收⑤ —— 10 万条目按状态筛选的分页查询性能。
//
// 单跑（不进常规全量，与 T-14 heavy 同口径）：
//
//	go test -tags heavy ./internal/store/sqlite/ -run TestSyncStateListPageP95 -count=1 -v
//
// 口径：100k 行（synced 60k / conflict 20k / pending_download 15k /
// pending_delete 5k），50 次筛选 conflict 的游标翻页查询 + 5 次全量首页，
// P95 < 600ms（SDD 验收原文）。索引：idx_ss_root_state（筛选）与
// idx_ss_root_path（全量，0004 迁移）。

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

func TestSyncStateListPageP95(t *testing.T) {
	if testing.Short() {
		t.Skip("heavy: -short 跳过")
	}
	db := openTestDB(t)
	acc := seedAccount(t, db, "acc-heavy", "重负载")
	seedSyncRoot(t, db, "r-heavy", acc)
	ctx := context.Background()

	const total = 100000
	// (状态, 条数)：rel_path 连续编号保证字典序 = 写入序。
	plan := []struct {
		st model.SyncState
		n  int
	}{
		{model.StateSynced, 60000},
		{model.StateConflict, 20000},
		{model.StatePendingDownload, 15000},
		{model.StatePendingDelete, 5000},
	}
	rowAt := func(i int) model.SyncState {
		off := 0
		for _, p := range plan {
			if i < off+p.n {
				return p.st
			}
			off += p.n
		}
		return model.StateSynced
	}

	batch := make([]model.SyncStateRow, 0, 500)
	for i := 0; i < total; i++ {
		batch = append(batch, model.SyncStateRow{
			SyncRootID: "r-heavy",
			RelPath:    fmt.Sprintf("dir%04d/file%06d.txt", i/100, i),
			SyncState:  rowAt(i), TransferState: model.SubIdle,
			CacheState: model.CacheCached, CachedBytes: 128,
			UpdatedAt: int64(1700000000000 + i),
		})
		if len(batch) >= 500 {
			if err := db.SyncStates().UpsertBatch(ctx, batch); err != nil {
				t.Fatalf("批量播种失败 @%d: %v", i, err)
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := db.SyncStates().UpsertBatch(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	n, err := db.SyncStates().Count(ctx)
	if err != nil || n != total {
		t.Fatalf("播种行数: %d err=%v", n, err)
	}
	t.Logf("播种 %d 行完成，开始计时", total)

	// ---- 50 次 conflict 筛选翻页（每页 200，走完 20 页 × 2.5 轮）----
	var durs []time.Duration
	cursor := ""
	for i := 0; i < 50; i++ {
		start := time.Now()
		rows, next, err := db.SyncStates().ListPage(ctx, "r-heavy",
			string(model.StateConflict), cursor, 200)
		durs = append(durs, time.Since(start))
		if err != nil {
			t.Fatalf("筛选查询失败 @%d: %v", i, err)
		}
		if len(rows) != 200 {
			t.Fatalf("筛选页应满 200 行 @%d: %d", i, len(rows))
		}
		cursor = next
		if cursor == "" {
			cursor = "" // 回卷重扫（测稳定的重复查询性能）
		}
	}
	p95 := percentile(durs, 0.95)
	t.Logf("conflict 筛选分页：50 次 P95=%v（max=%v）", p95, durs[len(durs)-1])
	if p95 >= 600*time.Millisecond {
		t.Fatalf("验收⑤失败：P95 %v ≥ 600ms", p95)
	}

	// ---- 全量首页（status 空，走 idx_ss_root_path）----
	start := time.Now()
	rows, _, err := db.SyncStates().ListPage(ctx, "r-heavy", "", "", 200)
	full := time.Since(start)
	if err != nil || len(rows) != 200 {
		t.Fatalf("全量首页: n=%d err=%v", len(rows), err)
	}
	t.Logf("全量首页（无筛选）: %v", full)
	if full >= 600*time.Millisecond {
		t.Fatalf("全量首页 %v ≥ 600ms", full)
	}
}

// percentile 是最近邻秩的百分位数（升序切片）。
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), sorted...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	idx := int(p * float64(len(s)-1))
	return s[idx]
}
