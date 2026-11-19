package sync

// e2e_scenarios_test.go：T-17 M2 端到端集成测试（20 组同步场景，表驱动）。
//
// 组合面（全部接同一 store / mock transport / 假时钟）：
//
//	Intake（假时钟 + 假 Resolver + 真 stat）→ StateEngine → ConflictService
//	→ DeleteExecutor → Reconciler（fakeCloud 内存云端 + 真 sqlite + 真临时目录）
//
// 每组场景独立 fixture（独立 sqlite + 独立临时目录），断言三件事：
// 最终 sync_state 状态面、传输任务数（mock.tasks）、文件系统/云端终态。
//
// 平台：跨平台（不依赖真 USN / 注册表）；真 USN journal 溢出触发侧由
// watcher_windows_test.go 覆盖，本文件对"溢出→对账自愈"做效果级验证。
//
// 场景 → 验收映射（SRS §11）：
//	UAT-10（同步盘创建与状态）→ 场景 05/06/11/15 的状态面断言 + API 层
//	  TestSyncRootCreateReconcileE2E（handlers_sync_test.go，真实 HTTP 链路）；
//	UAT-11（双向同步基本流程）→ 场景 01/02/03/04/05/06/07/08 的端到端链路。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// e2eMtime 是场景的基准 mtime（与 fixture 假时钟同基准：1700000000000）。
const e2eMtime = int64(1700000000000)

// ---- 云端删除/改名/复制的 fake 实现（ConflictCloudOps + CloudDeleter + CloudMover）----

type fakeCloudOps struct {
	fc      *fakeCloud
	deletes []string // "rel(trash=bool)"
	moves   []string // "from->to"
}

func (o *fakeCloudOps) Delete(_ context.Context, p model.CloudPath, trash bool) error {
	o.fc.mu.Lock()
	defer o.fc.mu.Unlock()
	dir, name := dropLast(p.RelPath), lastSeg(p.RelPath)
	entries := o.fc.dirs[dir]
	for i, e := range entries {
		if e.Name == name {
			o.fc.dirs[dir] = append(entries[:i:i], entries[i+1:]...)
			o.deletes = append(o.deletes, fmt.Sprintf("%s(trash=%v)", p.RelPath, trash))
			return nil
		}
	}
	return model.E(model.CodeCloudNotFound, "云端条目不存在: %s", p.RelPath)
}

func (o *fakeCloudOps) Move(_ context.Context, from, to model.CloudPath) error {
	o.fc.mu.Lock()
	defer o.fc.mu.Unlock()
	fdir, fname := dropLast(from.RelPath), lastSeg(from.RelPath)
	entries := o.fc.dirs[fdir]
	for i, e := range entries {
		if e.Name == fname {
			o.fc.dirs[fdir] = append(entries[:i:i], entries[i+1:]...)
			tdir := dropLast(to.RelPath)
			if _, ok := o.fc.dirs[tdir]; !ok && tdir != "" {
				o.fc.dirs[tdir] = []model.CloudEntry{}
			}
			ne := e
			ne.Name = lastSeg(to.RelPath)
			o.fc.dirs[tdir] = append(o.fc.dirs[tdir], ne)
			o.moves = append(o.moves, from.RelPath+"->"+to.RelPath)
			return nil
		}
	}
	return model.E(model.CodeCloudNotFound, "云端条目不存在: %s", from.RelPath)
}

func (o *fakeCloudOps) Copy(_ context.Context, src, dst model.CloudPath) error {
	o.fc.mu.Lock()
	defer o.fc.mu.Unlock()
	o.moves = append(o.moves, "copy:"+src.RelPath+"->"+dst.RelPath)
	return nil
}

// ---- fakeCloud 的测试辅助（同包直改 dirs，测试文件独占使用）----

func fcHasFile(fc *fakeCloud, dir, name string) bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	for _, e := range fc.dirs[dir] {
		if e.Name == name {
			return true
		}
	}
	return false
}

// fcSetFile 修改（或新增）云端文件条目的 size/mtime。
func fcSetFile(fc *fakeCloud, dir, name string, size, mtime int64) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	for i := range fc.dirs[dir] {
		if fc.dirs[dir][i].Name == name && !fc.dirs[dir][i].IsDir {
			fc.dirs[dir][i].Size = size
			fc.dirs[dir][i].SizeKnown = true
			fc.dirs[dir][i].Mtime = mtime
			return
		}
	}
	fc.dirs[dir] = append(fc.dirs[dir], model.CloudEntry{
		Name: name, IsDir: false, Size: size, SizeKnown: true, Mtime: mtime,
	})
}

// ---- e2e 环境与断言工具 ----

type e2eEnv struct {
	t      *testing.T
	db     *sqlite.DB
	rc     *Reconciler
	eng    *StateEngine
	svc    *ConflictService
	del    *DeleteExecutor
	fc     *fakeCloud
	ops    *fakeCloudOps
	mock   *mockTransfers
	dir    string
	clock  *fakeClock
	rootID string
}

