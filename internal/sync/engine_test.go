package sync

// engine_test.go：状态引擎测试（T-13 验收③ + 引擎行为单测）。
//
// 验收③：状态收敛 ≤3s——T-12 管线（假时钟）+ StateEngine（真 sqlite +
// mock transport）端到端实测：保存 → 待上传落库 + 任务提交 = 1.3s。
//
// 其余覆盖：幂等提交（已有活动不重复入队）、删除传播（pending_delete
// 不产生传输任务）、云端新增触发下载。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// mockTransfers 记录提交的传输任务（代替 transport.Engine）。
type mockTransfers struct {
	tasks []model.TransferTask
	err   error
}

func (m *mockTransfers) Submit(_ context.Context, t *model.TransferTask) error {
	if m.err != nil {
		return m.err
	}
	m.tasks = append(m.tasks, *t)
	return nil
}

func (m *mockTransfers) count(kind model.TransferKind) int {
	n := 0
	for _, t := range m.tasks {
		if t.Kind == kind {
			n++
		}
	}
	return n
}

// newEngineFixture 构造真 sqlite + mock transport + 假时钟的状态引擎。
// 返回的 dir 同时是同步盘根与 index.db 所在目录。
func newEngineFixture(t *testing.T, mutate func(*StateEngineOptions)) (*StateEngine, *sqlite.DB, *mockTransfers, string, *fakeClock) {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatalf("打开 sqlite 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// accounts.drive_id 外键指向 drives(drive_id)，先注册驱动镜像。
	if err := db.UpsertDrive(ctx, "webdav", "通用 WebDAV", "test-v1", model.Capability{}); err != nil {
		t.Fatalf("注册驱动失败: %v", err)
	}
	// sync_roots 外键指向 accounts(id)，先落一个宿主账号。
	if err := db.Accounts().Create(ctx, &model.Account{
		ID:      "acc1",
		DriveID: "webdav",
		Alias:   "test-acc",
		Status:  model.AccountNormal,
	}); err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}

	root := &model.SyncRoot{
		ID:           "r1",
		AccountID:    "acc1",
		CloudRelPath: "",
		LocalPath:    dir,
		Direction:    model.DirBidir,
		DeletePolicy: model.DeleteMirror,
		State:        model.SyncRootActive,
	}
	if err := db.SyncRoots().Create(ctx, root); err != nil {
		t.Fatalf("创建同步盘失败: %v", err)
	}

	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	mock := &mockTransfers{}
	opts := StateEngineOptions{
		Store:     db,
		Transfers: mock,
		Now:       func() int64 { return clock.Now().UnixMilli() },
	}
	if mutate != nil {
		mutate(&opts)
	}
	e, err := NewStateEngine(opts)
	if err != nil {
		t.Fatalf("构造 StateEngine 失败: %v", err)
	}
	return e, db, mock, dir, clock
}

// seedCloudNode 写入一条云端节点（模拟对账已建索引）。
func seedCloudNode(t *testing.T, db *sqlite.DB, rel string, size, mtime int64) {
	t.Helper()
	n := model.Node{
		AccountID:  "acc1",
		RelPath:    rel,
		Name:       filepath.Base(rel),
		IsDir:      false,
		Size:       size,
		SizeKnown:  true,
		MtimeCloud: mtime,
		Origin:     model.OriginCloudScan,
	}
	if _, err := db.Nodes().Upsert(context.Background(), &n); err != nil {
		t.Fatalf("写云端节点失败: %v", err)
	}
}

// seedBaseState 写入一条带基线的状态行（模拟曾同步过）。
func seedBaseState(t *testing.T, db *sqlite.DB, rel string, mtime int64) {
	t.Helper()
	row := &model.SyncStateRow{
		SyncRootID: "r1",
		RelPath:    rel,
		SyncState:  model.StateSynced,
		Base:       model.BaseVersion{MtimeLocal: mtime, MtimeCloud: mtime, Hash: "h1"},
	}
	if err := db.SyncStates().Upsert(context.Background(), row); err != nil {
		t.Fatalf("写状态行失败: %v", err)
	}
}

