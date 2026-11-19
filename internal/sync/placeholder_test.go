package sync

// placeholder_test.go —— 对账期占位创建钩子（T-19）：
//
//   - 仅云端文件/目录 → creator 收到 (rel, size, mtime) 与云端一致；
//   - dry-run（Estimate）不产生占位副作用；
//   - 稀疏占位文件（OFFLINE）在重扫中按"本地不存在"参与对账：
//     状态保持 cloud_only + uncached，绝不产生下载任务（防占位回传/重复下载）。
//
// 真实 OFFLINE 属性断言仅 Windows（l1.Creator 稀疏占位落盘）。

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/winfs/l1"
)

// fakeCreator 记录占位创建调用的注入实现。
type fakeCreator struct {
	mu    sync.Mutex
	files map[string][2]int64 // rel → (size, mtime)
	dirs  []string
}

func newFakeCreator() *fakeCreator {
	return &fakeCreator{files: map[string][2]int64{}}
}

func (c *fakeCreator) CreateFilePlaceholder(root model.SyncRoot, rel string, size, mtimeMs int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files[rel] = [2]int64{size, mtimeMs}
	return nil
}

func (c *fakeCreator) CreateDirPlaceholder(root model.SyncRoot, rel string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dirs = append(c.dirs, rel)
	return nil
}

func (c *fakeCreator) fileCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.files)
}

// TestReconcileCreatesPlaceholdersForCloudOnly 仅云端条目触发占位创建（含目录树）。
func TestReconcileCreatesPlaceholdersForCloudOnly(t *testing.T) {
	fc := newFakeCreator()
	rc, cloud, mock, _, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.PlaceholderCreator = fc
	})

	cloud.addFile("", "only-cloud.bin", int64(5)<<30, 1700000100000) // >4GB
	cloud.addDir("cloud-dir", 1700000050000)
	cloud.addFile("cloud-dir", "inner.txt", 42, 1700000200000)

	rep, err := rc.Run(context.Background(), "r1", ModeFull)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.PlaceholdersCreated != 3 || rep.PlaceholderFailed != 0 {
		t.Fatalf("占位计数错误: created=%d failed=%d", rep.PlaceholdersCreated, rep.PlaceholderFailed)
	}
	// 文件占位参数与云端元数据一致（>4GB 大小不得截断）。
	if got := fc.files["only-cloud.bin"]; got != [2]int64{int64(5) << 30, 1700000100000} {
		t.Fatalf("文件占位参数错误: %v", got)
	}
	if got := fc.files["cloud-dir/inner.txt"]; got != [2]int64{42, 1700000200000} {
		t.Fatalf("子文件占位参数错误: %v", got)
	}
	if len(fc.dirs) != 1 || fc.dirs[0] != "cloud-dir" {
		t.Fatalf("目录占位错误: %v", fc.dirs)
	}
	// 仅云端不产生下载任务（cloud_only ≠ pending_download）。
	if n := mock.count(model.TransferDownload); n != 0 {
		t.Fatalf("仅云端不应自动下载: tasks=%v", mock.tasks)
	}
}

// TestEstimateSkipsPlaceholderCreation dry-run 预估不产生占位副作用。
func TestEstimateSkipsPlaceholderCreation(t *testing.T) {
	fc := newFakeCreator()
	rc, cloud, _, _, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.PlaceholderCreator = fc
	})

	cloud.addFile("", "preview.bin", 123, 1700000100000)
	root, err := rc.opts.Store.SyncRoots().Get(context.Background(), "r1")
	if err != nil {
		t.Fatalf("读同步盘: %v", err)
	}
	rep, err := rc.Estimate(context.Background(), root)
	if err != nil {
		t.Fatalf("Estimate: %v", err)
	}
	if rep.PlaceholdersCreated != 0 || rep.PlaceholderFailed != 0 {
		t.Fatalf("预估不得创建占位: %+v", rep)
	}
	if fc.fileCalls() != 0 {
		t.Fatalf("creator 不应被调用: %v", fc.files)
	}
}