// newE2EFixture 构造端到端环境：真 sqlite（独立目录）+ fakeCloud + fake 云端
// 操作适配 + mock transport + 假时钟，五件套（Reconciler/StateEngine/
// ConflictService/DeleteExecutor/fakeCloudOps）共享同一 store。
func newE2EFixture(t *testing.T, excludeRules string, dp model.DeletePolicy,
	rcOpts func(*ReconcilerOptions), engOpts ...func(*StateEngineOptions)) *e2eEnv {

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
	if dp == "" {
		dp = model.DeleteMirror
	}
	if err := db.SyncRoots().Create(ctx, &model.SyncRoot{
		ID: "r1", AccountID: "acc1", CloudRelPath: "", LocalPath: rootDir,
		Direction: model.DirBidir, DeletePolicy: dp,
		ConflictPolicy: model.ConflictKeepBoth, ExcludeRules: excludeRules,
		State: model.SyncRootActive,
	}); err != nil {
		t.Fatalf("创建同步盘失败: %v", err)
	}

	clock := &fakeClock{t: time.Unix(1700000000, 0)} // 2023-11-14 22:13:20 UTC
	fc := newFakeCloud()
	ops := &fakeCloudOps{fc: fc}
	mock := &mockTransfers{}

	svc, err := NewConflictService(ConflictServiceOptions{
		Store: db, Transfers: mock, CloudOps: ops, CloudTrash: true,
		DeviceName: "TEST-PC", Now: clock.Now,
	})
	if err != nil {
		t.Fatalf("构造 ConflictService 失败: %v", err)
	}
	eng, err := NewStateEngine(StateEngineOptions{
		Store: db, Transfers: mock, Conflicts: svc, CloudMover: ops,
		Now: func() int64 { return clock.Now().UnixMilli() },
	})
	if err != nil {
		t.Fatalf("构造 StateEngine 失败: %v", err)
	}
	for _, f := range engOpts {
		f(&eng.opts) // smoke 等长跑场景注入有界 Transfers（mock.tasks 无界累积会污染内存断言）
	}
	ro := ReconcilerOptions{
		Store: db, Lister: fc, Transfers: mock,
		Now: func() int64 { return clock.Now().UnixMilli() },
	}
	if rcOpts != nil {
		rcOpts(&ro)
	}
	rc, err := NewReconciler(ro)
	if err != nil {
		t.Fatalf("构造 Reconciler 失败: %v", err)
	}
	del, err := NewDeleteExecutor(DeleteExecutorOptions{
		Store: db, Cloud: ops, CloudTrash: true, Now: clock.Now,
	})
	if err != nil {
		t.Fatalf("构造 DeleteExecutor 失败: %v", err)
	}

	return &e2eEnv{
		t: t, db: db, rc: rc, eng: eng, svc: svc, del: del,
		fc: fc, ops: ops, mock: mock, dir: rootDir, clock: clock, rootID: "r1",
	}
}

// root 取同步盘配置（多数执行器入参）。
func (env *e2eEnv) root() *model.SyncRoot {
	env.t.Helper()
	r, err := env.db.SyncRoots().Get(context.Background(), env.rootID)
	if err != nil {
		env.t.Fatalf("读同步盘失败: %v", err)
	}
	return r
}

// newIntake 构造接在本环境引擎上的 T-12 管线（假时钟共享）。
func (env *e2eEnv) newIntake(mutate func(*Options)) *Intake {
	env.t.Helper()
	opts := Options{
		Roots: []RootInfo{{ID: env.rootID, VolumeID: 1, RootFRN: 100, LocalPath: env.dir}},
		Sink:  env.eng,
		Now:   env.clock.Now,
	}
	if mutate != nil {
		mutate(&opts)
	}
	in, err := New(opts)
	if err != nil {
		env.t.Fatalf("构造 Intake 失败: %v", err)
	}
	return in
}

// driveLocalUpsert 走完整 T-12 管线提交一次本地写入：
// 写文件 → FeedRaw(modify) → 去抖 800ms → Pump → 双采样 500ms → Pump。
func (env *e2eEnv) driveLocalUpsert(frn uint64, rel, content string, mtime int64) {
	env.t.Helper()
	writeLocal(env.t, env.dir, rel, content, mtime)
	in := env.newIntake(func(o *Options) {
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{
			frn: {rootID: env.rootID, rel: rel},
		}}
	})
	if err := in.FeedRaw([]RawEvent{evModify(frn, lastSeg(rel))}); err != nil {
		env.t.Fatalf("Feed 失败: %v", err)
	}
	env.clock.Advance(800 * time.Millisecond)
	if err := in.Pump(); err != nil {
		env.t.Fatalf("Pump#1 失败: %v", err)
	}
	env.clock.Advance(500 * time.Millisecond)
	if err := in.Pump(); err != nil {
		env.t.Fatalf("Pump#2 失败: %v", err)
	}
}

// submit 是引擎直驱入口（ChangeSet 消费面）。
func (env *e2eEnv) submit(changes ...StableChange) {
	env.t.Helper()
	if err := env.eng.Submit(context.Background(),
		ChangeSet{SyncRootID: env.rootID, Changes: changes}); err != nil {
		env.t.Fatalf("引擎 Submit 失败: %v", err)
	}
}

// mustState 断言某路径的同步状态并返回状态行。
func mustState(t *testing.T, env *e2eEnv, rel string, want model.SyncState) *model.SyncStateRow {
	t.Helper()
	row, err := env.db.SyncStates().Get(context.Background(), env.rootID, rel)
	if err != nil {
		t.Fatalf("状态行缺失 %s: %v", rel, err)
	}
	if row.SyncState != want {
		t.Fatalf("状态 %s = %s，期望 %s", rel, row.SyncState, want)
	}
	return row
}

// noState 断言某路径没有状态行。
func noState(t *testing.T, env *e2eEnv, rel string) {
	t.Helper()
	if _, err := env.db.SyncStates().Get(context.Background(), env.rootID, rel); err == nil {
		t.Fatalf("路径 %s 不应有状态行", rel)
	}
}

// localExists 断言本地文件存在/不存在。
func assertLocal(t *testing.T, dir, rel string, want bool) {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
	if want && err != nil {
		t.Fatalf("本地应存在 %s: %v", rel, err)
	}
	if !want && err == nil {
		t.Fatalf("本地不应存在 %s", rel)
	}
}

// ---- ChangeSink 探针：透传引擎并记录 upsert 变更（管线级断言用）----

type e2eSinkProbe struct {
	inner ChangeSink
	ups   []StableChange
	subs  []StableChange
}

func (p *e2eSinkProbe) Submit(_ context.Context, cs ChangeSet) error {
	for _, c := range cs.Changes {
		switch c.Kind {
		case ChangeUpsert:
			p.ups = append(p.ups, c)
		case ChangeSubtree:
			p.subs = append(p.subs, c)
		}
	}
	return p.inner.Submit(context.Background(), cs)
}

// sharingProber 是恒定"独占句柄"的假探测器（copy_on_upload 场景）。
type sharingProber struct{}

func (sharingProber) Sample(string) SampleResult {
	return SampleResult{Exists: true, Size: 5, Mtime: e2eMtime, SharingViolation: true}
}

// ---- 场景表 ----

type e2eCase struct {
	name         string
	exclude      string // 同步盘 ExcludeRules
	deletePolicy model.DeletePolicy
	rcOpts       func(*ReconcilerOptions)
	run          func(t *testing.T, env *e2eEnv)
}