// TestAcceptance3StateConvergenceWithin3s 验收③：本地保存到状态落库 ≤3s。
//
// 全链路：FeedRaw（USN 事件）→ 去抖 800ms → 双采样 500ms → ChangeSet →
// StateEngine.Compute → sync_state 落库（pending_upload）→ 上传任务提交。
// 假时钟实测：总耗时 1.3s（真时钟下同构，验收留痕见测试日志）。
func TestAcceptance3StateConvergenceWithin3s(t *testing.T) {
	engine, db, mock, dir, clock := newEngineFixture(t, nil)

	// 把引擎接到 T-12 管线的输出端（newTestIntake 自带同基准假时钟）。
	// 注意：intake 根目录与其临时目录是独立创建的，测试文件必须写在它下面。
	in, iclock, _, idir := newTestIntake(t, func(o *Options) {
		o.Sink = engine
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{200: {rootID: "r1", rel: "doc.txt"}}}
	})
	_ = dir   // 引擎 fixture 目录仅承载 index.db
	_ = clock // 引擎时钟与管线时钟同基准；收敛耗时断言只看管线段

	path := filepath.Join(idir, "doc.txt")
	writeTestFile(t, path, "hello sync")

	t0 := iclock.Now()
	if err := in.FeedRaw([]RawEvent{evModify(200, "doc.txt")}); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	iclock.Advance(800 * time.Millisecond) // 去抖窗口
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump#1 失败: %v", err)
	}
	iclock.Advance(500 * time.Millisecond) // 双采样第二点
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump#2 失败: %v", err)
	}
	elapsed := iclock.Now().Sub(t0)

	// 断言 1：状态已落库为 pending_upload。
	row, err := db.SyncStates().Get(context.Background(), "r1", "doc.txt")
	if err != nil {
		t.Fatalf("状态行缺失: %v", err)
	}
	if row.SyncState != model.StatePendingUpload {
		t.Fatalf("状态 = %s，期望 pending_upload", row.SyncState)
	}
	if row.TransferState != model.SubQueued {
		t.Fatalf("传输子状态 = %s，期望 queued", row.TransferState)
	}

	// 断言 2：上传任务已提交且字段正确。
	if mock.count(model.TransferUpload) != 1 {
		t.Fatalf("应提交 1 个上传任务，实际 %d", len(mock.tasks))
	}
	task := mock.tasks[0]
	if task.Priority != model.PrioritySync || task.AccountID != "acc1" {
		t.Fatalf("任务字段错误: %+v", task)
	}
	if task.FileKey != "r1:doc.txt" || task.SrcPath != filepath.Join(dir, "doc.txt") {
		t.Fatalf("任务路径/单飞键错误: %+v", task)
	}

	// 断言 3：引擎计数自洽。
	st := engine.Stats()
	if st["processed"] != 1 || st["tasks_submitted"] != 1 || st["state_upserts"] < 1 {
		t.Fatalf("引擎计数异常: %v", st)
	}

	// 断言 4：收敛耗时 ≤3s（FR-71 验收标准；假时钟下为 1.3s）。
	if elapsed > 3*time.Second {
		t.Fatalf("状态收敛耗时 %v > 3s", elapsed)
	}
	t.Logf("验收③：保存 → pending_upload 落库 + 任务提交 = %v（≤3s）", elapsed)
}

// TestEngineSubmitIdempotent 条目已有活动（queued）时重复的 upsert 不再入队。
func TestEngineSubmitIdempotent(t *testing.T) {
	engine, _, mock, _, _ := newEngineFixture(t, nil)
	ctx := context.Background()

	cs := ChangeSet{SyncRootID: "r1", Changes: []StableChange{
		{SyncRootID: "r1", Kind: ChangeUpsert, RelPath: "a.txt", Size: 5, Mtime: 100},
	}}
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("首次 Submit 失败: %v", err)
	}
	if n := mock.count(model.TransferUpload); n != 1 {
		t.Fatalf("首次应提交 1 个任务，实际 %d", n)
	}

	// 同一条变更再次到达（例如管线回放）：跳过，不重复入队。
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("二次 Submit 失败: %v", err)
	}
	if n := mock.count(model.TransferUpload); n != 1 {
		t.Fatalf("重复变更不应再次入队，实际 %d 个任务", n)
	}
	st := engine.Stats()
	if st["tasks_skipped"] != 1 {
		t.Fatalf("tasks_skipped = %d，期望 1", st["tasks_skipped"])
	}
}

// TestEngineDeletePropagation 本地删除 + 有基线 + mirror → pending_delete，
// 且不提交任何传输任务（删除动作由 T-15 删除策略裁决后执行）。
func TestEngineDeletePropagation(t *testing.T) {
	engine, db, mock, _, _ := newEngineFixture(t, nil)
	ctx := context.Background()

	seedCloudNode(t, db, "gone.txt", 5, 100)
	seedBaseState(t, db, "gone.txt", 100)

	cs := ChangeSet{SyncRootID: "r1", Changes: []StableChange{
		{SyncRootID: "r1", Kind: ChangeDelete, RelPath: "gone.txt"},
	}}
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}

	row, err := db.SyncStates().Get(ctx, "r1", "gone.txt")
	if err != nil {
		t.Fatalf("状态行缺失: %v", err)
	}
	if row.SyncState != model.StatePendingDelete {
		t.Fatalf("状态 = %s，期望 pending_delete", row.SyncState)
	}
	if len(mock.tasks) != 0 {
		t.Fatalf("pending_delete 不应提交传输任务，实际 %d", len(mock.tasks))
	}
}

