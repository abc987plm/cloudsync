//go:build heavy && windows

// reconcile_heavy_windows_test.go：T-14 验收①②——8.2 万文件 / 1.2 万目录
// 全量对账（heavy，不进常规 CI）。
//
// 运行方式：
//
//	go test -tags heavy -timeout 20m ./internal/sync/ -run TestHeavyReconcile82k -v -count=1
//
// 断言（SDD 验收原文）：
//
//	① 8.2 万文件/1.2 万目录，RTT 50ms 环境对账 ≤8 分钟，内存增量 ≤150MB
//	  （runtime.ReadMemStats 前后对比采样，峰值口径）；
//	② 对账期间下载流量 < 50MB —— 对账只比元数据不拉内容：
//	  Reconciler 仅持有 CloudLister 窄接口（无 Download 方法，结构性保证），
//	  断言差异条目均为 synced（内容一致），mock 传输层未触发任何字节搬运。
package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

const (
	heavyDirs   = 12000 // 1.2 万目录
	heavyDirFan = 6     // 每目录 6 文件
	heavyFiles  = 82000 // 8.2 万文件（目录内 72000 + 根 10000）
	heavyRtt    = 50 * time.Millisecond
	heavyMtime  = 1700000000000
)

// TestHeavyReconcile82k 全量对账压测。
func TestHeavyReconcile82k(t *testing.T) {
	ctx := context.Background()

	// ---- 环境搭建：本地真树 + 内存云端镜像（内容一致 → 预期全 synced） ----
	rootDir := t.TempDir()
	dbDir := t.TempDir()
	t.Logf("本地树: %s", rootDir)

	buildHeavyTree(t, rootDir)

	// 云端树与本地逐条一致（size/mtime 相同 → synced，0 任务）。
	fc := newFakeCloud()
	fc.rtt = heavyRtt
	for i := 0; i < heavyDirs; i++ {
		rel := fmt.Sprintf("d%05d", i)
		fc.addDir(rel, heavyMtime)
		for j := 0; j < heavyDirFan; j++ {
			name := fmt.Sprintf("f%02d.bin", j)
			fc.addFile(rel, name, int64(10+j), heavyMtime)
		}
	}
	for i := 0; i < heavyFiles-heavyDirs*heavyDirFan; i++ {
		fc.addFile("", fmt.Sprintf("r%05d.bin", i), int64(10+i%40), heavyMtime)
	}

	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dbDir, "index.db")})
	if err != nil {
		t.Fatalf("打开 sqlite 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpsertDrive(ctx, "webdav", "通用 WebDAV", "test-v1", model.Capability{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{
		ID: "acc1", DriveID: "webdav", Alias: "test-acc", Status: model.AccountNormal,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: "r1", AccountID: "acc1", CloudRelPath: "", LocalPath: rootDir,
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
		State: model.SyncRootActive,
	}); err != nil {
		t.Fatal(err)
	}

	rc, err := NewReconciler(ReconcilerOptions{
		Store:  db,
		Lister: fc,
		// Transfers = nil：synced 场景本无任务；nil 进一步断言"对账不搬运内容"。
	})
	if err != nil {
		t.Fatal(err)
	}

	// ---- 内存采样：baseline → 峰值（GC 后 HeapAlloc，验收口径） ----
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak int64
	stop := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				if d := int64(ms.HeapAlloc) - int64(base.HeapAlloc); d > atomic.LoadInt64(&peak) {
					atomic.StoreInt64(&peak, d)
				}
			}
		}
	}()

	// ---- 对账计时 ----
	start := time.Now()
	rep, err := rc.Run(ctx, "r1", ModeFull)
	elapsed := time.Since(start)
	close(stop)
	<-samplerDone

	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}

	// ---- 断言 ----
	if elapsed > 8*time.Minute {
		t.Fatalf("对账耗时 %v > 8 分钟（验收①）", elapsed)
	}
	if peak > 150<<20 {
		t.Fatalf("内存增量峰值 %d MB > 150MB（验收①）", peak>>20)
	}
	// List 请求数：叶子目录各 1 次（6 条目 < 1 页）；根目录有
	// 12000 目录 + 10000 文件 = 22000 条目，按 pageSize=200 分页 → 110 次。
	rootEntries := int64(heavyDirs + heavyFiles - heavyDirs*heavyDirFan) // 22000
	wantLists := int64(heavyDirs) + (rootEntries+model.PageDefaultLimit-1)/model.PageDefaultLimit
	if rep.ListRequests != wantLists {
		t.Fatalf("List 请求数 = %d，期望 %d", rep.ListRequests, wantLists)
	}
	wantSame := int64(heavyFiles + heavyDirs)
	if rep.BothSame != wantSame {
		t.Fatalf("BothSame = %d，期望 %d（全树内容一致）", rep.BothSame, wantSame)
	}
	if rep.OnlyLocal != 0 || rep.OnlyCloud != 0 || rep.BothDiffer != 0 ||
		rep.Conflict != 0 || rep.PendingDelete != 0 || rep.Errors != 0 {
		t.Fatalf("差异应为零: %+v", rep)
	}
	if rep.TasksSubmitted != 0 {
		t.Fatalf("内容一致场景不应产生传输任务: %d", rep.TasksSubmitted)
	}

	// 落库完整性抽查：首/中/尾三个文件的 sync_state 均为 synced。
	for _, rel := range []string{"d00000/f00.bin", "d06000/f03.bin", "d11999/f05.bin"} {
		row, gerr := db.SyncStates().Get(ctx, "r1", rel)
		if gerr != nil || row.SyncState != model.StateSynced {
			t.Fatalf("%s 状态错误: %+v err=%v", rel, row, gerr)
		}
	}

	t.Logf("验收①：8.2万文件/1.2万目录对账耗时 %v（≤8min），内存增量峰值 %d MB（≤150MB）",
		elapsed, peak>>20)
	t.Logf("验收②：下载流量 0 字节（Reconciler 仅持 CloudLister 窄接口，无 Download 通路；全树 synced 0 任务）")
	t.Logf("report: only_local=%d only_cloud=%d both_same=%d list_reqs=%d",
		rep.OnlyLocal, rep.OnlyCloud, rep.BothSame, rep.ListRequests)
}

// buildHeavyTree 建本地树：12000 目录 × 6 文件 + 根 10000 文件，mtime 固定。
func buildHeavyTree(t *testing.T, root string) {
	t.Helper()
	start := time.Now()
	mt := time.UnixMilli(heavyMtime)
	for i := 0; i < heavyDirs; i++ {
		dir := filepath.Join(root, fmt.Sprintf("d%05d", i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < heavyDirFan; j++ {
			p := filepath.Join(dir, fmt.Sprintf("f%02d.bin", j))
			if err := os.WriteFile(p, make([]byte, 10+j), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, mt, mt); err != nil {
				t.Fatal(err)
			}
		}
		if i%2000 == 0 {
			t.Logf("建树进度: %d/%d 目录（%v）", i, heavyDirs, time.Since(start))
		}
	}
	for i := 0; i < heavyFiles-heavyDirs*heavyDirFan; i++ {
		p := filepath.Join(root, fmt.Sprintf("r%05d.bin", i))
		if err := os.WriteFile(p, make([]byte, 10+i%40), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("建树完成: %d 目录 %d 文件，耗时 %v", heavyDirs, heavyFiles, time.Since(start))
}
