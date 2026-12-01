// files_probe_test.go：U10（目标目录探测翻页 / fail-closed）与删除影响面
// 内容摘要（令牌绑内容而非规模）的服务层验收。
//
// 两个缺陷都是"安全门槛在规模化时悄悄失效"，所以用例都必须越过
// PageMaxLimit(1000) 这条真实边界，或构造"规模相同、内容不同"的等量替换。
package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// TestMoveBatchCaseCollisionSecondPage 覆盖 U10 的核心回归：
// 目标目录 >1000 条（mock 单页上限 PageMaxLimit）且仅大小写不同的同名项
// 排在**第二页**时，碰撞必须仍被判定。
//
// 为什么这条必须存在：旧实现只 List 首页，漏判后同步到 Windows 会让两个文件
// 落同一路径、本地丢一个——那正是这条校验存在的唯一理由。
func TestMoveBatchCaseCollisionSecondPage(t *testing.T) {
	// 1000 个 a####.txt 先把第一页占满，zzz.txt 因此落在第二页。
	seed := make([]mock.SeedFile, 0, 1002)
	seed = append(seed, mock.SeedFile{Path: "dst/"})
	for i := 0; i < 1000; i++ {
		seed = append(seed, mock.SeedFile{Path: fmt.Sprintf("dst/a%04d.txt", i), Size: 1})
	}
	seed = append(seed, mock.SeedFile{Path: "dst/zzz.txt", Size: 1})
	seed = append(seed, mock.SeedFile{Path: "src/ZZZ.txt", Size: 1})

	f := newFilesFixture(t, mock.Options{InitialFiles: seed})
	f.account(t, "a1")
	ctx := context.Background()

	res, err := f.svc.MoveBatch(ctx, []string{vpath("a1", "src/ZZZ.txt")},
		vpath("a1", "dst"), model.MoveConflictRename)
	if err != nil {
		t.Fatalf("MoveBatch 失败: %v", err)
	}
	if len(res.Succeeded) != 0 {
		t.Fatalf("第二页的大小写同名项未被识别，移动被放行: %v", res.Succeeded)
	}
	if len(res.Failed) != 1 || res.Failed[0].Code != string(model.CodeParamCaseCollision) {
		t.Fatalf("应逐条失败 PARAM_CASE_COLLISION，实际 %+v", res.Failed)
	}
	if n := f.driverOf(t, 0).CallCount("Move"); n != 0 {
		t.Fatalf("碰撞被拒时不该调用驱动 Move，实际 %d 次", n)
	}
}

// TestCopyBatchProbeCappedFailClosed 覆盖超预算的 fail-closed：
// 目标目录条目超过 conflictProbeMaxEntries 时，**每条** src 都要有一条
// failed{SYS_INTERNAL}，且一条都不能真的搬（不能留半执行状态）。
//
// 名字里是 CopyBatch 而不是 MoveBatch：函数体调的就是 `CopyBatch`（capped 与
// 逐条执行两条路径在 move/copy 间共用 `relocateBatch`，用 copy 覆盖即可；
// move 的 capped 由 api 层 `TestQA_MoveCaseCollisionProbeCapped` 锁）。
func TestCopyBatchProbeCappedFailClosed(t *testing.T) {
	seed := make([]mock.SeedFile, 0, conflictProbeMaxEntries+4)
	seed = append(seed, mock.SeedFile{Path: "dst/"})
	for i := 0; i < conflictProbeMaxEntries+1; i++ {
		seed = append(seed, mock.SeedFile{Path: fmt.Sprintf("dst/a%05d.txt", i), Size: 1})
	}
	seed = append(seed, mock.SeedFile{Path: "src/a.txt", Size: 1})
	seed = append(seed, mock.SeedFile{Path: "src/b.txt", Size: 1})

	f := newFilesFixture(t, mock.Options{InitialFiles: seed})
	f.account(t, "a1")
	ctx := context.Background()

	res, err := f.svc.CopyBatch(ctx, []string{
		vpath("a1", "src/a.txt"), vpath("a1", "src/b.txt"),
	}, vpath("a1", "dst"), model.MoveConflictSkip, true)
	if err != nil {
		t.Fatalf("CopyBatch 返回整批错误（应为逐条 failed）: %v", err)
	}
	if len(res.Succeeded) != 0 {
		t.Fatalf("探测不完整时不能放行任何一条: %v", res.Succeeded)
	}
	if len(res.Failed) != 2 {
		t.Fatalf("应逐条覆盖全部 src（2 条），实际 %d 条：%+v", len(res.Failed), res.Failed)
	}
	for _, it := range res.Failed {
		if it.Code != string(model.CodeSysInternal) {
			t.Fatalf("超预算的失败码应为 SYS_INTERNAL，实际 %+v", it)
		}
	}
	if n := f.driverOf(t, 0).CallCount("Copy"); n != 0 {
		t.Fatalf("fail-closed 时不该调用驱动 Copy，实际 %d 次", n)
	}
}