// TestEngineLocalNewDirSubmitsMkdir 本地新建**目录**的实时事件必须产出
// mkdir 任务（P0 十六轮）：此前被当文件上传，驱动回 PARAM_CLOUD_NOT_DIR，
// 行落 failed，用户看到"新建文件夹同步失败"。
func TestEngineLocalNewDirSubmitsMkdir(t *testing.T) {
	engine, db, mock, dir, _ := newEngineFixture(t, nil)
	ctx := context.Background()

	// 真目录（isLocalDir 以 stat 为准）+ 目录级提示事件。
	if err := os.MkdirAll(filepath.Join(dir, "新文件夹", "子目录"), 0o755); err != nil {
		t.Fatal(err)
	}
	cs := ChangeSet{SyncRootID: "r1", Changes: []StableChange{
		{SyncRootID: "r1", Kind: ChangeSubtree, RelPath: "新文件夹"},
		{SyncRootID: "r1", Kind: ChangeSubtree, RelPath: "新文件夹/子目录"},
	}}
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}

	if n := mock.count(model.TransferMkdir); n != 2 {
		t.Fatalf("应提交 2 个建目录任务，实际 %d（上传 %d）", n, mock.count(model.TransferUpload))
	}
	if n := mock.count(model.TransferUpload); n != 0 {
		t.Fatalf("目录不得走上传任务，实际 %d", n)
	}
	for _, task := range mock.tasks {
		// 对账/引擎产出的是账号内相对路径（提交器负责补 /drive/alias 前缀）。
		if task.DstPath != "新文件夹" && task.DstPath != "新文件夹/子目录" {
			t.Fatalf("mkdir 任务的 DstPath 口径错误: %q", task.DstPath)
		}
	}
	row, err := db.SyncStates().Get(ctx, "r1", "新文件夹")
	if err != nil || row == nil {
		t.Fatalf("目录状态行缺失: %v", err)
	}
	if !row.IsDir {
		t.Fatal("目录行的 is_dir 必须为 true（否则 UI 画成文件）")
	}
	if row.SyncState != model.StatePendingUpload || row.TransferState != model.SubQueued {
		t.Fatalf("目录行应 pending_upload/queued: %s/%s", row.SyncState, row.TransferState)
	}
}

// TestEngineCloudNewTriggersDownload 云端新增（索引有、本地无）→ pending_download + 下载任务。
func TestEngineCloudNewTriggersDownload(t *testing.T) {
	engine, db, mock, dir, _ := newEngineFixture(t, nil)
	ctx := context.Background()

	seedCloudNode(t, db, "new.pdf", 1024, 200)

	cs := ChangeSet{SyncRootID: "r1", Changes: []StableChange{
		{SyncRootID: "r1", Kind: ChangeRecheck, RelPath: "new.pdf"},
	}}
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}

	row, err := db.SyncStates().Get(ctx, "r1", "new.pdf")
	if err != nil {
		t.Fatalf("状态行缺失: %v", err)
	}
	if row.SyncState != model.StatePendingDownload {
		t.Fatalf("状态 = %s，期望 pending_download", row.SyncState)
	}
	if mock.count(model.TransferDownload) != 1 {
		t.Fatalf("应提交 1 个下载任务，实际 %d", len(mock.tasks))
	}
	task := mock.tasks[0]
	if task.DstPath != filepath.Join(dir, "new.pdf") {
		t.Fatalf("下载目标路径错误: %s", task.DstPath)
	}
}

// TestEngineRenameSplitsOldAndNew rename 拆成旧路径（删除语义）与新路径（upsert）两条。
func TestEngineRenameSplitsOldAndNew(t *testing.T) {
	engine, db, mock, dir, _ := newEngineFixture(t, nil)
	ctx := context.Background()

	seedCloudNode(t, db, "old.txt", 5, 100)
	seedBaseState(t, db, "old.txt", 100)

	// 新路径落盘（rename 的 NEW 半边本地真实存在）。
	writeTestFile(t, filepath.Join(dir, "new.txt"), "moved")

	cs := ChangeSet{SyncRootID: "r1", Changes: []StableChange{
		{SyncRootID: "r1", Kind: ChangeRename, RelPath: "new.txt", FromRelPath: "old.txt",
			Size: 5, Mtime: 100},
	}}
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}

	// 旧路径：云端在 + 基线在 + 本地消失 → pending_delete。
	oldRow, err := db.SyncStates().Get(ctx, "r1", "old.txt")
	if err != nil {
		t.Fatalf("旧路径状态行缺失: %v", err)
	}
	if oldRow.SyncState != model.StatePendingDelete {
		t.Fatalf("旧路径状态 = %s，期望 pending_delete", oldRow.SyncState)
	}

	// 新路径：云端无 + 本地在 → pending_upload（等 T-14/T-15 决定 move 或 copy）。
	newRow, err := db.SyncStates().Get(ctx, "r1", "new.txt")
	if err != nil {
		t.Fatalf("新路径状态行缺失: %v", err)
	}
	if newRow.SyncState != model.StatePendingUpload {
		t.Fatalf("新路径状态 = %s，期望 pending_upload", newRow.SyncState)
	}
	if mock.count(model.TransferUpload) != 1 {
		t.Fatalf("新路径应提交 1 个上传任务，实际 %d", len(mock.tasks))
	}
}

