package sync

// reconcile_test.go：对账编排测试（T-14 验收③④ + 基础正确性）。
//
// fakeCloud 是内存云端树（可注入 RTT、按 RelPath 匹配、支持运行期增删）；
// 全部走真 sqlite（迁移 0002）+ 假时钟。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// fakeCloud 是内存实现的 CloudLister。
type fakeCloud struct {
	mu    stdsync.Mutex
	dirs  map[string][]model.CloudEntry // cloudRel → 直接子项
	calls int
	rtt   time.Duration // 每次 List 的模拟耗时（也响应 ctx 取消）
	onLst func(cloudRel string)
}

func newFakeCloud() *fakeCloud {
	return &fakeCloud{dirs: map[string][]model.CloudEntry{"": {}}}
}

// addFile 加文件并刷新父目录 mtime（增量跳过判定依赖目录 mtime 变化）。
func (f *fakeCloud) addFile(dir, name string, size, mtime int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirs[dir] = append(f.dirs[dir], model.CloudEntry{
		Name: name, IsDir: false, Size: size, SizeKnown: true, Mtime: mtime,
	})
	// 父目录自身也要有一个条目（供 BFS 入队），mtime 取当前最大。
	if _, ok := f.dirs[dropLast(dir)]; !ok && dir != "" {
		f.dirs[dropLast(dir)] = []model.CloudEntry{}
	}
	f.bumpDir(dir, mtime)
}

// addDir 加目录并保证各级父目录条目存在。
func (f *fakeCloud) addDir(rel string, mtime int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.dirs[rel]; ok {
		return
	}
	f.dirs[rel] = []model.CloudEntry{}
	parent := dropLast(rel)
	if parent != rel {
		if _, ok := f.dirs[parent]; !ok {
			f.dirs[parent] = []model.CloudEntry{}
		}
		f.dirs[parent] = append(f.dirs[parent], model.CloudEntry{
			Name: lastSeg(rel), IsDir: true, Mtime: mtime,
		})
	}
}

// bumpDir 刷新目录条目 mtime（在其父目录的子项列表里）。
func (f *fakeCloud) bumpDir(rel string, mtime int64) {
	parent := dropLast(rel)
	if parent == rel {
		return // 根无父
	}
	for i := range f.dirs[parent] {
		if f.dirs[parent][i].Name == lastSeg(rel) && f.dirs[parent][i].IsDir {
			f.dirs[parent][i].Mtime = mtime
			return
		}
	}
}

func (f *fakeCloud) removeFile(dir, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.dirs[dir][:0]
	for _, e := range f.dirs[dir] {
		if e.Name != name {
			out = append(out, e)
		}
	}
	f.dirs[dir] = out
	f.bumpDir(dir, time.Now().UnixMilli())
}