// TestE2EScenarios 跑全部 20 组场景（每组独立 fixture）。
func TestE2EScenarios(t *testing.T) {
	cases := []e2eCase{
		{name: "01_本地新建_上传", run: caseLocalNewUpload},
		{name: "02_本地修改_再上传", run: caseLocalModifyReupload},
		{name: "03_本地删除_按策略删云端", run: caseLocalDeleteMirror},
		{name: "04_本地重命名_云端改名零流量", run: caseLocalRenameCloudMove},
		{name: "05_云端新增_下载", run: caseCloudNewDownload},
		{name: "06_云端修改_下载", run: caseCloudModifyDownload},
		{name: "07_云端删除_按策略删本地safe", deletePolicy: model.DeleteSafe, run: caseCloudDeleteSafeTrash},
		{name: "08_双端改_冲突keep_both落地", run: caseBothModifiedKeepBoth},
		{name: "09_双端同名新增_冲突", run: caseBothCreateConflict},
		{name: "10_51文件批量删除_确认门", run: caseBatchDeleteConfirmGate},
		{name: "11_排除规则目录变更_ignored不上传", exclude: "node_modules\n*.log", run: caseExcludeRulesIgnored},
		{name: "12_仅大小写改名_两步零上传", run: caseCaseOnlyRename},
		{name: "13_独占句柄_copy_on_upload", run: caseExclusiveHandleCopyOnUpload},
		{name: "14_空文件", run: caseEmptyFile},
		{name: "15_中文文件名", run: caseChineseNames},
		{name: "16_深目录超64层_归一化拒绝", run: caseDeepDirectoryBoundary},
		{name: "17_事件风暴_子树降级_对账兜底", run: caseStormSubtreeDowngrade},
		{name: "18_对账中断续跑", rcOpts: func(o *ReconcilerOptions) { o.ListConcurrency = 1 },
			run: caseReconcileInterruptResume},
		{name: "19_journal溢出_全量对账自愈", run: caseJournalOverflowSelfHeal},
		{name: "20_重启恢复_票据游标队列", rcOpts: func(o *ReconcilerOptions) { o.ListConcurrency = 1 },
			run: caseRestartRecovery},
	}
	for i := range cases {
		tc := cases[i]
		t.Run(tc.name, func(t *testing.T) {
			env := newE2EFixture(t, tc.exclude, tc.deletePolicy, tc.rcOpts)
			tc.run(t, env)
		})
	}
}

// ---- 场景实现 ----

// 01 本地新建 → 上传：全管线（USN 事件 → 去抖 → 双采样 → 引擎 → 任务）。
func caseLocalNewUpload(t *testing.T, env *e2eEnv) {
	env.driveLocalUpsert(200, "new.txt", "hello", e2eMtime)
	row := mustState(t, env, "new.txt", model.StatePendingUpload)
	if row.TransferState != model.SubQueued {
		t.Fatalf("传输子状态 = %s，期望 queued", row.TransferState)
	}
	if env.mock.count(model.TransferUpload) != 1 {
		t.Fatalf("应提交 1 个上传任务，实际 %d", env.mock.count(model.TransferUpload))
	}
	if env.mock.tasks[0].FileKey != "r1:new.txt" || env.mock.tasks[0].Size != 5 {
		t.Fatalf("任务字段错误: %+v", env.mock.tasks[0])
	}
}

// 02 本地修改 → 再上传：有基线（曾同步过）→ localChanged。
func caseLocalModifyReupload(t *testing.T, env *e2eEnv) {
	seedCloudNode(t, env.db, "a.txt", 5, e2eMtime)
	seedBaseState(t, env.db, "a.txt", e2eMtime)
	env.driveLocalUpsert(201, "a.txt", "brand-new-content", e2eMtime+1000)
	mustState(t, env, "a.txt", model.StatePendingUpload)
	if env.mock.count(model.TransferUpload) != 1 || env.mock.count(model.TransferDownload) != 0 {
		t.Fatalf("任务数错误: up=%d down=%d", env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload))
	}
}

// 03 本地删除 → 按策略删云端（mirror）：pending_delete → 删除传播 → 云端回收站。
func caseLocalDeleteMirror(t *testing.T, env *e2eEnv) {
	seedCloudNode(t, env.db, "gone.txt", 4, e2eMtime)
	seedBaseState(t, env.db, "gone.txt", e2eMtime)
	env.fc.addFile("", "gone.txt", 4, e2eMtime) // 云端条目（fakeCloud 面）
	env.submit(StableChange{SyncRootID: env.rootID, Kind: ChangeDelete, RelPath: "gone.txt"})
	mustState(t, env, "gone.txt", model.StatePendingDelete)
	if env.mock.count(model.TransferUpload) != 0 {
		t.Fatal("pending_delete 不应产生传输任务")
	}

	// 第 1 轮删除传播：云端条目进入回收站删除 + 墓碑收尾。
	if err := env.del.ProcessPendingDeletes(context.Background(), env.root(), ""); err != nil {
		t.Fatalf("删除传播失败: %v", err)
	}
	if fcHasFile(env.fc, "", "gone.txt") {
		t.Fatal("云端条目应已删除")
	}
	if len(env.ops.deletes) != 1 || !strings.Contains(env.ops.deletes[0], "trash=true") {
		t.Fatalf("云端删除应走回收站: %v", env.ops.deletes)
	}
	mustState(t, env, "gone.txt", model.StateSynced) // 墓碑
	assertLocal(t, env.dir, "gone.txt", false)

	// 第 2 轮：幂等无动作（不再重复消费）。
	if err := env.del.ProcessPendingDeletes(context.Background(), env.root(), ""); err != nil {
		t.Fatalf("二轮删除应幂等: %v", err)
	}
	if len(env.ops.deletes) != 1 {
		t.Fatalf("二轮不应再删云端，实际 %d 次", len(env.ops.deletes))
	}
}

