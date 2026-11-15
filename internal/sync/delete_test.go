package sync

// delete_test.go：删除传播与批量确认测试（T-15 验收④⑤，SDD §9.6 / SRS FR-36）。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/fs/local"
	"github.com/cloudsync/drive/internal/model"
)

// delClock 是删除测试的固定时钟（UTC 正午：任何时区下都属于同一天，
// 回收站日期桶因此确定）。
var delClock = time.Date(2023, 11, 14, 12, 0, 0, 0, time.UTC)

// fakeCloudDel 记录云端删除调用（path/trash 对）。
type fakeCloudDel struct {
	calls []cloudDelCall
	err   error
}

type cloudDelCall struct {
	Path  string
	Trash bool
}

func (f *fakeCloudDel) Delete(_ context.Context, p model.CloudPath, trash bool) error {
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, cloudDelCall{Path: p.RelPath, Trash: trash})
	return nil
}

func (f *fakeCloudDel) count(path string, trash bool) int {
	n := 0
	for _, c := range f.calls {
		if c.Path == path && c.Trash == trash {
			n++
		}
	}
	return n
}

// ---- 验收④判定面：SDD §9.6 定义矩阵逐格断言 ----

// TestDecideDeleteMatrix 定义矩阵：3 策略 × 2 来源 × 2 回收站能力。
func TestDecideDeleteMatrix(t *testing.T) {
	cases := []struct {
		dp    model.DeletePolicy
		src   DeleteSource
		trash bool
		cloud CloudDeleteAction
		local LocalDeleteAction
		post  model.SyncState
		warn  bool
	}{
		// mirror + 本地删：云端回收站；无回收站 → 永久删 + 警示。
		{model.DeleteMirror, SourceLocal, true, CloudTrash, LocalNone, model.StateSynced, false},
		{model.DeleteMirror, SourceLocal, false, CloudPermanent, LocalNone, model.StateSynced, true},
		// mirror + 云端删：本地直接删（SRS"镜像"）。
		{model.DeleteMirror, SourceCloud, true, CloudNone, LocalRemove, model.StateSynced, false},
		{model.DeleteMirror, SourceCloud, false, CloudNone, LocalRemove, model.StateSynced, false},
		// safe + 本地删：云端回收站；无回收站 → 仅标 ignored（不删云端）。
		{model.DeleteSafe, SourceLocal, true, CloudTrash, LocalNone, model.StateSynced, false},
		{model.DeleteSafe, SourceLocal, false, CloudNone, LocalNone, model.StateIgnored, true},
		// safe + 云端删：本地移入回收站（30 天）。
		{model.DeleteSafe, SourceCloud, true, CloudNone, LocalTrash, model.StateSynced, false},
		{model.DeleteSafe, SourceCloud, false, CloudNone, LocalTrash, model.StateSynced, false},
		// no_delete：任一端删 → 只改索引，两侧保留。
		{model.DeleteNever, SourceLocal, true, CloudNone, LocalNone, model.StateIgnored, false},
		{model.DeleteNever, SourceLocal, false, CloudNone, LocalNone, model.StateIgnored, false},
		{model.DeleteNever, SourceCloud, true, CloudNone, LocalNone, model.StateIgnored, false},
		{model.DeleteNever, SourceCloud, false, CloudNone, LocalNone, model.StateIgnored, false},
	}
	for i, c := range cases {
		got := DecideDelete(c.dp, c.src, c.trash)
		if got.CloudAction != c.cloud || got.LocalAction != c.local || got.PostState != c.post {
			t.Errorf("格 %d (%s/%s/trash=%v): got cloud=%s local=%s post=%s, want cloud=%s local=%s post=%s",
				i, c.dp, c.src, c.trash, got.CloudAction, got.LocalAction, got.PostState,
				c.cloud, c.local, c.post)
		}
		if c.warn && got.Warn == "" {
			t.Errorf("格 %d 应带破坏性降级警示", i)
		}
		if !c.warn && got.Warn != "" {
			t.Errorf("格 %d 不应带警示: %s", i, got.Warn)
		}
	}
}