func (f *fakeCloud) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	if f.rtt > 0 {
		select {
		case <-time.After(f.rtt):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.onLst != nil {
		f.onLst(dir.RelPath)
	}
	entries := f.dirs[dir.RelPath]
	start := 0
	if page.Cursor != "" {
		fmt.Sscanf(page.Cursor, "%d", &start)
	}
	end := start + page.Limit
	if end > len(entries) || page.Limit == 0 {
		end = len(entries)
	}
	hasMore := end < len(entries)
	next := ""
	if hasMore {
		next = fmt.Sprintf("%d", end)
	}
	return &model.ListResult{
		Entries:    append([]model.CloudEntry{}, entries[start:end]...),
		NextCursor: next, HasMore: hasMore, Total: int64(len(entries)),
	}, nil
}

func (f *fakeCloud) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func dropLast(rel string) string {
	i := strings.LastIndex(rel, "/")
	if i < 0 {
		return ""
	}
	return rel[:i]
}

func lastSeg(rel string) string {
	if rel == "" {
		return ""
	}
	i := strings.LastIndex(rel, "/")
	return rel[i+1:]
}

// newReconcileFixture 构造对账 fixture：真 sqlite（独立目录，不在同步盘内
// ——否则 index.db/wal 会被本地遍历当成同步盘内容）+ 假时钟 + mock transfers
// + fakeCloud。
func newReconcileFixture(t *testing.T, mutate func(*ReconcilerOptions)) (
	*Reconciler, *fakeCloud, *mockTransfers, string, *fakeClock) {

	t.Helper()
	ctx := context.Background()
	dbDir := t.TempDir()
	rootDir := t.TempDir()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dbDir, "index.db")})
	if err != nil {
		t.Fatalf("打开 sqlite 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.UpsertDrive(ctx, "webdav", "通用 WebDAV", "test-v1", model.Capability{}); err != nil {
		t.Fatalf("注册驱动失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{
		ID: "acc1", DriveID: "webdav", Alias: "test-acc", Status: model.AccountNormal,
	}); err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	if err := db.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: "r1", AccountID: "acc1", CloudRelPath: "", LocalPath: rootDir,
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
		State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("创建同步盘失败: %v", err)
	}

	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	mock := &mockTransfers{}
	fc := newFakeCloud()
	opts := ReconcilerOptions{
		Store:     db,
		Lister:    fc,
		Transfers: mock,
		Now:       func() int64 { return clock.Now().UnixMilli() },
	}
	if mutate != nil {
		mutate(&opts)
	}
	rc, err := NewReconciler(opts)
	if err != nil {
		t.Fatalf("构造 Reconciler 失败: %v", err)
	}
	return rc, fc, mock, rootDir, clock
}

// writeLocal 写本地文件并固定 mtime（rel 用 / 分隔）。
func writeLocal(t *testing.T, dir, rel, content string, mtime int64) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if mtime > 0 {
		ts := time.UnixMilli(mtime)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
}

// TestReconcileFullBasic 首次全量：四类差异 + 任务生成 + 断点清理。
func TestReconcileFullBasic(t *testing.T) {
	rc, fc, mock, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	// 本地：a.txt（与云端一致→synced）、d.txt（仅本地→pending_upload）。
	writeLocal(t, dir, "a.txt", "hello", mtime)
	writeLocal(t, dir, "d.txt", "local-only-content", mtime+100)

	// 云端：a.txt（一致）、c.txt（仅云端→pending_download）、sub/ 目录。
	fc.addFile("", "a.txt", 5, mtime)
	fc.addFile("", "c.txt", 9, mtime+200)
	fc.addDir("sub", mtime)

	rep, err := rc.Run(ctx, "r1", ModeFull)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if rep.OnlyLocal != 1 || rep.OnlyCloud != 2 {
		t.Fatalf("差异计数错误: %+v（期望 only_local=1, only_cloud=2）", rep)
	}

	// 状态行断言。
	db := rc.opts.Store
	row, err := db.SyncStates().Get(ctx, "r1", "a.txt")
	if err != nil || row.SyncState != model.StateSynced {
		t.Fatalf("a.txt 应 synced: %+v err=%v", row, err)
	}
	row, err = db.SyncStates().Get(ctx, "r1", "d.txt")
	if err != nil || row.SyncState != model.StatePendingUpload {
		t.Fatalf("d.txt 应 pending_upload: %+v err=%v", row, err)
	}
	row, err = db.SyncStates().Get(ctx, "r1", "c.txt")
	if err != nil || row.SyncState != model.StatePendingDownload {
		t.Fatalf("c.txt 应 pending_download: %+v err=%v", row, err)
	}

	// 任务：1 上传 + 1 下载。
	if mock.count(model.TransferUpload) != 1 || mock.count(model.TransferDownload) != 1 {
		t.Fatalf("任务数错误: up=%d down=%d", mock.count(model.TransferUpload), mock.count(model.TransferDownload))
	}

	// 断点已清理。
	if rc.loadRound(ctx, "r1") != 0 {
		t.Fatal("完成轮次后断点应清除")
	}

	// nodes 行存在。
	if _, err := db.Nodes().GetByPath(ctx, "acc1", "c.txt"); err != nil {
		t.Fatalf("c.txt nodes 行缺失: %v", err)
	}
}