// 04 本地重命名 → 云端改名零流量：CloudMover.Move，0 传输任务。
func caseLocalRenameCloudMove(t *testing.T, env *e2eEnv) {
	seedCloudNode(t, env.db, "old.txt", 5, e2eMtime)
	seedBaseState(t, env.db, "old.txt", e2eMtime)
	env.fc.addFile("", "old.txt", 5, e2eMtime)
	// 本地改名已发生：os.Rename（管线只上报 ChangeRename）。
	writeLocal(t, env.dir, "old.txt", "moved", e2eMtime)
	if err := os.Rename(filepath.Join(env.dir, "old.txt"), filepath.Join(env.dir, "new.txt")); err != nil {
		t.Fatal(err)
	}

	env.submit(StableChange{SyncRootID: env.rootID, Kind: ChangeRename,
		RelPath: "new.txt", FromRelPath: "old.txt", Size: 5, Mtime: e2eMtime})

	if up, down := env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload); up != 0 || down != 0 {
		t.Fatalf("纯改名应零流量（0 任务），实际 up=%d down=%d", up, down)
	}
	if len(env.ops.moves) != 1 || env.ops.moves[0] != "old.txt->new.txt" {
		t.Fatalf("云端应执行一次 Move: %v", env.ops.moves)
	}
	if fcHasFile(env.fc, "", "old.txt") || !fcHasFile(env.fc, "", "new.txt") {
		t.Fatal("云端终态应为 new.txt")
	}
	mustState(t, env, "new.txt", model.StateSynced)
	mustState(t, env, "old.txt", model.StateSynced) // 旧路径墓碑
}

// 05 云端新增 → 下载：增量对账 1 周期内发现。
func caseCloudNewDownload(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	if _, err := env.rc.Run(ctx, env.rootID, ModeFull); err != nil {
		t.Fatalf("首次 Run 失败: %v", err)
	}
	env.fc.addFile("", "new.pdf", 1024, e2eMtime+5000)
	env.clock.Advance(time.Duration(model.DefaultPollIntervalSec)*time.Second + 10*time.Second)
	rep, err := env.rc.PollOnce(ctx, env.rootID)
	if err != nil {
		t.Fatalf("PollOnce 失败: %v", err)
	}
	if rep.OnlyCloud != 1 {
		t.Fatalf("应发现 1 个仅云端条目: %+v", rep)
	}
	mustState(t, env, "new.pdf", model.StatePendingDownload)
	if env.mock.count(model.TransferDownload) != 1 {
		t.Fatalf("应提交 1 个下载任务，实际 %d", env.mock.count(model.TransferDownload))
	}
}

// 06 云端修改 → 下载：有基线 → cloudChanged。
func caseCloudModifyDownload(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	seedBaseState(t, env.db, "a.txt", e2eMtime) // Run 会保留已有行的 Base
	writeLocal(t, env.dir, "a.txt", "hello", e2eMtime)
	env.fc.addFile("", "a.txt", 5, e2eMtime)
	if _, err := env.rc.Run(ctx, env.rootID, ModeFull); err != nil {
		t.Fatalf("首次 Run 失败: %v", err)
	}
	mustState(t, env, "a.txt", model.StateSynced)

	fcSetFile(env.fc, "", "a.txt", 20, e2eMtime+500)
	env.clock.Advance(time.Duration(model.DefaultPollIntervalSec) * time.Second)
	if _, err := env.rc.PollOnce(ctx, env.rootID); err != nil {
		t.Fatalf("PollOnce 失败: %v", err)
	}
	mustState(t, env, "a.txt", model.StatePendingDownload)
	if env.mock.count(model.TransferDownload) != 1 {
		t.Fatalf("应提交 1 个下载任务，实际 %d", env.mock.count(model.TransferDownload))
	}
}

// 07 云端删除 → 按策略删本地（safe）：本地进回收站（.cloudsync-trash/{日期}/）。
func caseCloudDeleteSafeTrash(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	seedBaseState(t, env.db, "gone.txt", e2eMtime)
	writeLocal(t, env.dir, "gone.txt", "precious", e2eMtime)
	env.fc.addFile("", "gone.txt", 8, e2eMtime)
	if _, err := env.rc.Run(ctx, env.rootID, ModeFull); err != nil {
		t.Fatalf("首次 Run 失败: %v", err)
	}
	mustState(t, env, "gone.txt", model.StateSynced)

	env.fc.removeFile("", "gone.txt")
	env.clock.Advance(time.Duration(model.DefaultPollIntervalSec) * time.Second)
	rep, err := env.rc.PollOnce(ctx, env.rootID)
	if err != nil {
		t.Fatalf("PollOnce 失败: %v", err)
	}
	if rep.PendingDelete != 1 {
		t.Fatalf("云端删除应触发 pending_delete: %+v", rep)
	}
	if len(env.ops.deletes) != 0 {
		t.Fatal("云端已删，不应再删云端")
	}

	// 删除传播（safe）：本地移入回收站，绝不静默删除（NFR-23）。
	if err := env.del.ProcessPendingDeletes(ctx, env.root(), ""); err != nil {
		t.Fatalf("删除传播失败: %v", err)
	}
	assertLocal(t, env.dir, "gone.txt", false)
	// 回收站日期桶取执行器时钟的本地日（fakeClock 基于本地时区的 Unix 时刻）。
	trashPath := filepath.Join(env.dir, ".cloudsync-trash",
		env.clock.Now().Format("2006-01-02"), "gone.txt")
	body, rerr := os.ReadFile(trashPath)
	if rerr != nil {
		t.Fatalf("回收站文件缺失: %v", rerr)
	}
	if string(body) != "precious" {
		t.Fatalf("回收站内容不符: %q", body)
	}
	mustState(t, env, "gone.txt", model.StateSynced)
}

// 08 双端改 → 冲突 + keep_both 裁决落地：副本改名 + 副本上传 + 原名下载，
// 裁决 keep_both 后双行 synced。
func caseBothModifiedKeepBoth(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	seedCloudNode(t, env.db, "doc.txt", 10, e2eMtime+200)
	seedBaseState(t, env.db, "doc.txt", e2eMtime)
	writeLocal(t, env.dir, "doc.txt", "local-version!!", e2eMtime+1000)

	env.submit(StableChange{SyncRootID: env.rootID, Kind: ChangeUpsert,
		RelPath: "doc.txt", Size: 14, Mtime: e2eMtime + 1000})

	rec, err := env.db.Conflicts().GetOpenByPath(ctx, env.rootID, "doc.txt")
	if err != nil {
		t.Fatalf("应产生 open 冲突记录: %v", err)
	}
	if rec.KeepCopyPath == "" {
		t.Fatalf("keep_both 应生成副本: %+v", rec)
	}
	// 本地终态：原路径已被改名为副本（本地修改版保留）。
	assertLocal(t, env.dir, "doc.txt", false)
	body, rerr := os.ReadFile(filepath.Join(env.dir, filepath.FromSlash(rec.KeepCopyPath)))
	if rerr != nil || string(body) != "local-version!!" {
		t.Fatalf("副本文件缺失/内容不符: %v %q", rerr, body)
	}
	if !strings.Contains(rec.KeepCopyPath, "冲突副本") {
		t.Fatalf("副本命名应符合 SDD 规则: %s", rec.KeepCopyPath)
	}
	mustState(t, env, "doc.txt", model.StateConflict)
	if env.mock.count(model.TransferUpload) != 1 || env.mock.count(model.TransferDownload) != 1 {
		t.Fatalf("keep_both 应提交副本上传 + 原名下载: up=%d down=%d",
			env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload))
	}

	// 用户裁决 keep_both：维持现状，双行 synced。
	if err := env.svc.Resolve(ctx, rec.ID, model.ResolveKeepBoth); err != nil {
		t.Fatalf("Resolve 失败: %v", err)
	}
	mustState(t, env, "doc.txt", model.StateSynced)
	mustState(t, env, rec.KeepCopyPath, model.StateSynced)
	if _, err := env.db.Conflicts().GetOpenByPath(ctx, env.rootID, "doc.txt"); err == nil {
		t.Fatal("裁决后不应再有 open 记录")
	}
}