// TestCopyBatchNoNativeCopyBeatsProbeCap 锁住"能力事实优先于环境事实"：
//
// 驱动无原生复制 + 目标目录 5001 条（超探测预算）时，报错必须是
// `DRIVER_UNSUPPORTED`（这个驱动不会复制），**不能**是 `SYS_INTERNAL`
// "目标目录条目超过 5000"。否则用户会去拆目录，拆完依旧失败。
//
// 顺序上也证明"预检早于探测"：探测若先跑，capped 会先返回并污染 code。
func TestCopyBatchNoNativeCopyBeatsProbeCap(t *testing.T) {
	caps := mock.DefaultCapability()
	caps.SupportsCopy = false

	seed := make([]mock.SeedFile, 0, conflictProbeMaxEntries+4)
	seed = append(seed, mock.SeedFile{Path: "dst/"})
	for i := 0; i < conflictProbeMaxEntries+1; i++ {
		seed = append(seed, mock.SeedFile{Path: fmt.Sprintf("dst/a%05d.txt", i), Size: 1})
	}
	seed = append(seed, mock.SeedFile{Path: "src/a.txt", Size: 1})

	f := newFilesFixture(t, mock.Options{Caps: caps, InitialFiles: seed})
	f.account(t, "a1")
	ctx := context.Background()

	res, err := f.svc.CopyBatch(ctx, []string{vpath("a1", "src/a.txt")}, vpath("a1", "dst"),
		model.MoveConflictSkip, true)
	if err != nil {
		t.Fatalf("CopyBatch 返回整批错误（应为逐条 failed）: %v", err)
	}
	if res.Degraded {
		t.Fatal("本期没有下载→上传降级，Degraded 必须为 false")
	}
	if len(res.Failed) != 1 {
		t.Fatalf("应逐条失败 1 条，实际 %+v", res.Failed)
	}
	if got := res.Failed[0].Code; got != string(model.CodeDriverUnsupported) {
		t.Fatalf("失败码 = %q，期望 DRIVER_UNSUPPORTED（能力事实不该被目标目录规模盖住，"+
			"拿到 SYS_INTERNAL 说明预检晚于探测）", got)
	}
	if n := f.driverOf(t, 0).CallCount("Copy"); n != 0 {
		t.Fatalf("无原生复制时不该调用驱动 Copy，实际 %d 次", n)
	}
}

// TestEstimateDeleteDigestBindsContents 覆盖"确认令牌绑规模不绑内容"的漏洞：
// 两组**条目数、字节数完全相同**的集合必须得到不同摘要。
//
// 为什么：只绑 files/bytes 时，"删掉 1 个 1 字节文件 + 复制进 1 个 1 字节文件"
// 这种等量替换不会让令牌失效，用户看着 sample（5 条）点确认，实际被删的
// 可能是另一批文件。
func TestEstimateDeleteDigestBindsContents(t *testing.T) {
	seed := []mock.SeedFile{
		{Path: "dirA/"}, {Path: "dirA/x1.txt", Size: 1}, {Path: "dirA/x2.txt", Size: 1},
		{Path: "dirA/x3.txt", Size: 1},
		{Path: "dirB/"}, {Path: "dirB/y1.txt", Size: 1}, {Path: "dirB/y2.txt", Size: 1},
		{Path: "dirB/y3.txt", Size: 1},
	}
	f := newFilesFixture(t, mock.Options{InitialFiles: seed})
	f.account(t, "a1")
	ctx := context.Background()

	a, err := f.svc.EstimateDelete(ctx, []string{vpath("a1", "dirA")}, false)
	if err != nil {
		t.Fatalf("聚合 dirA 失败: %v", err)
	}
	b, err := f.svc.EstimateDelete(ctx, []string{vpath("a1", "dirB")}, false)
	if err != nil {
		t.Fatalf("聚合 dirB 失败: %v", err)
	}
	if a.Files != b.Files || a.Bytes != b.Bytes {
		t.Fatalf("用例前提被破坏：dirA(%d/%d) 与 dirB(%d/%d) 的规模应相同",
			a.Files, a.Bytes, b.Files, b.Bytes)
	}
	if a.ExpandedDigest == "" || b.ExpandedDigest == "" {
		t.Fatal("展开集摘要不得为空（否则令牌退化成只绑规模）")
	}
	if a.ExpandedDigest == b.ExpandedDigest {
		t.Fatal("规模相同但内容不同的两个集合得到同一摘要——令牌仍可被等量替换绕过")
	}

	// 同一集合重复聚合必须稳定：驱动列举顺序变化不该打断确认流。
	again, err := f.svc.EstimateDelete(ctx, []string{vpath("a1", "dirA")}, false)
	if err != nil {
		t.Fatalf("重复聚合 dirA 失败: %v", err)
	}
	if again.ExpandedDigest != a.ExpandedDigest {
		t.Fatal("同一集合两次聚合得到不同摘要——摘要未排序，确认流会被无谓打断")
	}
}