// TestReconcileSkipsTrashCloudAndLocal 两侧的 .cloudsync-trash 均被剪枝。
func TestReconcileSkipsTrashCloudAndLocal(t *testing.T) {
	rc, fc, _, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	writeLocal(t, dir, ".cloudsync-trash/junk.bin", "x", mtime)
	fc.addDir(".cloudsync-trash", mtime)
	fc.addFile(".cloudsync-trash", "cloud-junk.bin", 1, mtime)

	rep, err := rc.Run(ctx, "r1", ModeFull)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if rep.Skipped == 0 {
		t.Fatal("云端 trash 应被剪枝计数")
	}
	if rep.OnlyLocal != 0 || rep.OnlyCloud != 0 {
		t.Fatalf("trash 条目不应进入差异: %+v", rep)
	}
}

// TestAcceptance4PollDiscoversNewCloudFile 验收④：云端新增文件在
// 1 个周期 + 10s 内被发现（假时钟推周期）。
func TestAcceptance4PollDiscoversNewCloudFile(t *testing.T) {
	rc, fc, mock, _, clock := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	// 首次全量建立基线（空树）。
	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("首次 Run 失败: %v", err)
	}

	// 云端新增文件（父目录 mtime 同步刷新 → 增量不跳过）。
	fc.addFile("", "new.pdf", 1024, mtime+5000)

	// 推进 1 个周期 + 10s（发现延迟的验收口径）。
	clock.Advance(time.Duration(model.DefaultPollIntervalSec)*time.Second + 10*time.Second)
	rep, err := rc.PollOnce(ctx, "r1")
	if err != nil {
		t.Fatalf("PollOnce 失败: %v", err)
	}
	if rep.OnlyCloud != 1 || rep.ListRequests == 0 {
		t.Fatalf("新增云端文件未被发现: %+v", rep)
	}
	row, err := rc.opts.Store.SyncStates().Get(ctx, "r1", "new.pdf")
	if err != nil || row.SyncState != model.StatePendingDownload {
		t.Fatalf("new.pdf 应 pending_download: %+v err=%v", row, err)
	}
	if mock.count(model.TransferDownload) != 1 {
		t.Fatalf("应提交 1 个下载任务，实际 %d", mock.count(model.TransferDownload))
	}

	// 再推一轮：无变化 → 不产生新任务。
	clock.Advance(60 * time.Second)
	rep2, err := rc.PollOnce(ctx, "r1")
	if err != nil {
		t.Fatalf("PollOnce#2 失败: %v", err)
	}
	if rep2.OnlyCloud != 0 || rep2.TasksSubmitted != 0 {
		t.Fatalf("无变化轮不应有动作: %+v", rep2)
	}
}

// TestPollDetectsCloudDelete 云端删除 → 删除传播判定（mirror → pending_delete）。
func TestPollDetectsCloudDelete(t *testing.T) {
	rc, fc, mock, dir, clock := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000

	// 本地有文件 + 云端有文件 + 建立基线（synced）。
	writeLocal(t, dir, "gone.txt", "data", mtime)
	fc.addFile("", "gone.txt", 4, mtime)
	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	// 手动补基线（全量对账不写 base —— base 由传输成功回调维护）。
	row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "gone.txt")
	row.Base = model.BaseVersion{MtimeLocal: mtime, MtimeCloud: mtime, Hash: "h1"}
	if err := rc.opts.Store.SyncStates().Upsert(ctx, row); err != nil {
		t.Fatal(err)
	}

	// 云端删除。
	fc.removeFile("", "gone.txt")
	clock.Advance(400 * time.Second)
	rep, err := rc.PollOnce(ctx, "r1")
	if err != nil {
		t.Fatalf("PollOnce 失败: %v", err)
	}
	if rep.PendingDelete != 1 {
		t.Fatalf("云端删除应触发 pending_delete: %+v", rep)
	}
	if mock.count(model.TransferDownload) != 0 {
		t.Fatal("pending_delete 不应提交传输任务")
	}
}