// 09 双端同名新增 → 冲突（无基线、指纹不同，Q11：不静默覆盖）。
func caseBothCreateConflict(t *testing.T, env *e2eEnv) {
	seedCloudNode(t, env.db, "same.txt", 5, e2eMtime)
	writeLocal(t, env.dir, "same.txt", "nine-bytes!", e2eMtime+100)

	env.submit(StableChange{SyncRootID: env.rootID, Kind: ChangeUpsert,
		RelPath: "same.txt", Size: 10, Mtime: e2eMtime + 100})

	ctx := context.Background()
	rec, err := env.db.Conflicts().GetOpenByPath(ctx, env.rootID, "same.txt")
	if err != nil {
		t.Fatalf("双端同名新增应判冲突: %v", err)
	}
	assertLocal(t, env.dir, "same.txt", false) // 本地版已改名为副本
	assertLocal(t, env.dir, rec.KeepCopyPath, true)
	if env.mock.count(model.TransferUpload) != 1 || env.mock.count(model.TransferDownload) != 1 {
		t.Fatalf("冲突落地任务数错误: %d/%d", env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload))
	}
}

// 10 51 文件批量删除 → 确认门（SRS FR-36：>50 必触发）。
func caseBatchDeleteConfirmGate(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	const n = 51
	changes := make([]StableChange, 0, n)
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("f%02d.txt", i)
		seedCloudNode(t, env.db, rel, 10, e2eMtime)
		seedBaseState(t, env.db, rel, e2eMtime)
		env.fc.addFile("", rel, 10, e2eMtime) // 云端条目（fakeCloud 面）
		changes = append(changes, StableChange{SyncRootID: env.rootID, Kind: ChangeDelete, RelPath: rel})
	}
	env.submit(changes...)

	// 空 token → SYS_CONFIRM_REQUIRED。
	err := env.del.ProcessPendingDeletes(ctx, env.root(), "")
	if model.CodeOf(err) != model.CodeSysConfirmRequired {
		t.Fatalf("应触发确认门，实际 err=%v", err)
	}
	// 伪造 token → SYS_CONFIRM_STALE。
	err = env.del.ProcessPendingDeletes(ctx, env.root(), "deadbeef")
	if model.CodeOf(err) != model.CodeSysConfirmStale {
		t.Fatalf("伪造 token 应 SYS_CONFIRM_STALE，实际 err=%v", err)
	}
	// 用确定性摘要 token 执行。
	plan, perr := env.del.PlanLocalDeletes(ctx, env.root(), changes)
	if perr != nil {
		t.Fatalf("PlanLocalDeletes 失败: %v", perr)
	}
	if !plan.NeedsConfirm || plan.Impact.Files != n {
		t.Fatalf("计划应确认 51 文件: %+v", plan.Impact)
	}
	if err := env.del.ProcessPendingDeletes(ctx, env.root(), plan.ConfirmToken); err != nil {
		t.Fatalf("token 执行失败: %v", err)
	}
	if len(env.ops.deletes) != n {
		t.Fatalf("应删除 51 个云端条目，实际 %d", len(env.ops.deletes))
	}
	for i := 0; i < n; i++ {
		if fcHasFile(env.fc, "", fmt.Sprintf("f%02d.txt", i)) {
			t.Fatalf("f%02d.txt 应已删除", i)
		}
	}
	mustState(t, env, "f00.txt", model.StateSynced)
}

// 11 排除规则目录变更 → ignored 不上传（FR-38）。
func caseExcludeRulesIgnored(t *testing.T, env *e2eEnv) {
	writeLocal(t, env.dir, "keep.txt", "keep", e2eMtime)
	writeLocal(t, env.dir, "node_modules/lib/x.js", "dep", e2eMtime)
	writeLocal(t, env.dir, "cache.log", "log", e2eMtime)
	writeLocal(t, env.dir, "partial.txt.part", "part", e2eMtime)
	env.fc.addDir("node_modules", e2eMtime)
	env.fc.addFile("node_modules", "c.js", 3, e2eMtime)
	env.fc.addFile("", "cloud.txt", 6, e2eMtime)

	rep, err := env.rc.Run(context.Background(), env.rootID, ModeFull)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	// 排除项：本地 4（cache.log、partial.txt.part 内置、node_modules 目录、x.js）
	// + 云端 2（目录、c.js）= 6。
	if rep.Skipped != 6 {
		t.Fatalf("Skipped = %d，期望 6: %+v", rep.Skipped, rep)
	}
	if env.mock.count(model.TransferUpload) != 1 || env.mock.count(model.TransferDownload) != 1 {
		t.Fatalf("排除项不应产生任务: up=%d down=%d",
			env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload))
	}
	mustState(t, env, "keep.txt", model.StatePendingUpload)
	mustState(t, env, "cache.log", model.StateIgnored)
	noState(t, env, "partial.txt.part") // 内置临时项不落行（P0 十四轮）
	mustState(t, env, "node_modules", model.StateIgnored)
	mustState(t, env, "node_modules/lib/x.js", model.StateIgnored)
	noState(t, env, "node_modules/c.js") // 云端排除项不进索引不落行
	if env.mock.tasks[0].FileKey == "r1:node_modules/lib/x.js" {
		t.Fatal("排除项不应入队")
	}
}

