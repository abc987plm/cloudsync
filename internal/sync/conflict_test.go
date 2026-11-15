package sync

// conflict_test.go：冲突判定与解决测试（T-15 验收①②③，SDD §9.5 / §9.2 /
// SRS FR-35）。判定矩阵表驱动逐格断言；命名/哈希/降级走真 sqlite + 真文件。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
)

// sha256Of 计算字符串内容的 sha256（断言"副本与来源内容一致"用）。
func sha256Of(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ---- 验收①：SDD §9.2 决策矩阵 8 行 × 3 方向逐格断言 ----

// TestDecideEventMatrix 是 SDD §9.2 矩阵的逐格实现断言（24 格全覆盖，
// 每格注释引用矩阵原文）。
func TestDecideEventMatrix(t *testing.T) {
	dirs := []model.Direction{model.DirBidir, model.DirUpOnly, model.DirDownOnly}

	// want[changeKind][direction] —— 与 SDD §9.2 矩阵逐行逐列一致。
	want := map[EventKind]map[model.Direction]EventAction{
		// | 本地新增 | 上传 | 上传 | 保持 local_only + UI 标注"未上传" |
		KindLocalCreate: {model.DirBidir: ActUpload, model.DirUpOnly: ActUpload, model.DirDownOnly: ActKeepLocalOnly},
		// | 本地修改 | 上传（三方比对后） | 上传 | 保持 local_only |
		KindLocalModify: {model.DirBidir: ActConflictJudge, model.DirUpOnly: ActUpload, model.DirDownOnly: ActKeepLocalOnly},
		// | 本地删除 | 按删除策略传播到云端 | 按删除策略传播 | 不传播；标 local_only |
		KindLocalDelete: {model.DirBidir: ActDeleteByPolicy, model.DirUpOnly: ActDeleteByPolicy, model.DirDownOnly: ActKeepLocalOnly},
		// | 云端新增 | 下载+建占位 | 仅更新索引 cloud_only | 下载+建占位 |
		KindCloudCreate: {model.DirBidir: ActDownload, model.DirUpOnly: ActIndexOnly, model.DirDownOnly: ActDownload},
		// | 云端修改 | 下载（若本地未改） | 仅更新索引 | 下载 |
		KindCloudModify: {model.DirBidir: ActConflictJudge, model.DirUpOnly: ActIndexOnly, model.DirDownOnly: ActDownload},
		// | 云端删除 | 按删除策略删除本地 | 本地保留 + local_only | 按删除策略删除本地 |
		KindCloudDelete: {model.DirBidir: ActDeleteByPolicy, model.DirUpOnly: ActKeepLocalOnly, model.DirDownOnly: ActDeleteByPolicy},
		// | 双端修改 | 冲突判定（FR-35） | 上传（本地优先） | 下载（云端优先） |
		KindBothModify: {model.DirBidir: ActConflictJudge, model.DirUpOnly: ActUpload, model.DirDownOnly: ActDownload},
		// | 方向切换 | 二次确认（FR-32 边界） | 同 | 同 |
		KindDirectionSwitch: {model.DirBidir: ActDirectionConfirm, model.DirUpOnly: ActDirectionConfirm, model.DirDownOnly: ActDirectionConfirm},
	}

	for kind, byDir := range want {
		for _, dir := range dirs {
			got := DecideEvent(kind, dir, model.DeleteMirror)
			if got != byDir[dir] {
				t.Errorf("矩阵格 (%s, %s) = %s，期望 %s", kind, dir, got, byDir[dir])
			}
		}
	}
}

// TestDecideEventNoSilentOverwrite 验收①的"无静默覆盖"红线：
// 任何可能覆盖对端内容的判定都必须先过三方指纹（ActConflictJudge），
// 直接的上传/下载动作只允许出现在无覆盖风险的新增与方向矩阵明确
// 本地/云端优先的组合。
func TestDecideEventNoSilentOverwrite(t *testing.T) {
	// 双端都可能有内容时的 bidir 组合，一律不允许直传覆盖。
	risky := []EventKind{KindLocalModify, KindCloudModify, KindBothModify}
	for _, k := range risky {
		if got := DecideEvent(k, model.DirBidir, model.DeleteMirror); got != ActConflictJudge {
			t.Errorf("bidir 下 %s 必须走三方判定（got=%s），否则存在静默覆盖", k, got)
		}
	}
}

// TestDeleteVsModifyConflict 验收①组合：一端删 + 一端改 → 冲突
// （SDD §9.5 判定表最后一行；T-13 的删除场景在 T-15 补上修改判定）。
func TestDeleteVsModifyConflict(t *testing.T) {
	base := model.BaseVersion{MtimeLocal: 1000, MtimeCloud: 1000, Hash: "h0"}

	// 本地改 × 云端删：本地内容偏离基线 + 云端消失 → 冲突（绝不静默删本地修改）。
	in := StateInput{
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
		LocalExists: true, CloudExists: false,
		MtimeLocal: 2000, SizeLocal: 10, MtimeCloud: 0,
		Base: base, CacheState: model.CacheCached,
	}
	if res := Compute(in); res.State != model.StateConflict {
		t.Fatalf("本地改×云端删 应 conflict，got %s (%s)", res.State, res.Reason)
	}

	// 本地删 × 云端改：云端内容偏离基线 + 本地消失 → 冲突（绝不静默覆盖云端修改）。
	in2 := StateInput{
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
		LocalExists: false, CloudExists: true,
		MtimeLocal: 0, MtimeCloud: 3000, SizeCloud: 20,
		Base: base, CacheState: model.CacheCached,
	}
	if res := Compute(in2); res.State != model.StateConflict {
		t.Fatalf("本地删×云端改 应 conflict，got %s (%s)", res.State, res.Reason)
	}

	// 幸存侧未改（等于基线）→ 维持删除传播（不误伤正常删除同步）。
	in3 := StateInput{
		Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
		LocalExists: false, CloudExists: true,
		MtimeCloud: 1000, SizeCloud: 10,
		Base: base, CacheState: model.CacheCached,
	}
	if res := Compute(in3); res.State != model.StatePendingDelete {
		t.Fatalf("本地删×云端未改 应 pending_delete，got %s (%s)", res.State, res.Reason)
	}
}

// TestDecideEventConsistentWithCompute 交叉一致性：事件面动作与 T-13
// Compute 的状态输出在重叠格上必须同向（两条实现路径不分叉）。
func TestDecideEventConsistentWithCompute(t *testing.T) {
	base := model.BaseVersion{MtimeLocal: 1000, MtimeCloud: 1000, Hash: "h0"}
	type tc struct {
		kind EventKind
		dir  model.Direction
		in   StateInput
	}
	cases := []tc{
		{KindLocalCreate, model.DirBidir, StateInput{Direction: model.DirBidir, LocalExists: true, MtimeLocal: 2000, SizeLocal: 5}},
		{KindLocalCreate, model.DirDownOnly, StateInput{Direction: model.DirDownOnly, LocalExists: true, MtimeLocal: 2000, SizeLocal: 5}},
		{KindLocalModify, model.DirUpOnly, StateInput{Direction: model.DirUpOnly, LocalExists: true, CloudExists: true, MtimeLocal: 2000, MtimeCloud: 1000, SizeLocal: 5, SizeCloud: 5, Base: base, CacheState: model.CacheCached}},
		{KindLocalModify, model.DirDownOnly, StateInput{Direction: model.DirDownOnly, LocalExists: true, CloudExists: true, MtimeLocal: 2000, MtimeCloud: 1000, SizeLocal: 5, SizeCloud: 5, Base: base, CacheState: model.CacheCached}},
		{KindCloudModify, model.DirUpOnly, StateInput{Direction: model.DirUpOnly, LocalExists: true, CloudExists: true, MtimeLocal: 1000, MtimeCloud: 3000, SizeLocal: 5, SizeCloud: 7, Base: base, CacheState: model.CacheCached}},
		{KindCloudCreate, model.DirUpOnly, StateInput{Direction: model.DirUpOnly, CloudExists: true, MtimeCloud: 3000, SizeCloud: 7}},
		{KindCloudCreate, model.DirDownOnly, StateInput{Direction: model.DirDownOnly, CloudExists: true, MtimeCloud: 3000, SizeCloud: 7}},
	}
	for _, c := range cases {
		act := DecideEvent(c.kind, c.dir, model.DeleteMirror)
		st := Compute(c.in).State
		var expect EventAction
		switch st {
		case model.StatePendingUpload:
			expect = ActUpload
		case model.StatePendingDownload:
			expect = ActDownload
		case model.StateLocalOnly:
			expect = ActKeepLocalOnly
		case model.StateCloudOnly:
			expect = ActIndexOnly
		case model.StateConflict:
			expect = ActConflictJudge
		default:
			continue
		}
		if act != expect {
			t.Errorf("%s × %s：事件面 %s 与 Compute %s 推导的 %s 不一致", c.kind, c.dir, act, st, expect)
		}
	}
}

// ---- 验收②：副本命名规范 + 两份内容哈希与各自来源一致 ----

// TestConflictCopyName 命名规则的边界（SDD §9.5 规则 1-4）。
func TestConflictCopyName(t *testing.T) {
	at := time.Date(2026, 11, 14, 10, 32, 0, 0, time.Local)

	// 基础格式（SRS §3.2 S4 示例的形状）。
	got := ConflictCopyName("脚本v3.docx", "台式机", at, func(string) bool { return false })
	if want := "脚本v3 (台式机 冲突副本 2026-11-14 1032).docx"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	// 设备名非法字符转义 + NetBIOS 15 字符截断。
	if got := SanitizeDeviceName(`DESKTOP-A1B2\evil:name?`); strings.ContainsAny(got, `\:?`) {
		t.Fatalf("设备名含非法字符: %q", got)
	}
	if n := len([]rune(SanitizeDeviceName(strings.Repeat("x", 40)))); n != 15 {
		t.Fatalf("NetBIOS 截断应 15 字符，got %d", n)
	}

	// 同名判重 → 追加序号。
	seq := 0
	got = ConflictCopyName("a.txt", "PC", at, func(string) bool {
		seq++
		return seq < 3 // 前两个候选都存在
	})
	if !strings.HasSuffix(got, " (3).txt") {
		t.Fatalf("第 3 个候选应追加 (3) 且保留扩展名：got %q", got)
	}

	// 超长截断：总长 ≤255 字节且含 "…"。
	long := strings.Repeat("长", 300) + ".txt"
	got = ConflictCopyName(long, "PC", at, func(string) bool { return false })
	if len(got) > 255 {
		t.Fatalf("副本名超 255 字节: %d", len(got))
	}
	if !strings.Contains(got, "…") {
		t.Fatalf("截断名应含省略号: %q", got)
	}
	if !strings.HasSuffix(got, ".txt") || !strings.Contains(got, "冲突副本 2026-11-14 1032") {
		t.Fatalf("截断后仍应保留扩展名与时间戳: %q", got)
	}
}

// execTransfers 是会真执行下载的传输 mock：download 任务把"云端内容"
// （构造时给定的映射）写到 dst，模拟 transport 引擎完成回调。
type execTransfers struct {
	mockTransfers
	cloudContent map[string]string // cloudRel → 内容
}

func (m *execTransfers) Submit(ctx context.Context, t *model.TransferTask) error {
	if t.Kind == model.TransferDownload {
		if body, ok := m.cloudContent[t.SrcPath]; ok {
			if err := os.WriteFile(t.DstPath, []byte(body), 0o644); err != nil { //nolint:gosec
				return err
			}
		}
	}
	return m.mockTransfers.Submit(ctx, t)
}

// TestKeepBothContentHashes 验收②：保留两者后——
//   - 副本内容哈希 == 本地修改版来源哈希（改名不损内容）；
//   - 原名落地内容哈希 == 云端版本来源哈希（下载覆盖原名）；
//   - conflicts 表 1 条 open 记录，KeepCopyPath 指向副本。
func TestKeepBothContentHashes(t *testing.T) {
	rc, _, _, dir, clock := newReconcileFixture(t, nil)
	db := rc.opts.Store
	ctx := context.Background()
	const localBody = "LOCAL-VERSION-2026"
	const cloudBody = "CLOUD-VERSION-2026"

	// 本地修改版 + 云端版本（内容不同 → 冲突前提）。
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(localBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cloudRel := "a.txt"
	sink := notify.NewMemorySink(16)
	svc, err := NewConflictService(ConflictServiceOptions{
		Store:      db,
		Transfers:  &execTransfers{cloudContent: map[string]string{cloudRel: cloudBody}},
		DeviceName: "DESKTOP-A1B2",
		Now:        func() time.Time { return clock.Now() },
		Notifier:   notify.New(sink),
	})
	if err != nil {
		t.Fatal(err)
	}

	root, err := db.SyncRoots().Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	in := StateInput{
		Direction: root.Direction, DeletePolicy: root.DeletePolicy,
		LocalExists: true, CloudExists: true,
		MtimeLocal: clock.Now().UnixMilli() - 60000, SizeLocal: int64(len(localBody)),
		HashLocal:  sha256Of(localBody),
		MtimeCloud: clock.Now().UnixMilli() - 120000, SizeCloud: int64(len(cloudBody)),
		HashCloud: sha256Of(cloudBody),
	}
	rec, err := svc.Detect(ctx, root, "a.txt", in)
	if err != nil {
		t.Fatalf("Detect 失败: %v", err)
	}

	// 1) conflicts 表：1 条 open 记录，策略 keep_both，副本路径非空。
	if rec.State != model.ConflictOpen || rec.Strategy != model.ConflictKeepBoth {
		t.Fatalf("记录状态/策略错误: %+v", rec)
	}
	if rec.KeepCopyPath == "" {
		t.Fatal("keep_both 应产生副本路径")
	}

	// 2) 命名符合规范（格式 + 设备名 + 时间戳，SRS §3.2 S4 的形状）。
	base := filepath.Base(rec.KeepCopyPath)
	wantName := fmt.Sprintf("a (DESKTOP-A1B2 冲突副本 %s).txt",
		clock.Now().Format(conflictCopyTimeLayout))
	if base != wantName {
		t.Fatalf("副本命名 %q ≠ %q", base, wantName)
	}

	// 3) 副本内容哈希 == 本地来源哈希；原路径文件已让位给云端下载。
	copyBody, err := os.ReadFile(localAbs(dir, rec.KeepCopyPath))
	if err != nil {
		t.Fatalf("读副本失败: %v", err)
	}
	if sha256Of(string(copyBody)) != sha256Of(localBody) {
		t.Fatalf("副本内容与本地来源不一致: %q", copyBody)
	}
	origBody, err := os.ReadFile(localAbs(dir, "a.txt"))
	if err != nil {
		t.Fatalf("原名文件缺失（应由下载覆盖）: %v", err)
	}
	if sha256Of(string(origBody)) != sha256Of(cloudBody) {
		t.Fatalf("原名内容与云端来源不一致: %q", origBody)
	}

	// 4) 两条 sync_state 进 conflict 分组（原名 + 副本）。
	row, err := db.SyncStates().Get(ctx, "r1", "a.txt")
	if err != nil || row.SyncState != model.StateConflict {
		t.Fatalf("原名行应 conflict: %+v err=%v", row, err)
	}
	crow, err := db.SyncStates().Get(ctx, "r1", rec.KeepCopyPath)
	if err != nil || crow.SyncState != model.StateConflict || crow.ConflictGroup != rec.GroupID {
		t.Fatalf("副本行应同组 conflict: %+v err=%v", crow, err)
	}

	// 5) Resolve(local_win)：副本覆盖原名 → 上传任务；副本行收尾。
	if err := svc.Resolve(ctx, rec.ID, model.ResolveLocalWin); err != nil {
		t.Fatalf("Resolve 失败: %v", err)
	}
	fixed, err := db.Conflicts().Get(ctx, rec.ID)
	if err != nil || fixed.State != model.ConflictResolved || fixed.Resolution != model.ResolveLocalWin {
		t.Fatalf("裁决未落库: %+v err=%v", fixed, err)
	}
	if _, serr := os.Stat(rec.KeepCopyPath); !os.IsNotExist(serr) {
		t.Fatalf("local_win 后副本应并回原名（副本不存在），stat=%v", serr)
	}
}

// ---- 验收③：24h 内 3 次冲突 → 降级 manual + 1 条聚合通知 ----

// TestConflictBurstDowngrade 验收③：24h 窗口内第 3 次冲突触发降级与
// 恰好一条聚合通知；窗口滑出后自动恢复根策略。
func TestConflictBurstDowngrade(t *testing.T) {
	rc, _, _, _, clock := newReconcileFixture(t, nil)
	db := rc.opts.Store
	ctx := context.Background()

	sink := notify.NewMemorySink(16)
	svc, err := NewConflictService(ConflictServiceOptions{
		Store:      db,
		DeviceName: "PC",
		Now:        func() time.Time { return clock.Now() },
		Notifier:   notify.New(sink),
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := db.SyncRoots().Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}

	detect := func(rel string) *model.ConflictRecord {
		t.Helper()
		in := StateInput{Direction: root.Direction, DeletePolicy: root.DeletePolicy}
		rec, err := svc.Detect(ctx, root, rel, in)
		if err != nil {
			t.Fatalf("Detect(%s) 失败: %v", rel, err)
		}
		return rec
	}
	// resolve 模拟用户裁决关闭 open 记录：冲突只在裁决后才会"复现"，
	// 从而触发 Detect 重新建行（幂等短路只拦截未裁决的同路径冲突）。
	resolve := func(rec *model.ConflictRecord) {
		t.Helper()
		if err := db.Conflicts().Resolve(ctx, rec.ID, model.ResolveKeepBoth,
			clock.Now().UnixMilli()); err != nil {
			t.Fatalf("Resolve(%s) 失败: %v", rec.ID, err)
		}
	}

	// 第 1、2 次：正常策略（keep_both），无降级通知。
	resolve(detect("b1.txt"))
	detect("b2.txt")
	if n := sink.Count("conflict_burst"); n != 0 {
		t.Fatalf("未达阈值不应通知，got %d", n)
	}

	// 同一文件 24h 内第 3 次冲突 → 降级 manual + 恰好 1 条聚合通知。
	resolve(detect("b1.txt"))
	detect("b1.txt")
	if n := sink.Count("conflict_burst"); n != 1 {
		t.Fatalf("第 3 次冲突应恰好 1 条聚合通知，got %d", n)
	}
	cnt, err := db.Conflicts().CountRecent(ctx, "r1", "b1.txt",
		clock.Now().Add(-ConflictWindow24h).UnixMilli(), clock.Now().UnixMilli())
	if err != nil || cnt != 3 {
		t.Fatalf("b1.txt 窗口计数 = %d err=%v", cnt, err)
	}
	row, err := db.SyncStates().Get(ctx, "r1", "b1.txt")
	if err != nil || row.SyncState != model.StateConflict || row.ConflictCount24h != 3 {
		t.Fatalf("状态行应 conflict 且计数 3: %+v err=%v", row, err)
	}

	// 窗口内第 4 次 → open 记录幂等短路（不重复建行、不重复通知，聚合语义）。
	detect("b1.txt")
	if n := sink.Count("conflict_burst"); n != 1 {
		t.Fatalf("窗口内后续冲突不重复通知，got %d", n)
	}

	// 推进 25h（滑出窗口）→ 新冲突重新计数（=1），恢复自动策略、无新通知。
	resolve(detect("b1.txt"))
	clock.Advance(25 * time.Hour)
	detect("b1.txt")
	if n := sink.Count("conflict_burst"); n != 1 {
		t.Fatalf("窗口滑出后新冲突应重新计数，通知总数仍应为 1，got %d", n)
	}

	// EffectiveConflictPolicy 的纯函数口径。
	if got := EffectiveConflictPolicy(model.ConflictKeepBoth, 2); got != model.ConflictKeepBoth {
		t.Fatalf("count=2 不应降级: %s", got)
	}
	if got := EffectiveConflictPolicy(model.ConflictKeepBoth, 3); got != model.ConflictManual {
		t.Fatalf("count=3 应降级 manual: %s", got)
	}
	if got := EffectiveConflictPolicy(model.ConflictManual, 0); got != model.ConflictManual {
		t.Fatalf("根策略 manual 应保持: %s", got)
	}
}

// TestConflictServiceIdempotent 同一条目重复 Detect 不重复建行/重复执行。
func TestConflictServiceIdempotent(t *testing.T) {
	rc, _, _, _, clock := newReconcileFixture(t, nil)
	db := rc.opts.Store
	ctx := context.Background()
	svc, err := NewConflictService(ConflictServiceOptions{
		Store: db, DeviceName: "PC",
		Now: func() time.Time { return clock.Now() },
	})
	if err != nil {
		t.Fatal(err)
	}
	root, _ := db.SyncRoots().Get(ctx, "r1")
	in := StateInput{Direction: root.Direction, DeletePolicy: root.DeletePolicy}

	r1, err := svc.Detect(ctx, root, "same.txt", in)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := svc.Detect(ctx, root, "same.txt", in)
	if err != nil {
		t.Fatal(err)
	}
	if r1.ID != r2.ID {
		t.Fatalf("重复 Detect 应返回同一条记录: %s vs %s", r1.ID, r2.ID)
	}
	open, err := db.Conflicts().ListOpen(ctx, "r1")
	if err != nil || len(open) != 1 {
		t.Fatalf("open 记录应恰 1 条: %d err=%v", len(open), err)
	}
}

// ---- engine 接线：Compute 判出冲突 → 自动触发 Detect ----

// TestEngineConflictHook 验证 StateEngine 配置 Conflicts 后：
// no-base 双端不同 → Compute conflict → Detect 落表 + 生成副本 + 提交任务。
func TestEngineConflictHook(t *testing.T) {
	rc, _, _, dir, clock := newReconcileFixture(t, nil)
	db := rc.opts.Store
	ctx := context.Background()
	const mtime = 1700000000000

	// 本地文件 + 云端节点（无基线、内容不同 → Q11 冲突）。
	if err := os.WriteFile(filepath.Join(dir, "x.txt"), []byte("LOCAL-X"), 0o644); err != nil {
		t.Fatal(err)
	}
	node := model.Node{AccountID: "acc1", RelPath: "x.txt", Name: "x.txt",
		Size: 20, SizeKnown: true, MtimeCloud: mtime + 5}
	if _, err := db.Nodes().Upsert(ctx, &node); err != nil {
		t.Fatal(err)
	}

	mock := &mockTransfers{}
	svc, err := NewConflictService(ConflictServiceOptions{
		Store: db, Transfers: mock, DeviceName: "DESKTOP-A1B2",
		Now: func() time.Time { return clock.Now() },
	})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := NewStateEngine(StateEngineOptions{
		Store: db, Transfers: mock, Conflicts: svc,
		Now: func() int64 { return clock.Now().UnixMilli() },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Submit(ctx, ChangeSet{SyncRootID: "r1", Changes: []StableChange{{
		SyncRootID: "r1", Kind: ChangeUpsert, RelPath: "x.txt",
		Size: int64(len("LOCAL-X")), Mtime: mtime,
	}}}); err != nil {
		t.Fatal(err)
	}

	// 冲突记录 + 副本文件 + 双任务。
	open, err := db.Conflicts().ListOpen(ctx, "r1")
	if err != nil || len(open) != 1 || open[0].KeepCopyPath == "" {
		t.Fatalf("engine hook 应触发 Detect: %d 条 err=%v", len(open), err)
	}
	if _, serr := os.Stat(localAbs(dir, open[0].KeepCopyPath)); serr != nil {
		t.Fatalf("副本文件缺失: %v", serr)
	}
	if mock.count(model.TransferUpload) != 1 || mock.count(model.TransferDownload) != 1 {
		t.Fatalf("应提交 1 上传 + 1 下载: up=%d down=%d",
			mock.count(model.TransferUpload), mock.count(model.TransferDownload))
	}

	// 后续同路径事件：ConflictOpen 短路 → 不重复 Detect、不触发删除传播。
	if err := eng.Submit(ctx, ChangeSet{SyncRootID: "r1", Changes: []StableChange{{
		SyncRootID: "r1", Kind: ChangeDelete, RelPath: "x.txt",
	}}}); err != nil {
		t.Fatal(err)
	}
	open2, _ := db.Conflicts().ListOpen(ctx, "r1")
	if len(open2) != 1 {
		t.Fatalf("冲突期间事件不应重复建行/传播删除: %d", len(open2))
	}
	row, _ := db.SyncStates().Get(ctx, "r1", "x.txt")
	if row.SyncState != model.StateConflict {
		t.Fatalf("冲突 open 期间应保持 conflict: %+v", row)
	}
}

// ---- 指纹面 ----

// TestFingerprintAndSampledHash 指纹选择顺序与重试语义（SDD §9.5）。
func TestFingerprintAndSampledHash(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := filepath.Join(dir, "f.bin")
	body := strings.Repeat("A", 200<<10) + strings.Repeat("B", 200<<10)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	size, mtime := st.Size(), st.ModTime().UnixMilli()

	// 1. 云端有哈希 → 全文件 sha256。
	fp, sampled, err := Fingerprint(ctx, p, size, mtime, sha256Of(body), "sha256")
	if err != nil || sampled {
		t.Fatalf("应走全量哈希: fp=%v sampled=%v err=%v", fp, sampled, err)
	}
	if fp != sha256Of(body) {
		t.Fatal("全量哈希应与来源一致")
	}

	// 2. 云端无哈希 → 抽样指纹（s1: 前缀，含 size/mtime）。
	fp2, sampled2, err := Fingerprint(ctx, p, size, mtime, "", "sha256")
	if err != nil || !sampled2 {
		t.Fatalf("应走抽样指纹: err=%v sampled=%v", err, sampled2)
	}
	if !strings.HasPrefix(fp2, fmt.Sprintf("s1:%d:%d:", size, mtime)) {
		t.Fatalf("抽样指纹应含 size/mtime: %q", fp2)
	}

	// 3. 文件不存在 → 重试后上抛占用类错误（调用方转 manual）。
	if _, _, err := Fingerprint(ctx, filepath.Join(dir, "missing.bin"), 0, 0, "h", "sha256"); err == nil {
		t.Fatal("文件缺失应返回错误")
	}

	// SampledHash 对相同内容前缀的稳定性：同内容同 size → 同指纹。
	p2 := filepath.Join(dir, "g.bin")
	if err := os.WriteFile(p2, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	sh1, err := SampledHash(ctx, p, size)
	if err != nil {
		t.Fatal(err)
	}
	sh2, err := SampledHash(ctx, p2, size)
	if err != nil {
		t.Fatal(err)
	}
	if sh1 != sh2 {
		t.Fatal("相同内容的抽样哈希应一致")
	}

	// 不支持的算法 → 参数错误。
	if _, err := HashFile(ctx, p, "md5"); model.CodeOf(err) != model.CodeDriverUnsupported {
		t.Fatalf("不支持算法应 DRIVER_UNSUPPORTED: %v", err)
	}
}