// TestAcceptance3InterruptedResumeNoRepeatScan 验收③：中断续跑不重复扫描
// （两次运行的 List 总请求数与单次全量的差异 ≤5%）。
func TestAcceptance3InterruptedResumeNoRepeatScan(t *testing.T) {
	// 基线：干净环境一次完整对账的请求数。
	rc0, fc0, _, dir0, _ := newReconcileFixture(t, nil)
	seedTree(t, fc0, dir0, 30, 1700000000000)
	if _, err := rc0.Run(context.Background(), "r1", ModeFull); err != nil {
		t.Fatalf("基线 Run 失败: %v", err)
	}
	baseline := fc0.callCount() // 31 = 根 + 30 目录

	// 场景：跑到 ~1/3 cancel → 续跑完成。
	// ListConcurrency=1：中断瞬间的在途请求 ≤1，保证 ≤5% 判定稳定
	// （并发 4 时在途的 4 个目录会被 run2 重复列举，30 目录基数下必然超 5%）。
	rc1, fc1, _, dir1, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		o.ListConcurrency = 1
	})
	seedTree(t, fc1, dir1, 30, 1700000000000)

	ctx1, cancel1 := context.WithCancel(context.Background())
	var canceled bool
	var dirsDone int64
	rc1.opts.Progress = func(phase string, done int64) {
		if phase == "scan_cloud" {
			// Progress 的 done 是单目录条目数；这里数"目录完成次数"。
			dirsDone++
			if dirsDone >= 10 && !canceled {
				canceled = true
				cancel1()
			}
		}
	}
	if _, err := rc1.Run(ctx1, "r1", ModeFull); err == nil {
		t.Fatal("中途取消应返回错误")
	}
	calls1 := fc1.callCount()

	// 续跑（同一 Reconciler：断点 KV 已落）。
	rep2, err := rc1.Run(context.Background(), "r1", ModeFull)
	if err != nil {
		t.Fatalf("续跑失败: %v", err)
	}
	calls2 := fc1.callCount() - calls1
	total := fc1.callCount()

	if calls2 > baseline {
		t.Fatalf("续跑请求数 %d 不应超过全量基线 %d", calls2, baseline)
	}
	if total > baseline*105/100 {
		t.Fatalf("总请求数 %d 超出基线 %d 的 5%%（中断轮=%d 续跑轮=%d 续跑报告=%+v）",
			total, baseline, calls1, calls2, rep2)
	}
	if rep2.BothSame+rep2.OnlyLocal+rep2.OnlyCloud == 0 {
		t.Fatalf("续跑应产出差异报告: %+v", rep2)
	}
	t.Logf("验收③：基线=%d 中断轮=%d 续跑轮=%d 总计=%d（≤%d）",
		baseline, calls1, calls2, total, baseline*105/100)
}

// seedTree 造 n 个目录、每目录 2 个文件的对称树（本地 + 云端内容一致 → synced）。
func seedTree(t *testing.T, fc *fakeCloud, dir string, n int, mtime int64) {
	t.Helper()
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("d%03d", i)
		fc.addDir(rel, mtime)
		fc.addFile(rel, "f1.txt", 10, mtime)
		fc.addFile(rel, "f2.txt", 20, mtime)
		writeLocal(t, dir, rel+"/f1.txt", "0123456789", mtime)
		writeLocal(t, dir, rel+"/f2.txt", strings.Repeat("x", 20), mtime)
	}
}