// 12 仅大小写改名 → 两步改名零上传（SRS FR-25）。
func caseCaseOnlyRename(t *testing.T, env *e2eEnv) {
	// 管线级：renamemap 配对 CaseOnly 标记。
	pairer := NewRenamePairer(RenameOptions{}, env.clock.Now)
	out := pairer.Feed(NormEvent{SyncRootID: env.rootID, Op: OpRenameOld, FRN: 500, RelPath: "Doc.txt", Size: -1, Mtime: -1})
	out = append(out, pairer.Feed(NormEvent{SyncRootID: env.rootID, Op: OpRenameNew, FRN: 500, RelPath: "doc.txt", Size: -1, Mtime: -1})...)
	if len(out) != 1 || out[0].Op != OpRename || !out[0].CaseOnly {
		t.Fatalf("配对应产出 CaseOnly rename: %+v", out)
	}

	// 引擎级：CaseOnly rename → 云端 Move 零上传。
	seedCloudNode(t, env.db, "Doc.txt", 5, e2eMtime)
	seedBaseState(t, env.db, "Doc.txt", e2eMtime)
	env.fc.addFile("", "Doc.txt", 5, e2eMtime)
	writeLocal(t, env.dir, "doc.txt", "moved", e2eMtime)
	env.submit(StableChange{SyncRootID: env.rootID, Kind: ChangeRename,
		RelPath: "doc.txt", FromRelPath: "Doc.txt", CaseOnly: true, Size: 5, Mtime: e2eMtime})

	if env.mock.count(model.TransferUpload) != 0 || env.mock.count(model.TransferDownload) != 0 {
		t.Fatalf("CaseOnly 改名不应产生传输: up=%d down=%d",
			env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload))
	}
	if !fcHasFile(env.fc, "", "doc.txt") || fcHasFile(env.fc, "", "Doc.txt") {
		t.Fatal("云端终态应为 doc.txt")
	}
	mustState(t, env, "doc.txt", model.StateSynced)
}

// 13 独占句柄 → copy_on_upload：探测耗尽后按当前属性产出（不卡死管线）。
func caseExclusiveHandleCopyOnUpload(t *testing.T, env *e2eEnv) {
	writeLocal(t, env.dir, "locked.db", "12345", e2eMtime)
	probe := &e2eSinkProbe{inner: env.eng}
	in := env.newIntake(func(o *Options) {
		o.Sink = probe
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{600: {rootID: env.rootID, rel: "locked.db"}}}
		o.Stable = StableOptions{Prober: sharingProber{}}
	})
	if err := in.FeedRaw([]RawEvent{evModify(600, "locked.db")}); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	env.clock.Advance(800 * time.Millisecond) // 去抖
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump#1 失败: %v", err)
	}
	for i := 0; i < 8; i++ { // MaxProbe=6 次 + 冗余
		env.clock.Advance(500 * time.Millisecond)
		if err := in.Pump(); err != nil {
			t.Fatalf("Pump#%d 失败: %v", i+2, err)
		}
	}
	if len(probe.ups) != 1 || !probe.ups[0].CopyOnUpload {
		t.Fatalf("应产出 1 条 CopyOnUpload upsert: %+v", probe.ups)
	}
	if got := in.Stats()["copy_on_upload"]; got != 1 {
		t.Fatalf("copy_on_upload 计数 = %d，期望 1", got)
	}
	// 引擎照常入队（transport 层上传前先拷贝——T-17 只验证管线与引擎面）。
	mustState(t, env, "locked.db", model.StatePendingUpload)
	if env.mock.count(model.TransferUpload) != 1 {
		t.Fatalf("应提交 1 个上传任务，实际 %d", env.mock.count(model.TransferUpload))
	}
}

// 14 空文件：size=0 的本地/云端文件正常进状态机与任务（不崩、不丢）。
func caseEmptyFile(t *testing.T, env *e2eEnv) {
	writeLocal(t, env.dir, "empty.txt", "", e2eMtime)
	env.fc.addFile("", "cloud-empty.bin", 0, e2eMtime)

	rep, err := env.rc.Run(context.Background(), env.rootID, ModeFull)
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if rep.OnlyLocal != 1 || rep.OnlyCloud != 1 {
		t.Fatalf("差异计数错误: %+v", rep)
	}
	rowUp := mustState(t, env, "empty.txt", model.StatePendingUpload)
	if env.mock.count(model.TransferUpload) != 1 || env.mock.tasks[0].Size != 0 {
		t.Fatalf("空文件上传任务错误: %+v", env.mock.tasks)
	}
	_ = rowUp
	mustState(t, env, "cloud-empty.bin", model.StatePendingDownload)
	if env.mock.count(model.TransferDownload) != 1 {
		t.Fatal("空文件下载任务缺失")
	}
}

// 15 中文文件名：目录/文件全链路（对账 + 任务路径 + 管线）不乱码不丢失。
func caseChineseNames(t *testing.T, env *e2eEnv) {
	writeLocal(t, env.dir, "文档 目录/报告.txt", "内容", e2eMtime)
	env.fc.addDir("文档 目录", e2eMtime)
	env.fc.addFile("文档 目录", "表格.xlsx", 8, e2eMtime)

	if _, err := env.rc.Run(context.Background(), env.rootID, ModeFull); err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	mustState(t, env, "文档 目录/报告.txt", model.StatePendingUpload)
	mustState(t, env, "文档 目录/表格.xlsx", model.StatePendingDownload)
	if env.mock.count(model.TransferUpload) != 1 || env.mock.count(model.TransferDownload) != 1 {
		t.Fatalf("任务数错误: %d/%d", env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload))
	}
	for _, task := range env.mock.tasks {
		if !strings.Contains(task.SrcPath+task.DstPath, "文档 目录") &&
			!strings.Contains(task.FileKey, "文档 目录") {
			t.Fatalf("任务路径不含中文目录: %+v", task)
		}
	}
	// 管线：中文相对路径的本地变更正常推进。
	env.driveLocalUpsert(300, "笔记.md", "中文内容", e2eMtime)
	mustState(t, env, "笔记.md", model.StatePendingUpload)
}