// TestOfflinePlaceholderStaysCloudOnly 占位文件重扫不回传、不重下载（Windows 稀疏真实落盘）。
func TestOfflinePlaceholderStaysCloudOnly(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("OFFLINE 属性为 Windows 专属；非 Windows 由注入路径覆盖")
	}
	real := l1.NewCreator()
	var rootDir string
	rc, cloud, mock, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.PlaceholderCreator = real
	})
	rootDir = dir

	cloud.addFile("", "ph.bin", 1<<20, 1700000100000)
	if _, err := rc.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("首跑: %v", err)
	}
	row, err := rc.opts.Store.SyncStates().Get(context.Background(), "r1", "ph.bin")
	if err != nil {
		t.Fatalf("读状态: %v", err)
	}
	if row.SyncState != model.StateCloudOnly || row.CacheState != model.CacheUncached {
		t.Fatalf("首跑状态错误: state=%s cache=%s", row.SyncState, row.CacheState)
	}

	// 重扫：占位文件已在本地（OFFLINE）→ 仍按 cloud_only 处理，零下载任务。
	mock.tasks = nil
	if _, err := rc.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("重扫: %v", err)
	}
	row, _ = rc.opts.Store.SyncStates().Get(context.Background(), "r1", "ph.bin")
	if row.SyncState != model.StateCloudOnly || row.CacheState != model.CacheUncached {
		t.Fatalf("占位重扫状态漂移: state=%s cache=%s", row.SyncState, row.CacheState)
	}
	if n := mock.count(model.TransferDownload); n != 0 {
		t.Fatalf("占位文件重扫不得产生下载: %v", mock.tasks)
	}

	// 对照组：删除占位后写入真实内容（OS 常规替换路径；原地 WriteFile 会保留
	// OFFLINE 属性——该场景由 T-20 OpenGate 水合承接）→ 本地修改 → pending_upload。
	if err := os.RemoveAll(filepath.Join(rootDir, "ph.bin")); err != nil {
		t.Fatalf("清理占位: %v", err)
	}
	writeLocal(t, rootDir, "ph.bin", "real content", 1700000300000)
	mock.tasks = nil
	if _, err := rc.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("修改后扫描: %v", err)
	}
	row, _ = rc.opts.Store.SyncStates().Get(context.Background(), "r1", "ph.bin")
	if row.SyncState != model.StatePendingUpload {
		t.Fatalf("真实内容应触发上传: state=%s", row.SyncState)
	}
}

// TestInlineDownloadThreshold L1 阈值预下载（P0 十三轮）：
// ≤ 阈值的云端文件 → 直接 pending_download（不建占位，双击可开）；
// > 阈值的保持稀疏占位；阈值 0（关闭）恢复一律占位。
func TestInlineDownloadThreshold(t *testing.T) {
	fc := newFakeCreator()
	const mb = int64(1024 * 1024)
	rc, cloud, mock, _, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.PlaceholderCreator = fc
		o.InlineDownloadMaxBytes = 20 * mb // 20MB 阈值
	})
	cloud.addFile("", "small.txt", 100, 1700000100000) // 100B → 直接下载
	cloud.addFile("", "big.bin", 50*mb, 1700000200000) // 50MB → 占位
	rep, err := rc.Run(context.Background(), "r1", ModeFull)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.InlineDownloads != 1 {
		t.Fatalf("阈值内文件数应为 1: %d", rep.InlineDownloads)
	}
	// small.txt：提交下载任务、不建占位。
	if fc.files["small.txt"][0] != 0 {
		t.Fatal("阈值内文件不应建占位")
	}
	var smallTask, bigTask bool
	for _, tk := range mock.tasks {
		switch tk.Kind {
		case model.TransferDownload:
			smallTask = true
		case model.TransferUpload:
			bigTask = true
		}
	}
	if !smallTask {
		t.Fatalf("阈值内文件应提交下载任务: %+v", mock.tasks)
	}
	_ = bigTask
	// big.bin：仍建占位、状态 cloud_only。
	if got := fc.files["big.bin"]; got[0] != 50*mb {
		t.Fatalf("超阈值文件应建占位: %v", got)
	}

	// 阈值 0 = 关闭：big 之外的小文件也走占位。
	fc2 := newFakeCreator()
	rc2, cloud2, _, _, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.PlaceholderCreator = fc2
		o.InlineDownloadMaxBytes = 0
	})
	cloud2.addFile("", "small2.txt", 100, 1700000100000)
	if _, err := rc2.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if fc2.files["small2.txt"][0] != 100 {
		t.Fatal("阈值关闭时应回到一律占位")
	}
}