// TestStaleConflictStateSelfHeal 悬空 conflict 自愈（P0 十二轮）：
// sync_state 标 conflict 但 conflicts 表无 open 行 → 对账不得保留悬空态：
// 双端同尺寸 → synced；尺寸不同 → 补建 conflict 记录（可裁决）。
func TestStaleConflictStateSelfHeal(t *testing.T) {
	ctx := context.Background()
	rc, fc, _, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		cs, err := NewConflictService(ConflictServiceOptions{Store: o.Store})
		if err != nil {
			t.Fatalf("冲突服务: %v", err)
		}
		o.Conflicts = cs
	})
	const mtime = 1700000000000

	// 情形 A：同尺寸（本地 5 字节 / 云端 5 字节）→ 应自愈为 synced。
	writeLocal(t, dir, "same.txt", "hello", mtime+500)
	fc.addFile("", "same.txt", 5, mtime)
	if err := rc.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "same.txt", SyncState: model.StateConflict,
		TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("种悬空行: %v", err)
	}

	rep, err := rc.Run(ctx, "r1", ModeFull)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "same.txt")
	if row == nil || row.SyncState != model.StateSynced {
		t.Fatalf("同尺寸悬空冲突应自愈 synced: %+v（report conflict=%d）", row, rep.Conflict)
	}
	if _, gerr := rc.opts.Store.Conflicts().GetOpenByPath(ctx, "r1", "same.txt"); gerr == nil {
		t.Fatal("自愈为 synced 不应留下冲突记录")
	}

	// 情形 B：尺寸不同 → 补建 conflict 记录（用户可裁决）。
	writeLocal(t, dir, "diff2.txt", "local-content-11", mtime+500)
	fc.addFile("", "diff2.txt", 3, mtime)
	if err := rc.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "diff2.txt", SyncState: model.StateConflict,
		TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if _, gerr := rc.opts.Store.Conflicts().GetOpenByPath(ctx, "r1", "diff2.txt"); gerr != nil {
		t.Fatalf("尺寸不同的悬空冲突应补建记录: %v", gerr)
	}
}

// TestPartTempFilesNotSynced 内置排除：*.part/*.tmp/Office 锁文件不产生任务、
// 不落 pending 状态（P0 十四轮：实测 readme.txt.part 曾进入 pending_upload）。
func TestPartTempFilesNotSynced(t *testing.T) {
	rc, _, mock, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()
	const mtime = 1700000000000
	writeLocal(t, dir, "book.txt.part", "partial-bytes", mtime)
	writeLocal(t, dir, "scratch.tmp", "tmp", mtime)
	writeLocal(t, dir, "~$report.docx", "lock", mtime)
	writeLocal(t, dir, "normal.txt", "hello", mtime)

	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := mock.count(model.TransferUpload); n != 1 {
		t.Fatalf("仅 normal.txt 应产生上传任务，实际 %d", n)
	}
	for _, rel := range []string{"book.txt.part", "scratch.tmp", "~$report.docx"} {
		if row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", rel); row != nil {
			t.Fatalf("%s 不应产生状态行（内置临时项）: %+v", rel, row)
		}
	}
}

// TestConflictSelfHealSameContent 双端同尺寸（内容等价）的既有冲突 → synced 并
// 重写基线（P0 十四轮：下载后本地 mtime 变化引发的假冲突）。
func TestConflictSelfHealSameContent(t *testing.T) {
	rc, fc, _, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		cs, _ := NewConflictService(ConflictServiceOptions{Store: o.Store})
		o.Conflicts = cs
	})
	ctx := context.Background()
	const mtime = 1700000000000
	writeLocal(t, dir, "same.bin", "hello", mtime+5000)
	fc.addFile("", "same.bin", 5, mtime) // 同尺寸、不同 mtime、云端无 hash
	if err := rc.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "same.bin", SyncState: model.StateConflict,
		TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := rc.Run(ctx, "r1", ModeFull)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.ConflictHealed != 1 {
		t.Fatalf("应自愈 1 条: %d", rep.ConflictHealed)
	}
	row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "same.bin")
	if row == nil || row.SyncState != model.StateSynced {
		t.Fatalf("内容等价应判 synced: %+v", row)
	}
	if row.Base.MtimeLocal != mtime+5000 || row.Base.MtimeCloud != mtime {
		t.Fatalf("基线应重写为本次观测: %+v", row.Base)
	}
}