// TestEngineUnknownRootRejected 不存在的同步盘 ID 返回错误（不静默吞）。
func TestEngineUnknownRootRejected(t *testing.T) {
	engine, _, _, _, _ := newEngineFixture(t, nil)
	cs := ChangeSet{SyncRootID: "nope", Changes: []StableChange{
		{SyncRootID: "nope", Kind: ChangeUpsert, RelPath: "x.txt"},
	}}
	if err := engine.Submit(context.Background(), cs); err == nil {
		t.Fatal("未知同步盘应返回错误")
	}
}

// 编译期守住 FeedRaw 的 usn 依赖（与 intake 测试同源，防止误删 import）。
var _ = usn.ReasonFileCreate

// activeAwareMock 实现 ActiveKeySource 的提交器（陈旧活动态自愈测试用）。
type activeAwareMock struct {
	mockTransfers
	active map[string]bool
}

func (m *activeAwareMock) ActiveFileKeys(_ context.Context, _ string) (map[string]bool, error) {
	return m.active, nil
}

// TestEngineActiveKeySkipsEnqueue 队列里确有该 FileKey（活动任务）时不再入队。
//
// 与 TestEngineSubmitIdempotent 的区别：那条走的是"提交器未实现 ActiveKeySource →
// 保守视为在途"的兜底分支，**不验证按键判定**。本条给出真实键集合：
//   - 键在集合里 → 0 个新任务（2026-12-10 重复入队的正向闸门）；
//   - 键不在集合里 → 自愈重提交（见 TestEngineStaleActivitySelfHeal）。
func TestEngineActiveKeySkipsEnqueue(t *testing.T) {
	engine, db, _, _, _ := newEngineFixture(t, func(o *StateEngineOptions) {
		o.Transfers = &activeAwareMock{active: map[string]bool{"r1:inflight.txt": true}}
	})
	ctx := context.Background()
	root, err := db.SyncRoots().Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "inflight.txt", SyncState: model.StatePendingUpload,
		TransferState: model.SubQueued, CacheState: model.CacheUncached, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root.LocalPath, "inflight.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := ChangeSet{SyncRootID: "r1", Changes: []StableChange{
		{SyncRootID: "r1", Kind: ChangeUpsert, RelPath: "inflight.txt", Size: 5, Mtime: 200},
	}}
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if n := engine.opts.Transfers.(*activeAwareMock).count(model.TransferUpload); n != 0 {
		t.Fatalf("在途任务已存在时不得重复入队，实际 %d 个新任务", n)
	}
}

// TestEngineStaleActivitySelfHeal 陈旧 queued 行（任务已终态/提交失败遗留）自愈：
// 队列里没有对应活动任务时，重新提交（P0 十轮）。
func TestEngineStaleActivitySelfHeal(t *testing.T) {
	engine, db, _, _, _ := newEngineFixture(t, func(o *StateEngineOptions) {
		o.Transfers = &activeAwareMock{active: map[string]bool{}} // 队列无任务
	})
	ctx := context.Background()
	root, err := db.SyncRoots().Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	// 预置一条陈旧 queued 行。
	if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "stale.txt", SyncState: model.StatePendingUpload,
		TransferState: model.SubQueued, CacheState: model.CacheUncached, UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// 本地写真文件，触发 upsert 变更。
	if err := os.WriteFile(filepath.Join(root.LocalPath, "stale.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := ChangeSet{SyncRootID: "r1", Changes: []StableChange{
		{SyncRootID: "r1", Kind: ChangeUpsert, RelPath: "stale.txt", Size: 5, Mtime: 200},
	}}
	if err := engine.Submit(ctx, cs); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	mt := engine.opts.Transfers.(*activeAwareMock)
	if mt.count(model.TransferUpload) != 1 {
		t.Fatalf("陈旧活动态应自愈并重新提交，实际任务数=%d", mt.count(model.TransferUpload))
	}
}