// newDeleteFixture 构造删除测试环境：真 sqlite + 指定删除策略的同步盘 +
// 云端删除 mock + 执行器。
func newDeleteFixture(t *testing.T, policy model.DeletePolicy) (
	rc *Reconciler, root *model.SyncRoot, cloud *fakeCloudDel, dir string, ex *DeleteExecutor) {

	t.Helper()
	rc, _, _, dir, _ = newReconcileFixture(t, nil)
	root, _ = rc.opts.Store.SyncRoots().Get(context.Background(), "r1")
	// 覆盖删除策略（fixture 默认 mirror）。
	root.DeletePolicy = policy
	cloud = &fakeCloudDel{}
	var err error
	ex, err = NewDeleteExecutor(DeleteExecutorOptions{
		Store: rc.opts.Store, Cloud: cloud, CloudTrash: true,
		Now: func() time.Time { return delClock },
	})
	if err != nil {
		t.Fatal(err)
	}
	return
}

// seedDelFile 写本地文件 + 云端节点 + pending_delete 状态行（云端删场景）。
func seedDelFile(t *testing.T, rc *Reconciler, dir, rel, body string) int64 {
	t.Helper()
	ctx := context.Background()
	db := rc.opts.Store
	if err := os.MkdirAll(filepath.Dir(localAbs(dir, rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localAbs(dir, rel), []byte(body), 0o644); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	node := model.Node{AccountID: "acc1", RelPath: rel, Name: baseOf(rel),
		Size: int64(len(body)), SizeKnown: true, MtimeCloud: 1700000000000}
	id, err := db.Nodes().Upsert(ctx, &node)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: rel, NodeID: id,
		SyncState: model.StatePendingDelete, TransferState: model.SubIdle,
		CacheState: model.CacheCached, CachedBytes: int64(len(body)),
		MtimeLocal: 1700000000000, UpdatedAt: 1700000000000,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func baseOf(rel string) string {
	i := strings.LastIndexByte(rel, '/')
	if i < 0 {
		return rel
	}
	return rel[i+1:]
}

// delChange 构造 T-12 的稳定删除变更。
func delChange(rel string, isDir bool) StableChange {
	return StableChange{SyncRootID: "r1", Kind: ChangeDelete, RelPath: rel, IsDir: isDir}
}

// assertNodeGone 断言 nodes 行已级联删除。
func assertNodeGone(t *testing.T, rc *Reconciler, rel string) {
	t.Helper()
	_, err := rc.opts.Store.Nodes().GetByPath(context.Background(), "acc1", rel)
	if !(err != nil && model.CodeOf(err) == model.CodeStoreNotFound) {
		t.Fatalf("nodes 行应已删除: %s", rel)
	}
}

// ---- 验收④：三种删除策略各 5 用例 ----

// TestDeletePolicyMirror mirror 的 5 用例。
func TestDeletePolicyMirror(t *testing.T) {
	ctx := context.Background()

	// 用例 1：本地删 + 支持回收站 → 云端进回收站，nodes 行级联清理。
	rc, root, cloud, _, ex := newDeleteFixture(t, model.DeleteMirror)
	if _, err := rc.opts.Store.Nodes().Upsert(ctx,
		&model.Node{AccountID: "acc1", RelPath: "m1.txt", Name: "m1.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := ex.ProcessLocalDeletes(ctx, root, []StableChange{delChange("m1.txt", false)}, ""); err != nil {
		t.Fatalf("用例1: %v", err)
	}
	if cloud.count("m1.txt", true) != 1 {
		t.Fatalf("用例1: 云端应进回收站: %+v", cloud.calls)
	}
	assertNodeGone(t, rc, "m1.txt")

	// 用例 2：本地删 + 驱动无回收站 → 云端永久删除。
	_, root2, cloud2, _, ex2 := newDeleteFixture(t, model.DeleteMirror)
	ex2.opts.CloudTrash = false
	if err := ex2.ProcessLocalDeletes(ctx, root2, []StableChange{delChange("m2.txt", false)}, ""); err != nil {
		t.Fatalf("用例2: %v", err)
	}
	if cloud2.count("m2.txt", false) != 1 || cloud2.count("m2.txt", true) != 0 {
		t.Fatalf("用例2: 无回收站应永久删除: %+v", cloud2.calls)
	}

	// 用例 3：云端删 → 本地直接删（镜像语义，不进回收站）。
	rc3, root3, cloud3, dir3, ex3 := newDeleteFixture(t, model.DeleteMirror)
	seedDelFile(t, rc3, dir3, "m3.txt", "data3")
	if err := ex3.ProcessPendingDeletes(ctx, root3, ""); err != nil {
		t.Fatalf("用例3: %v", err)
	}
	if _, serr := os.Stat(localAbs(dir3, "m3.txt")); !os.IsNotExist(serr) {
		t.Fatal("用例3: 镜像模式本地应直接删除")
	}
	if len(cloud3.calls) != 0 {
		t.Fatalf("用例3: 云端删场景不应再删云端: %+v", cloud3.calls)
	}
	assertNodeGone(t, rc3, "m3.txt")

	// 用例 4：目录的云端删 → 本地整目录按从叶到根删除。
	rc4, root4, _, dir4, ex4 := newDeleteFixture(t, model.DeleteMirror)
	seedDelFile(t, rc4, dir4, "m4/sub/a.txt", "a")
	seedDelFile(t, rc4, dir4, "m4/sub/b.txt", "b")
	if err := ex4.ProcessPendingDeletes(ctx, root4, ""); err != nil {
		t.Fatalf("用例4: %v", err)
	}
	if _, serr := os.Stat(localAbs(dir4, "m4/sub/a.txt")); !os.IsNotExist(serr) {
		t.Fatal("用例4: 叶子文件 a.txt 应被删除")
	}
	if _, serr := os.Stat(localAbs(dir4, "m4/sub/b.txt")); !os.IsNotExist(serr) {
		t.Fatal("用例4: 叶子文件 b.txt 应被删除")
	}

	// 用例 5：51 个文件的本地删 → 必触发确认（阈值判定接入传播链），
	// 确认后整批执行。
	_, root5, cloud5, _, ex5 := newDeleteFixture(t, model.DeleteMirror)
	var changes []StableChange
	for i := 0; i < 51; i++ {
		changes = append(changes, delChange(fmt.Sprintf("batch/f%02d.txt", i), false))
	}
	if err := ex5.ProcessLocalDeletes(ctx, root5, changes, ""); err == nil ||
		model.CodeOf(err) != model.CodeSysConfirmRequired {
		t.Fatalf("用例5: 51 文件应 SYS_CONFIRM_REQUIRED，got %v", err)
	}
	plan, err := ex5.PlanLocalDeletes(ctx, root5, changes)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Impact.Files != 51 || !plan.NeedsConfirm {
		t.Fatalf("用例5: 计划应为 51 文件需确认: %+v", plan.Impact)
	}
	if err := ex5.ProcessLocalDeletes(ctx, root5, changes, plan.ConfirmToken); err != nil {
		t.Fatalf("用例5: 带 token 应执行: %v", err)
	}
	if len(cloud5.calls) != 51 {
		t.Fatalf("用例5: 确认后应删 51 条，got %d", len(cloud5.calls))
	}
}

// TestDeletePolicySafe safe 的 5 用例。
func TestDeletePolicySafe(t *testing.T) {
	ctx := context.Background()

	// 用例 1：本地删 + 支持回收站 → 云端进回收站。
	_, root, cloud, _, ex := newDeleteFixture(t, model.DeleteSafe)
	if err := ex.ProcessLocalDeletes(ctx, root, []StableChange{delChange("s1.txt", false)}, ""); err != nil {
		t.Fatalf("用例1: %v", err)
	}
	if cloud.count("s1.txt", true) != 1 {
		t.Fatalf("用例1: 云端应进回收站: %+v", cloud.calls)
	}

	// 用例 2：本地删 + 无回收站 → 仅标 ignored，不删云端。
	rc2, root2, cloud2, _, ex2 := newDeleteFixture(t, model.DeleteSafe)
	ex2.opts.CloudTrash = false
	if err := ex2.ProcessLocalDeletes(ctx, root2, []StableChange{delChange("s2.txt", false)}, ""); err != nil {
		t.Fatalf("用例2: %v", err)
	}
	if len(cloud2.calls) != 0 {
		t.Fatalf("用例2: 无回收站不应删云端: %+v", cloud2.calls)
	}
	row, err := rc2.opts.Store.SyncStates().Get(ctx, "r1", "s2.txt")
	if err != nil || row.SyncState != model.StateIgnored {
		t.Fatalf("用例2: 应标 ignored: %+v err=%v", row, err)
	}

	// 用例 3：云端删 → 本地移入 .cloudsync-trash/{date}/{rel} + _meta 记录。
	rc3, root3, cloud3, dir3, ex3 := newDeleteFixture(t, model.DeleteSafe)
	seedDelFile(t, rc3, dir3, "s3/sub.txt", "safe-body")
	if err := ex3.ProcessPendingDeletes(ctx, root3, ""); err != nil {
		t.Fatalf("用例3: %v", err)
	}
	if len(cloud3.calls) != 0 {
		t.Fatalf("用例3: 云端删场景不应删云端: %+v", cloud3.calls)
	}
	if _, serr := os.Stat(localAbs(dir3, "s3/sub.txt")); !os.IsNotExist(serr) {
		t.Fatal("用例3: 原文件应已移走")
	}
	trashDate := delClock.Format("2006-01-02")
	trashCopy := localAbs(dir3, ".cloudsync-trash/"+trashDate+"/s3/sub.txt")
	body, rerr := os.ReadFile(trashCopy)
	if rerr != nil || string(body) != "safe-body" {
		t.Fatalf("用例3: 回收站副本应保留原内容: %v", rerr)
	}
	matches, _ := filepath.Glob(localAbs(dir3, ".cloudsync-trash/"+trashDate+"/_meta/*.json"))
	if len(matches) != 1 {
		t.Fatalf("用例3: 应有 1 条 _meta 记录，got %d", len(matches))
	}
	var meta trashMeta
	if mb, merr := os.ReadFile(matches[0]); merr != nil ||
		json.Unmarshal(mb, &meta) != nil || meta.RelPath != "s3/sub.txt" ||
		meta.SHA256 != sha256Of("safe-body") || meta.Bytes != int64(len("safe-body")) {
		t.Fatalf("用例3: _meta 内容错误: %s", matches[0])
	}

	// 用例 4：pending_delete 行但本地文件已不在 → 来源推断为本地删，
	// safe 策略下传播为云端回收站。
	rc4, root4, cloud4, _, ex4 := newDeleteFixture(t, model.DeleteSafe)
	if err := rc4.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
		SyncRootID: "r1", RelPath: "s4.txt",
		SyncState: model.StatePendingDelete, UpdatedAt: 1700000000000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ex4.ProcessPendingDeletes(ctx, root4, ""); err != nil {
		t.Fatalf("用例4: %v", err)
	}
	if cloud4.count("s4.txt", true) != 1 {
		t.Fatalf("用例4: 本地已不在应推断为本地删并传播: %+v", cloud4.calls)
	}

	// 用例 5：回收站目录被扫描剪枝（恢复内容不会被当成同步内容）。
	if !local.SkipTrash(".cloudsync-trash/" + trashDate + "/s3/sub.txt") {
		t.Fatal("用例5: 回收站路径必须被 SkipTrash 剪枝")
	}
}

// TestDeletePolicyNoDelete no_delete 的 5 用例。
func TestDeletePolicyNoDelete(t *testing.T) {
	ctx := context.Background()

	// 用例 1：本地删 → 只标 ignored，云端保留、本地文件保留。
	rc, root, cloud, dir, ex := newDeleteFixture(t, model.DeleteNever)
	if err := os.WriteFile(localAbs(dir, "n1.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ex.ProcessLocalDeletes(ctx, root, []StableChange{delChange("n1.txt", false)}, ""); err != nil {
		t.Fatalf("用例1: %v", err)
	}
	if len(cloud.calls) != 0 {
		t.Fatalf("用例1: no_delete 不应删云端: %+v", cloud.calls)
	}
	row, err := rc.opts.Store.SyncStates().Get(ctx, "r1", "n1.txt")
	if err != nil || row.SyncState != model.StateIgnored {
		t.Fatalf("用例1: 应标 ignored: %+v err=%v", row, err)
	}
	if _, serr := os.Stat(localAbs(dir, "n1.txt")); serr != nil {
		t.Fatal("用例1: 本地文件应保留")
	}

	// 用例 2：云端删 → 只标 ignored，本地保留。
	rc2, root2, cloud2, dir2, ex2 := newDeleteFixture(t, model.DeleteNever)
	seedDelFile(t, rc2, dir2, "n2.txt", "data2")
	if err := ex2.ProcessPendingDeletes(ctx, root2, ""); err != nil {
		t.Fatalf("用例2: %v", err)
	}
	if len(cloud2.calls) != 0 {
		t.Fatalf("用例2: 不应删云端: %+v", cloud2.calls)
	}
	if _, serr := os.Stat(localAbs(dir2, "n2.txt")); serr != nil {
		t.Fatal("用例2: 本地文件应保留")
	}
	row2, err := rc2.opts.Store.SyncStates().Get(ctx, "r1", "n2.txt")
	if err != nil || row2.SyncState != model.StateIgnored {
		t.Fatalf("用例2: 应标 ignored: %+v err=%v", row2, err)
	}

	// 用例 3：ignored 条目可被后续状态面覆盖（Unignore 语义经 Compute 收敛）。
	if err := rc2.opts.Store.SyncStates().UpdateState(ctx, "r1", "n2.txt",
		model.StatePendingUpload, model.SubIdle, "", "", 1700000001000); err != nil {
		t.Fatalf("用例3: %v", err)
	}

	// 用例 4：批量 51 文件 + no_delete → 确认门仍然生效（阈值与策略无关）。
	_, root4, _, _, ex4 := newDeleteFixture(t, model.DeleteNever)
	var changes []StableChange
	for i := 0; i < 51; i++ {
		changes = append(changes, delChange(fmt.Sprintf("n4/f%02d.txt", i), false))
	}
	if err := ex4.ProcessLocalDeletes(ctx, root4, changes, ""); err == nil ||
		model.CodeOf(err) != model.CodeSysConfirmRequired {
		t.Fatalf("用例4: 51 文件 no_delete 也应确认，got %v", err)
	}

	// 用例 5：回收站路径的删除事件被剪枝（不产生传播）。
	_, root5, cloud5, _, ex5 := newDeleteFixture(t, model.DeleteNever)
	if err := ex5.ProcessLocalDeletes(ctx, root5,
		[]StableChange{delChange(".cloudsync-trash/"+delClock.Format("2006-01-02")+"/x.txt", false)}, ""); err != nil {
		t.Fatalf("用例5: %v", err)
	}
	if len(cloud5.calls) != 0 {
		t.Fatalf("用例5: 回收站路径不应传播删除: %+v", cloud5.calls)
	}
}

// ---- 验收⑤：51 个文件批量删除必触发确认 ----

// TestBatchConfirmThreshold 阈值边界：51 触发 / 50 不触发 / >1GB 触发。
func TestBatchConfirmThreshold(t *testing.T) {
	if !NeedsBatchConfirm(51, 0) {
		t.Fatal("51 个文件必触发确认（SRS FR-36 验收）")
	}
	if NeedsBatchConfirm(50, 0) {
		t.Fatal("50 个文件不应触发（>50 才触发）")
	}
	if !NeedsBatchConfirm(1, 1<<30+1) {
		t.Fatal(">1GB 必触发确认")
	}
	if NeedsBatchConfirm(1, 1<<30) {
		t.Fatal("恰 1GB 不应触发（>1GB 才触发）")
	}

	// PlanBatch 的 token 是影响面的确定性摘要。
	items := make([]DeleteItem, 0, 51)
	for i := 0; i < 51; i++ {
		items = append(items, DeleteItem{RelPath: fmt.Sprintf("f%02d.txt", i), Size: 10})
	}
	p1 := PlanBatch("r1", items)
	p2 := PlanBatch("r1", items)
	if p1.ConfirmToken != p2.ConfirmToken {
		t.Fatal("相同影响面的 token 应稳定")
	}
	if !p1.NeedsConfirm || p1.Impact.Files != 51 || p1.Impact.Bytes != 510 {
		t.Fatalf("计划影响面错误: %+v", p1.Impact)
	}
	if len(p1.Impact.Sample) != impactSampleSize {
		t.Fatalf("sample 应取前 %d 条，got %d", impactSampleSize, len(p1.Impact.Sample))
	}

	// 影响面变化 → token 变化（SYS_CONFIRM_STALE 的依据）。
	items[0].Size = 99
	p3 := PlanBatch("r1", items)
	if p3.ConfirmToken == p1.ConfirmToken {
		t.Fatal("影响面变化后 token 应变化")
	}
}

// TestBatchConfirmStale 影响面已变化 → SYS_CONFIRM_STALE（P0-04 语义）。
func TestBatchConfirmStale(t *testing.T) {
	ctx := context.Background()
	_, root, _, _, ex := newDeleteFixture(t, model.DeleteMirror)
	var changes []StableChange
	for i := 0; i < 51; i++ {
		changes = append(changes, delChange(fmt.Sprintf("stale/f%02d.txt", i), false))
	}
	plan, err := ex.PlanLocalDeletes(ctx, root, changes)
	if err != nil || !plan.NeedsConfirm {
		t.Fatalf("计划应需确认: err=%v needs=%v", err, plan.NeedsConfirm)
	}
	// 伪造"变化后的影响面"：多加一条 → token 不匹配。
	forged := *plan
	forged.Items = append(append([]DeleteItem{}, plan.Items...), DeleteItem{RelPath: "extra.txt"})
	forged.ConfirmToken = PlanBatch(root.ID, forged.Items).ConfirmToken
	err = ex.executePlan(ctx, root, plan, forged.ConfirmToken)
	if model.CodeOf(err) != model.CodeSysConfirmStale {
		t.Fatalf("影响面变化应 SYS_CONFIRM_STALE，got %v", err)
	}
}