// TestConflictStaysWhenContentDiffers 双端尺寸不同 → 保持冲突并建档（可裁决）。
func TestConflictStaysWhenContentDiffers(t *testing.T) {
	rc, fc, _, dir, _ := newReconcileFixture(t, func(o *ReconcilerOptions) {
		cs, _ := NewConflictService(ConflictServiceOptions{Store: o.Store})
		o.Conflicts = cs
	})
	ctx := context.Background()
	const mtime = 1700000000000
	writeLocal(t, dir, "diff3.bin", "local-content", mtime+5000) // 13B
	fc.addFile("", "diff3.bin", 4, mtime)                        // 4B
	rep, err := rc.Run(ctx, "r1", ModeFull)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.ConflictHealed != 0 {
		t.Fatalf("内容不同不应自愈: %d", rep.ConflictHealed)
	}
	row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "diff3.bin")
	if row == nil || row.SyncState != model.StateConflict {
		t.Fatalf("应保持 conflict: %+v", row)
	}
	if _, gerr := rc.opts.Store.Conflicts().GetOpenByPath(ctx, "r1", "diff3.bin"); gerr != nil {
		t.Fatalf("真冲突应建档可裁决: %v", gerr)
	}
}

// TestPermDeniedMarksTerminal 云端永久拒绝的文件转 failed 终态，不再排队下载
// （P0 十四轮：小王子.txt 版权限制应显示明确失败而非反复 pending_download）。
//
// 2026-12-10：版权限制从 PERM_DENIED 拆出独立码 PERM_COPYRIGHT_LIMITED，两个码
// 都必须命中"永久拒绝"判定（model.IsPermanentCloudReject）——漏掉新码的表现是
// 版权限制文件无限重排 pending_download（变异验证：从判定里删掉新码本用例即红）。
func TestPermDeniedMarksTerminal(t *testing.T) {
	for _, code := range []model.Code{model.CodePermDenied, model.CodePermCopyrightLimited} {
		code := code
		t.Run(string(code), func(t *testing.T) {
			rc, fc, mock, _, _ := newReconcileFixture(t, nil)
			ctx := context.Background()
			const mtime = 1700000000000
			fc.addFile("", "blocked.txt", 100, mtime)
			if err := rc.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
				SyncRootID: "r1", RelPath: "blocked.txt", SyncState: model.StateCloudOnly,
				TransferState: model.SubIdle, CacheState: model.CacheUncached,
				ErrorCode: string(code), ErrorDetail: "版权限制", UpdatedAt: 1,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
				t.Fatalf("Run: %v", err)
			}
			row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "blocked.txt")
			if row == nil || row.SyncState != model.StateFailed {
				t.Fatalf("%s 应转 failed 终态: %+v", code, row)
			}
			if row.ErrorCode != string(code) {
				t.Fatalf("应保留错误码: %+v", row)
			}
			if n := mock.count(model.TransferDownload); n != 0 {
				t.Fatalf("终态文件不得再排队下载: %d", n)
			}
		})
	}
}

// TestPurgeStalePartRows 历史遗留的 .part 状态行在下一轮对账被清除（P0 十四轮）。
func TestPurgeStalePartRows(t *testing.T) {
	rc, _, _, dir, _ := newReconcileFixture(t, nil)
	ctx := context.Background()
	writeLocal(t, dir, "keep.txt", "hello", 1700000000000)
	if err := rc.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "old.bin.part", SyncState: model.StatePendingUpload,
		TransferState: model.SubIdle, CacheState: model.CacheCached, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rc.Run(ctx, "r1", ModeFull); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "old.bin.part"); row != nil {
		t.Fatalf(".part 陈旧行应被清除: %+v", row)
	}
	if row, _ := rc.opts.Store.SyncStates().Get(ctx, "r1", "keep.txt"); row == nil {
		t.Fatal("正常文件行不应被误删")
	}
}