// 16 深目录 >64 层：FRN 上溯边界外拒绝（丢弃、交对账兜底），边界内正常解析。
func caseDeepDirectoryBoundary(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	// 构造 FRN 链：frn1 = 同步盘根（VolumeID 7），frn2..frn70 逐级子目录。
	const vol = uint64(7)
	entries := make([]model.USNFrnEntry, 0, 70)
	for frn := uint64(2); frn <= 70; frn++ {
		entries = append(entries, model.USNFrnEntry{
			FRN: frn, VolumeID: vol, ParentFRN: frn - 1,
			Name: fmt.Sprintf("s%02d", frn), IsDir: true, UpdatedUSN: int64(frn),
		})
	}
	if err := env.db.USNIndex().Upsert(ctx, entries); err != nil {
		t.Fatalf("写 FRN 索引失败: %v", err)
	}
	nm := NewNormalizer([]RootInfo{{ID: env.rootID, VolumeID: vol, RootFRN: 1, LocalPath: env.dir}},
		env.db.USNIndex())

	// 边界内（63 段）：s02/.../s64 正常解析。
	rootID, rel, ok := nm.Resolve(vol, 64)
	if !ok || rootID != env.rootID ||
		rel != "s02/s03/s04/s05/s06/s07/s08/s09/s10/s11/s12/s13/s14/s15/s16/s17/s18/s19/s20/s21/s22/s23/s24/s25/s26/s27/s28/s29/s30/s31/s32/s33/s34/s35/s36/s37/s38/s39/s40/s41/s42/s43/s44/s45/s46/s47/s48/s49/s50/s51/s52/s53/s54/s55/s56/s57/s58/s59/s60/s61/s62/s63/s64" {
		t.Fatalf("63 段应正常解析: rel=%q ok=%v", rel, ok)
	}
	// 边界外（65 段）：拒绝（ok=false）。
	if _, _, ok := nm.Resolve(vol, 66); ok {
		t.Fatal("超 64 层应拒绝解析")
	}
	// 管线级：边界外事件被丢弃计数（SDD：丢弃，子树待对账）。
	in := env.newIntake(func(o *Options) {
		o.Roots = []RootInfo{{ID: env.rootID, VolumeID: vol, RootFRN: 1, LocalPath: env.dir}}
	})
	if err := in.FeedRaw([]RawEvent{{VolumeID: vol, USN: 1, FRN: 66, ParentFRN: 65,
		Name: "s66", Reason: usn.ReasonFileCreate, IsDir: true}}); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	if got := in.Stats()["events_dropped_no_root"]; got != 1 {
		t.Fatalf("边界外事件应被丢弃，计数 = %d", got)
	}
	if n := len(env.mock.tasks); n != 0 {
		t.Fatalf("不应产生任务，实际 %d", n)
	}
}

