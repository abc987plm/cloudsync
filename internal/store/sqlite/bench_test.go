package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// benchRows 是基准数据的行数，由 CSD_BENCH_ROWS 控制（默认 20 万）。
//
// Spike-3 的完整门禁口径是 200 万行，跑法见 scripts/bench-store.ps1；
// 本轮按主理人裁定先跑 20 万行并报告实测值。
func benchRows() int {
	if v := os.Getenv("CSD_BENCH_ROWS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 200_000
}

// benchListIterations 是 P95 的采样次数（P95 需要足够样本）。
const benchListIterations = 200

// benchDataset 是一次性构建的基准数据集。
type benchDataset struct {
	db     *DB
	accID  string
	bigDir int64 // 含 10 万子项的目录 ID
	rows   int
}

var (
	benchOnce sync.Once
	benchData *benchDataset
	benchErr  error
	// benchTmpDir 是基准数据集所在目录（TestMain 统一清理）。
	//
	// 不用 b.TempDir()：数据集是跨 benchmark 复用的单例，
	// 挂在第一个 benchmark 的 b 上会导致它在第二个 benchmark 开始前就被删，
	// 且在 Windows 上"文件仍被占用"会让 RemoveAll 直接失败。
	benchTmpDir string
)

// TestMain 在所有 benchmark 结束后统一关闭句柄并删除临时目录。
func TestMain(m *testing.M) {
	code := m.Run()
	if benchData != nil && benchData.db != nil {
		_ = benchData.db.Close()
	}
	if benchTmpDir != "" {
		_ = os.RemoveAll(benchTmpDir)
	}
	os.Exit(code)
}

// getBenchDataset 构建（或复用）基准数据集：一个账号 + 一个含 10 万子项的大目录 + 其余散落目录。
func getBenchDataset(b *testing.B) *benchDataset {
	b.Helper()
	benchOnce.Do(func() {
		rows := benchRows()
		dir, err := os.MkdirTemp("", "csd-bench-")
		if err != nil {
			benchErr = err
			return
		}
		benchTmpDir = dir
		path := filepath.Join(dir, "bench.db")
		db, err := Open(context.Background(), Options{Path: path, SkipQuickCheck: true})
		if err != nil {
			benchErr = err
			return
		}
		ctx := context.Background()
		caps := model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()
		if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0", caps); err != nil {
			benchErr = err
			return
		}
		acc := &model.Account{ID: "bench-acc", DriveID: "mock", Alias: "基准盘"}
		if err := db.Accounts().Create(ctx, acc); err != nil {
			benchErr = err
			return
		}
		rootID, err := db.Nodes().Upsert(ctx, &model.Node{
			AccountID: acc.ID, RelPath: "", Name: "root", IsDir: true, ChildCount: -1,
		})
		if err != nil {
			benchErr = err
			return
		}
		bigDirID, err := db.Nodes().Upsert(ctx, &model.Node{
			AccountID: acc.ID, ParentID: &rootID, RelPath: "big", Name: "big",
			IsDir: true, ChildCount: -1,
		})
		if err != nil {
			benchErr = err
			return
		}
		// 把 rows 的一半塞进 big 目录（10 万条），另一半散落在 200 个子目录里。
		bigCount := rows / 2
		batch := make([]model.Node, 0, upsertBatchMax)
		flush := func() {
			if len(batch) == 0 {
				return
			}
			if err := db.Nodes().UpsertBatch(ctx, batch); err != nil && benchErr == nil {
				benchErr = err
			}
			batch = batch[:0]
		}
		for i := 0; i < bigCount; i++ {
			name := fmt.Sprintf("img%d.png", i)
			batch = append(batch, model.Node{
				AccountID: acc.ID, ParentID: &bigDirID, RelPath: "big/" + name, Name: name,
				Size: int64(i), SizeKnown: true, MtimeCloud: int64(1700000000000 + i),
			})
			if len(batch) == upsertBatchMax {
				flush()
			}
		}
		flush()
		const spreadDirs = 200
		perDir := (rows - bigCount) / spreadDirs
		if perDir <= 0 {
			perDir = 1
		}
		for d := 0; d < spreadDirs; d++ {
			dirName := fmt.Sprintf("dir%03d", d)
			dirID, err := db.Nodes().Upsert(ctx, &model.Node{
				AccountID: acc.ID, ParentID: &rootID, RelPath: dirName, Name: dirName,
				IsDir: true, ChildCount: -1,
			})
			if err != nil {
				benchErr = err
				return
			}
			for i := 0; i < perDir; i++ {
				name := fmt.Sprintf("doc%d.txt", i)
				batch = append(batch, model.Node{
					AccountID: acc.ID, ParentID: &dirID, RelPath: dirName + "/" + name, Name: name,
					Size: int64(i * 10), SizeKnown: true, MtimeCloud: int64(1700000000000 + i),
				})
				if len(batch) == upsertBatchMax {
					flush()
				}
			}
		}
		flush()
		benchData = &benchDataset{db: db, accID: acc.ID, bigDir: bigDirID, rows: rows}
	})
	if benchErr != nil {
		b.Fatalf("构建基准数据集失败: %v", benchErr)
	}
	return benchData
}