// 17 事件风暴（千文件级）→ 子树降级 + 对账兜底：细粒度事件被丢弃，
// 顶层目录转 ChangeSubtree；随后全量对账补齐明细。
func caseStormSubtreeDowngrade(t *testing.T, env *e2eEnv) {
	const stormFiles = 200
	// 本地 storm 目录先建好（子树提示会被引擎 stat 重算）。
	if err := os.MkdirAll(filepath.Join(env.dir, "storm"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := &fakeResolver{m: map[uint64]resolvedPath{}}
	for frn := uint64(1000); frn < 1000+stormFiles; frn++ {
		res.m[frn] = resolvedPath{rootID: env.rootID, rel: "storm/" + itoa(frn) + ".dat"}
	}
	probe := &e2eSinkProbe{inner: env.eng}
	in := env.newIntake(func(o *Options) {
		o.Sink = probe
		o.Resolver = res
		o.Debounce = DebounceOptions{MaxPending: 100}
	})
	events := make([]RawEvent, 0, stormFiles)
	for frn := uint64(1000); frn < 1000+stormFiles; frn++ {
		events = append(events, evModify(frn, itoa(frn)+".dat"))
	}
	if err := in.FeedRaw(events); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	if got := in.Stats()["storm_subtree_marked"]; got != 1 {
		t.Fatalf("风暴标记 = %d，期望 1", got)
	}
	if len(probe.subs) != 1 || probe.subs[0].RelPath != "storm" {
		t.Fatalf("应产出 1 条 storm 子树提示: %+v", probe.subs)
	}
	if len(probe.ups) != 0 {
		t.Fatalf("脏子树覆盖内不应有细粒度 upsert，实际 %d", len(probe.ups))
	}
	// 子树提示已被引擎消费（storm 目录状态行落库）。
	mustState(t, env, "storm", model.StatePendingUpload)

	// 对账兜底：明细文件经全量对账进入状态面。
	writeLocal(t, env.dir, "storm/a.dat", "a", e2eMtime)
	env.fc.addDir("storm", e2eMtime)
	env.fc.addFile("storm", "a.dat", 1, e2eMtime)
	rep, err := env.rc.Run(context.Background(), env.rootID, ModeFull)
	if err != nil {
		t.Fatalf("对账兜底 Run 失败: %v", err)
	}
	if rep.BothSame == 0 {
		t.Fatalf("兜底对账应收敛明细: %+v", rep)
	}
	mustState(t, env, "storm/a.dat", model.StateSynced)
}

// 18 对账中断续跑：中断轮落断点 KV，续跑完成且请求数不超全量基线的 5%。
func caseReconcileInterruptResume(t *testing.T, env *e2eEnv) {
	// 基线：干净环境一次全量的请求数（31 = 根 + 30 目录）。
	env0 := newE2EFixture(t, "", "", nil)
	seedTree(t, env0.fc, env0.dir, 30, e2eMtime)
	if _, err := env0.rc.Run(context.Background(), env0.rootID, ModeFull); err != nil {
		t.Fatalf("基线 Run 失败: %v", err)
	}
	baseline := env0.fc.callCount()

	seedTree(t, env.fc, env.dir, 30, e2eMtime)
	ctx, cancel := context.WithCancel(context.Background())
	var canceled bool
	dirsDone := 0
	env.rc.opts.Progress = func(phase string, _ int64) {
		if phase == "scan_cloud" {
			dirsDone++
			if dirsDone >= 10 && !canceled {
				canceled = true
				cancel()
			}
		}
	}
	if _, err := env.rc.Run(ctx, env.rootID, ModeFull); err == nil {
		t.Fatal("中途取消应返回错误")
	}
	calls1 := env.fc.callCount()
	if env.rc.loadRound(context.Background(), env.rootID) == 0 {
		t.Fatal("中断后应保留断点轮次 KV")
	}

	rep2, err := env.rc.Run(context.Background(), env.rootID, ModeFull)
	if err != nil {
		t.Fatalf("续跑失败: %v", err)
	}
	total := env.fc.callCount()
	if total > baseline*105/100 {
		t.Fatalf("总请求数 %d 超出基线 %d 的 5%%（中断轮=%d 续跑轮=%d）",
			total, baseline, calls1, total-calls1)
	}
	if rep2.BothSame != 90 { // 30 目录 + 60 文件
		t.Fatalf("续跑应收敛 90 个条目，实际 %d: %+v", rep2.BothSame, rep2)
	}
	if env.rc.loadRound(context.Background(), env.rootID) != 0 {
		t.Fatal("完成后断点应清除")
	}
	mustState(t, env, "d005/f1.txt", model.StateSynced)
}

// 19 journal 溢出 → 全量对账自愈（效果级）：变更事件全部丢失（USN 游标
// 失效的等价形态）时，全量对账把双端差异完整重算回状态面。
// 触发侧（真 USN journal 溢出）由 watcher_windows_test.go 覆盖。
func caseJournalOverflowSelfHeal(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	seedBaseState(t, env.db, "f1.txt", e2eMtime)
	seedBaseState(t, env.db, "f2.txt", e2eMtime)
	writeLocal(t, env.dir, "f1.txt", "v1", e2eMtime)
	writeLocal(t, env.dir, "f2.txt", "v2", e2eMtime)
	writeLocal(t, env.dir, "f3.txt", "v3", e2eMtime)
	writeLocal(t, env.dir, "f4.txt", "v4", e2eMtime)
	env.fc.addFile("", "f1.txt", 2, e2eMtime)
	env.fc.addFile("", "f2.txt", 2, e2eMtime)
	env.fc.addFile("", "f3.txt", 2, e2eMtime)
	env.fc.addFile("", "f4.txt", 2, e2eMtime)
	if _, err := env.rc.Run(ctx, env.rootID, ModeFull); err != nil {
		t.Fatalf("基线 Run 失败: %v", err)
	}
	for _, rel := range []string{"f1.txt", "f2.txt", "f3.txt", "f4.txt"} {
		mustState(t, env, rel, model.StateSynced)
	}

	// 模拟 journal 溢出丢事件：本地改 f1、本地新增 f5、云端改 f2、云端新增 f6，
	// 全部不经过 T-12 管线（没有引擎参与）。
	writeLocal(t, env.dir, "f1.txt", "changed-locally", e2eMtime+1000)
	writeLocal(t, env.dir, "f5.txt", "local-new", e2eMtime)
	fcSetFile(env.fc, "", "f2.txt", 30, e2eMtime+500)
	env.fc.addFile("", "f6.txt", 9, e2eMtime+600)

	rep, err := env.rc.Run(ctx, env.rootID, ModeFull)
	if err != nil {
		t.Fatalf("自愈 Run 失败: %v", err)
	}
	if rep.OnlyLocal != 2 || rep.OnlyCloud != 2 {
		t.Fatalf("自愈报告应 2 本地 2 云端: %+v", rep)
	}
	mustState(t, env, "f1.txt", model.StatePendingUpload)
	mustState(t, env, "f5.txt", model.StatePendingUpload)
	mustState(t, env, "f2.txt", model.StatePendingDownload)
	mustState(t, env, "f6.txt", model.StatePendingDownload)
	if up, down := env.mock.count(model.TransferUpload), env.mock.count(model.TransferDownload); up != 2 || down != 2 {
		t.Fatalf("自愈任务数错误: up=%d down=%d", up, down)
	}
	if env.rc.loadRound(ctx, env.rootID) != 0 {
		t.Fatal("自愈完成后断点应清除")
	}
}

// 20 重启恢复：对账轮次断点（票据）、USN 游标、传输队列三态在"重启"
// （新实例复用同一 store）后均恢复。
func caseRestartRecovery(t *testing.T, env *e2eEnv) {
	ctx := context.Background()
	// (a) 票据：对账中断 → 断点 KV 留存 → 新 Reconciler 实例续跑完成。
	seedTree(t, env.fc, env.dir, 8, e2eMtime)
	ctxRun, cancel := context.WithCancel(context.Background())
	dirsDone := 0
	canceled := false
	env.rc.opts.Progress = func(phase string, _ int64) {
		if phase == "scan_cloud" {
			dirsDone++
			if dirsDone >= 3 && !canceled {
				canceled = true
				cancel()
			}
		}
	}
	if _, err := env.rc.Run(ctxRun, env.rootID, ModeFull); err == nil {
		t.Fatal("中断应返回错误")
	}
	round := env.rc.loadRound(ctx, env.rootID)
	if round == 0 {
		t.Fatal("断点 KV 应留存")
	}
	rc2, err := NewReconciler(env.rc.opts) // "重启"：新实例，同一 store/配置
	if err != nil {
		t.Fatalf("构造新 Reconciler 失败: %v", err)
	}
	if _, err := rc2.Run(ctx, env.rootID, ModeFull); err != nil {
		t.Fatalf("重启续跑失败: %v", err)
	}
	if rc2.loadRound(ctx, env.rootID) != 0 {
		t.Fatal("续跑完成后断点应清除")
	}

	// (b) 游标：USN journal 游标持久化。
	if err := env.db.SyncRoots().UpdateUSNCursor(ctx, env.rootID, 999, 123456, round); err != nil {
		t.Fatalf("写游标失败: %v", err)
	}
	r, err := env.db.SyncRoots().Get(ctx, env.rootID)
	if err != nil || r.USNJournalID != 999 || r.USNCursor != 123456 {
		t.Fatalf("游标未持久化: %+v err=%v", r, err)
	}

	// (c) 队列：running 任务重启后降级 queued，queued 保持 queued。
	tk := &model.TransferTask{ID: "t-restart", Kind: model.TransferUpload,
		AccountID: "acc1", SrcPath: "a", DstPath: "b", State: model.TransferRunning,
		CreatedAt: round, UpdatedAt: round}
	if err := env.db.Transfers().Create(ctx, tk); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	n, err := env.db.Transfers().ResetRunningToQueued(ctx)
	if err != nil || n != 1 {
		t.Fatalf("ResetRunningToQueued = %d, %v", n, err)
	}
	got, err := env.db.Transfers().Get(ctx, "t-restart")
	if err != nil || got.State != model.TransferQueued {
		t.Fatalf("running 应降级 queued: %+v err=%v", got, err)
	}
}