// BenchmarkNodesList 测「10 万条目目录首页查询」的延迟分布，并报告 P95（Spike-3 门禁 ≤120ms）。
func BenchmarkNodesList(b *testing.B) {
	ds := getBenchDataset(b)
	ctx := context.Background()
	iters := b.N
	if iters < benchListIterations {
		iters = benchListIterations
	}
	latencies := make([]time.Duration, 0, iters)
	b.ResetTimer()
	for i := 0; i < iters; i++ {
		start := time.Now()
		page, err := ds.db.Nodes().List(ctx, store.ListQuery{
			AccountID: ds.accID, ParentID: &ds.bigDir, Limit: 200,
		})
		elapsed := time.Since(start)
		if err != nil {
			b.Fatalf("查询失败: %v", err)
		}
		if len(page.Items) != 200 {
			b.Fatalf("首页返回 %d 条，期望 200", len(page.Items))
		}
		latencies = append(latencies, elapsed)
	}
	b.StopTimer()

	p50, p95, p99, max := quantiles(latencies)
	b.ReportMetric(float64(p50.Milliseconds()), "p50_ms")
	b.ReportMetric(float64(p95.Milliseconds()), "p95_ms")
	b.ReportMetric(float64(p99.Milliseconds()), "p99_ms")
	b.ReportMetric(float64(max.Milliseconds()), "max_ms")
	// 平均耗时（Go 的标准 ns/op）也报出来，便于横向比较。
	var total time.Duration
	for _, d := range latencies {
		total += d
	}
	b.ReportMetric(float64(total.Nanoseconds())/float64(len(latencies)), "ns/op(avg)")
}

// BenchmarkNodesUpsert 测批量 upsert 的行速率（Spike-3 门禁 ≥800 行/s）。
func BenchmarkNodesUpsert(b *testing.B) {
	rows := benchRows()
	path := filepath.Join(b.TempDir(), "upsert.db")
	db, err := Open(context.Background(), Options{Path: path, SkipQuickCheck: true})
	if err != nil {
		b.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	caps := model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0", caps); err != nil {
		b.Fatalf("写入驱动镜像失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{ID: "up-acc", DriveID: "mock", Alias: "写入盘"}); err != nil {
		b.Fatalf("创建账号失败: %v", err)
	}
	batch := make([]model.Node, 0, upsertBatchMax)
	b.ResetTimer()
	start := time.Now()
	inserted := 0
	for i := 0; i < rows; i++ {
		name := fmt.Sprintf("f%d.bin", i)
		batch = append(batch, model.Node{
			AccountID: "up-acc", RelPath: fmt.Sprintf("d%d/%s", i%500, name), Name: name,
			Size: int64(i), SizeKnown: true, MtimeCloud: int64(1700000000000 + i),
		})
		if len(batch) == upsertBatchMax {
			if err := db.Nodes().UpsertBatch(ctx, batch); err != nil {
				b.Fatalf("批量写入失败: %v", err)
			}
			inserted += len(batch)
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := db.Nodes().UpsertBatch(ctx, batch); err != nil {
			b.Fatalf("批量写入失败: %v", err)
		}
		inserted += len(batch)
	}
	elapsed := time.Since(start)
	b.StopTimer()
	if elapsed > 0 {
		b.ReportMetric(float64(inserted)/elapsed.Seconds(), "rows/s")
	}
	b.ReportMetric(elapsed.Seconds(), "total_s")
}

// quantiles 返回 p50/p95/p99/max（输入会被排序）。
func quantiles(ds []time.Duration) (p50, p95, p99, max time.Duration) {
	if len(ds) == 0 {
		return 0, 0, 0, 0
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	at := func(p float64) time.Duration {
		idx := int(float64(len(ds)-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= len(ds) {
			idx = len(ds) - 1
		}
		return ds[idx]
	}
	return at(0.50), at(0.95), at(0.99), ds[len(ds)-1]
}
