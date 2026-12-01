// files_batch_test.go：files 组批量语义的服务层验收（T02）。
//
// 分层原则：本文件锁**服务层判据**（请求级校验、影响面聚合、逐条失败、降级),
// HTTP 形状与确认流由 internal/api/files_group*_test.go 覆盖。
package service

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// filesFixture 是一套带 mock 驱动实例引用的服务夹具。
type filesFixture struct {
	svc    *Service
	db     *sqlite.DB
	mu     sync.Mutex
	drvers []*mock.Driver
}

// newFilesFixture 构造服务层夹具；opts 作用于每个被创建的驱动实例。
func newFilesFixture(t *testing.T, opts mock.Options) *filesFixture {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets, err := secret.Open(filepath.Join(dir, "secrets.dat"))
	if err != nil {
		t.Fatalf("打开凭证库失败: %v", err)
	}
	f := &filesFixture{db: db}
	desc := mock.Descriptor()
	desc.Factory = func() driver.Driver {
		d := mock.New(opts)
		f.mu.Lock()
		f.drvers = append(f.drvers, d)
		f.mu.Unlock()
		return d
	}
	reg := driver.NewRegistry()
	if err := reg.RegisterDescriptor(desc); err != nil {
		t.Fatalf("注册 mock 驱动失败: %v", err)
	}
	svc, err := New(Options{Store: db, Secrets: secrets, Registry: reg,
		SpoolDir: filepath.Join(dir, "spool")})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	f.svc = svc
	return f
}

// account 创建账号并返回其 ID（走真实 CreateAccount 流程）。
func (f *filesFixture) account(t *testing.T, alias string) string {
	t.Helper()
	acc, err := f.svc.CreateAccount(context.Background(), AccountRequest{
		DriveID: "mock", Alias: alias,
		Credentials: map[string]string{"user": "u", "pass": "p"},
	})
	if err != nil {
		t.Fatalf("创建账号 %s 失败: %v", alias, err)
	}
	return acc.ID
}

// driverOf 取第 i 个被创建的驱动实例（0 = 首个账号）。
func (f *filesFixture) driverOf(t *testing.T, i int) *mock.Driver {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.drvers) {
		t.Fatalf("驱动实例 %d 尚未创建（共 %d 个）", i, len(f.drvers))
	}
	return f.drvers[i]
}

// vpath 构造虚拟路径。
func vpath(alias, rel string) string {
	if rel == "" {
		return "/mock/" + alias
	}
	return "/mock/" + alias + "/" + rel
}

// TestIsSelfOrDescendant_PrefixTrap 覆盖 T02 验收点①的前缀陷阱：
// `a/b` 与 `a/bc` **不是**父子关系，`a/b` 与 `a/b/c` 才是。
func TestIsSelfOrDescendant_PrefixTrap(t *testing.T) {
	cases := []struct {
		p, ancestor string
		want        bool
	}{
		{"a/b", "a/b", true},
		{"a/b/c", "a/b", true},
		{"a/bc", "a/b", false},      // 前缀陷阱：字符前缀但不是段前缀
		{"a/b", "a/bc", false},      // 反向也不成立
		{"a", "a/b", false},         // 父不是子
		{"a/b", "", true},           // 账号根是任何路径的祖先
		{"", "", true},              // 账号根是自己
		{"ab", "a", false},          // 段边界
		{"a/b/c/d", "a/b/c", true},  // 多级
		{"a/b/c", "a/b/c/d", false}, // 反向多级
	}
	for _, c := range cases {
		if got := IsSelfOrDescendant(c.p, c.ancestor); got != c.want {
			t.Fatalf("IsSelfOrDescendant(%q, %q) = %v，期望 %v", c.p, c.ancestor, got, c.want)
		}
	}
}

// TestNormalizeDeletePaths 覆盖去重与祖先覆盖（被覆盖项仍会被删掉，只是不单独调用驱动）。
func TestNormalizeDeletePaths(t *testing.T) {
	got, err := NormalizeDeletePaths([]string{
		vpath("a1", "x/y"),       // 被 x 覆盖
		vpath("a1", "x"),         // 保留
		vpath("a1", "x"),         // 完全重复
		vpath("a1", "x/y/z.txt"), // 被 x 覆盖
		vpath("a1", "xy"),        // 前缀陷阱：不是 x 的子项，保留
	})
	if err != nil {
		t.Fatalf("归一化失败: %v", err)
	}
	want := []string{vpath("a1", "x"), vpath("a1", "xy")}
	if len(got) != len(want) {
		t.Fatalf("归一化结果 = %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("归一化结果[%d] = %q，期望 %q（顺序应保持提交序）", i, got[i], want[i])
		}
	}
	// 非法路径必须报参数错误，而不是静默丢弃。
	if _, err := NormalizeDeletePaths([]string{"/only-one-segment"}); err == nil {
		t.Fatal("非法路径应当报错")
	}
}

// TestClassifyTargets 覆盖 T02 验收点①：整批拒绝的三种请求级错误。
func TestClassifyTargets(t *testing.T) {
	accIDs := map[string]string{"a1": "id-1", "a2": "id-2"}
	roots := []model.SyncRoot{
		{ID: "r1", AccountID: "id-1", CloudRelPath: "盘A"},
		{ID: "r2", AccountID: "id-1", CloudRelPath: "盘B"},
	}
	mustParse := func(s string) model.CloudPath {
		p, err := model.ParseCloudPath(s)
		if err != nil {
			t.Fatalf("解析 %q 失败: %v", s, err)
		}
		return p
	}

	// ① dst 在 src 内部 → PARAM_MOVE_INTO_SELF。
	err := ClassifyTargets(RelocateMove,
		[]model.CloudPath{mustParse(vpath("a1", "a/b"))}, mustParse(vpath("a1", "a/b/c")), accIDs, roots)
	if model.CodeOf(err) != model.CodeParamMoveIntoSelf {
		t.Fatalf("dst 在 src 内应报 PARAM_MOVE_INTO_SELF，实际 %v", err)
	}

	// ② 前缀陷阱：dst=a/bc 不是 a/b 的后代 → 不报错。
	err = ClassifyTargets(RelocateMove,
		[]model.CloudPath{mustParse(vpath("a1", "a/b"))}, mustParse(vpath("a1", "a/bc")), accIDs, roots)
	if err != nil {
		t.Fatalf("a/bc 不是 a/b 的后代，不该报错，实际 %v", err)
	}

	// ③ dst 是 src 的祖先 → 同样拒绝（会造环）。
	err = ClassifyTargets(RelocateMove,
		[]model.CloudPath{mustParse(vpath("a1", "a/b/c"))}, mustParse(vpath("a1", "a")), accIDs, roots)
	if model.CodeOf(err) != model.CodeParamMoveIntoSelf {
		t.Fatalf("dst 是 src 祖先应报 PARAM_MOVE_INTO_SELF，实际 %v", err)
	}

	// ④ 跨同步盘嵌套 → PARAM_CLOUD_NESTED。
	err = ClassifyTargets(RelocateMove,
		[]model.CloudPath{mustParse(vpath("a1", "盘A/sub/f.txt"))}, mustParse(vpath("a1", "盘B")), accIDs, roots)
	if model.CodeOf(err) != model.CodeParamCloudNested {
		t.Fatalf("跨盘嵌套应报 PARAM_CLOUD_NESTED，实际 %v", err)
	}

	// ⑤ 同盘内移动不报错。
	err = ClassifyTargets(RelocateMove,
		[]model.CloudPath{mustParse(vpath("a1", "盘A/sub/f.txt"))}, mustParse(vpath("a1", "盘A/other")), accIDs, roots)
	if err != nil {
		t.Fatalf("同盘内移动不该报错，实际 %v", err)
	}

	// ⑥ 账号根不能被整体搬走。
	err = ClassifyTargets(RelocateMove,
		[]model.CloudPath{mustParse(vpath("a1", ""))}, mustParse(vpath("a1", "dst")), accIDs, roots)
	if model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("搬迁账号根应报 PARAM_INVALID，实际 %v", err)
	}
}

// TestEstimateDelete 覆盖 T02 验收点②：1.2GB 单文件、60 文件目录、预算超限。
func TestEstimateDelete(t *testing.T) {
	f := newFilesFixture(t, mock.Options{InitialFiles: []mock.SeedFile{
		{Path: "big/a.bin", Size: 1200 << 20},
		{Path: "dir/"},
		{Path: "dir/x1.txt", Size: 1}, {Path: "dir/x2.txt", Size: 1}, {Path: "dir/x3.txt", Size: 1},
		{Path: "dir/x4.txt", Size: 1}, {Path: "dir/x5.txt", Size: 1}, {Path: "dir/x6.txt", Size: 1},
		{Path: "dir/x7.txt", Size: 1}, {Path: "dir/x8.txt", Size: 1}, {Path: "dir/x9.txt", Size: 1},
		{Path: "dir/x10.txt", Size: 1}, {Path: "dir/x11.txt", Size: 1}, {Path: "dir/x12.txt", Size: 1},
		{Path: "dir/x13.txt", Size: 1}, {Path: "dir/x14.txt", Size: 1}, {Path: "dir/x15.txt", Size: 1},
		{Path: "dir/x16.txt", Size: 1}, {Path: "dir/x17.txt", Size: 1}, {Path: "dir/x18.txt", Size: 1},
		{Path: "dir/x19.txt", Size: 1}, {Path: "dir/x20.txt", Size: 1}, {Path: "dir/x21.txt", Size: 1},
		{Path: "dir/x22.txt", Size: 1}, {Path: "dir/x23.txt", Size: 1}, {Path: "dir/x24.txt", Size: 1},
		{Path: "dir/x25.txt", Size: 1}, {Path: "dir/x26.txt", Size: 1}, {Path: "dir/x27.txt", Size: 1},
		{Path: "dir/x28.txt", Size: 1}, {Path: "dir/x29.txt", Size: 1}, {Path: "dir/x30.txt", Size: 1},
		{Path: "dir/x31.txt", Size: 1}, {Path: "dir/x32.txt", Size: 1}, {Path: "dir/x33.txt", Size: 1},
		{Path: "dir/x34.txt", Size: 1}, {Path: "dir/x35.txt", Size: 1}, {Path: "dir/x36.txt", Size: 1},
		{Path: "dir/x37.txt", Size: 1}, {Path: "dir/x38.txt", Size: 1}, {Path: "dir/x39.txt", Size: 1},
		{Path: "dir/x40.txt", Size: 1}, {Path: "dir/x41.txt", Size: 1}, {Path: "dir/x42.txt", Size: 1},
		{Path: "dir/x43.txt", Size: 1}, {Path: "dir/x44.txt", Size: 1}, {Path: "dir/x45.txt", Size: 1},
		{Path: "dir/x46.txt", Size: 1}, {Path: "dir/x47.txt", Size: 1}, {Path: "dir/x48.txt", Size: 1},
		{Path: "dir/x49.txt", Size: 1}, {Path: "dir/x50.txt", Size: 1}, {Path: "dir/x51.txt", Size: 1},
		{Path: "dir/x52.txt", Size: 1}, {Path: "dir/x53.txt", Size: 1}, {Path: "dir/x54.txt", Size: 1},
		{Path: "dir/x55.txt", Size: 1}, {Path: "dir/x56.txt", Size: 1}, {Path: "dir/x57.txt", Size: 1},
		{Path: "dir/x58.txt", Size: 1}, {Path: "dir/x59.txt", Size: 1}, {Path: "dir/x60.txt", Size: 1},
	}})
	f.account(t, "a1")
	ctx := context.Background()

	// ① 单文件 1.2GB：Bytes 精确聚合，Incomplete=false。
	imp, err := f.svc.EstimateDelete(ctx, []string{vpath("a1", "big/a.bin")}, true)
	if err != nil {
		t.Fatalf("聚合失败: %v", err)
	}
	if imp.Files != 1 || imp.Incomplete {
		t.Fatalf("单文件影响面异常: %+v", imp)
	}
	if imp.Bytes != 1200<<20 {
		t.Fatalf("单文件字节 = %d，期望 %d", imp.Bytes, int64(1200)<<20)
	}
	if !imp.NeedsConfirm(1) {
		t.Fatal("1.2GB 单文件必须触发二次确认")
	}

	// ② 60 文件的目录：Files = 目录自身 1 + 子项 60 = 61。
	imp, err = f.svc.EstimateDelete(ctx, []string{vpath("a1", "dir")}, false)
	if err != nil {
		t.Fatalf("聚合失败: %v", err)
	}
	if imp.Files != 61 || imp.Incomplete {
		t.Fatalf("目录影响面异常: Files=%d Incomplete=%v", imp.Files, imp.Incomplete)
	}
	if !imp.NeedsConfirm(1) {
		// 契约只写了"paths>50 或 bytes>1GB"，但一个含 60 文件的目录按契约
		// 不触发确认——这正是 FR-24 要防的"一次丢 60 个文件"。
		t.Fatal("展开条目数 > 50 必须触发二次确认")
	}

	// ③ 把预算压到 1 条 → Incomplete 且 Bytes 回 0（"0 = 未知"契约语义）。
	old := deleteAggregateMaxEntries
	deleteAggregateMaxEntries = 1
	t.Cleanup(func() { deleteAggregateMaxEntries = old })

	imp, err = f.svc.EstimateDelete(ctx, []string{vpath("a1", "dir")}, false)
	if err != nil {
		t.Fatalf("聚合失败: %v", err)
	}
	if !imp.Incomplete {
		t.Fatalf("预算超限应判 Incomplete: %+v", imp)
	}
	if imp.Bytes != 0 {
		t.Fatalf("Incomplete 时 bytes 必须回 0（未知），实际 %d", imp.Bytes)
	}
	if !imp.NeedsConfirm(1) {
		t.Fatal("聚合不完整时必须强制确认（安全默认）")
	}

	// ④ 不存在的路径计 1 条但不计字节（不报错）：影响面回答"提交了多少目标"。
	imp, err = f.svc.EstimateDelete(ctx, []string{vpath("a1", "no-such-file.bin")}, false)
	if err != nil {
		t.Fatalf("聚合不存在路径失败: %v", err)
	}
	if imp.Files != 1 || imp.Bytes != 0 || imp.Incomplete {
		t.Fatalf("不存在路径应计 1 条 0 字节: %+v", imp)
	}
}

// TestDeleteBatchPartialFailure 覆盖 T02 验收点③：3 条里 1 条不存在 → 2 成功 1 失败，
// 且失败项带 CLOUD_NOT_FOUND。
func TestDeleteBatchPartialFailure(t *testing.T) {
	f := newFilesFixture(t, mock.Options{InitialFiles: []mock.SeedFile{
		{Path: "a.txt", Content: []byte("a")},
		{Path: "b.txt", Content: []byte("b")},
	}})
	f.account(t, "a1")
	ctx := context.Background()

	res, err := f.svc.DeleteBatch(ctx, []string{
		vpath("a1", "a.txt"), vpath("a1", "b.txt"), vpath("a1", "missing.txt"),
	}, true)
	if err != nil {
		t.Fatalf("批量删除失败: %v", err)
	}
	if len(res.Succeeded) != 2 {
		t.Fatalf("成功 %d 条，期望 2 条：%+v", len(res.Succeeded), res)
	}
	if len(res.Failed) != 1 || res.Failed[0].Code != string(model.CodeCloudNotFound) {
		t.Fatalf("失败项异常: %+v", res.Failed)
	}
	if res.Failed[0].Path != vpath("a1", "missing.txt") {
		t.Fatalf("失败项应回显**提交的** path，实际 %q", res.Failed[0].Path)
	}
}

// TestDeleteBatchTrashGate 覆盖 R3 的能力闸门：trash 不支持时整批拒绝，
// 且**不产生任何删除副作用**（CheckDeleteMode 在签发挑战之前就会被调用）。
func TestDeleteBatchTrashGate(t *testing.T) {
	caps := mock.DefaultCapability()
	caps.SupportsTrash = false
	f := newFilesFixture(t, mock.Options{
		Caps:         caps,
		InitialFiles: []mock.SeedFile{{Path: "keep.txt", Content: []byte("keep")}},
	})
	f.account(t, "a1")
	ctx := context.Background()
	paths := []string{vpath("a1", "keep.txt"), vpath("a1", "keep2.txt")}

	err := f.svc.CheckDeleteMode(ctx, paths, false)
	if err == nil {
		t.Fatal("驱动不支持回收站时 mode=trash 必须被拒绝")
	}
	appErr, _ := model.AsAppError(err)
	if appErr.Code != model.CodeDriverUnsupported {
		t.Fatalf("闸门错误码 = %s，期望 DRIVER_UNSUPPORTED（由 API 重映射 501）", appErr.Code)
	}

	// DeleteBatch 的兜底闸门同样要拒绝，且一条都不能删掉。
	if _, err := f.svc.DeleteBatch(ctx, paths, false); err == nil {
		t.Fatal("DeleteBatch 的兜底闸门未生效")
	}
	if n := f.driverOf(t, 0).CallCount("Delete"); n != 0 {
		t.Fatalf("闸门拒绝后不应调用驱动 Delete，实际调用 %d 次", n)
	}

	// permanent 模式不受该闸门限制。
	if err := f.svc.CheckDeleteMode(ctx, paths, true); err != nil {
		t.Fatalf("mode=permanent 不该被闸门拒绝: %v", err)
	}
}

// TestCopyBatchWithoutNativeCopy 覆盖 T02 验收点④：SupportsCopy=false 时
// 逐条 DRIVER_UNSUPPORTED 且 Degraded=false（不谎报降级成功）。
func TestCopyBatchWithoutNativeCopy(t *testing.T) {
	caps := mock.DefaultCapability()
	caps.SupportsCopy = false
	f := newFilesFixture(t, mock.Options{
		Caps:         caps,
		InitialFiles: []mock.SeedFile{{Path: "src/a.txt", Content: []byte("a")}},
	})
	f.account(t, "a1")
	ctx := context.Background()

	if _, err := f.svc.Mkdir(ctx, vpath("a1", "dst")); err != nil {
		t.Fatalf("建目标目录失败: %v", err)
	}
	res, err := f.svc.CopyBatch(ctx, []string{vpath("a1", "src/a.txt")}, vpath("a1", "dst"),
		model.MoveConflictAsk, true)
	if err != nil {
		t.Fatalf("批量复制失败: %v", err)
	}
	if res.Degraded {
		t.Fatal("本期没有下载→上传降级，Degraded 必须为 false")
	}
	if len(res.Failed) != 1 || res.Failed[0].Code != string(model.CodeDriverUnsupported) {
		t.Fatalf("失败项异常: %+v", res.Failed)
	}
	if n := f.driverOf(t, 0).CallCount("Copy"); n != 0 {
		t.Fatalf("能力不足时不应调用驱动 Copy，实际 %d 次", n)
	}
}

// TestMoveBatchCrossAccountRejected 覆盖 T02 验收点⑤：跨账号 → DRIVER_UNSUPPORTED
// （由 API 重映射 501），且不产生任何 transfer_tasks 行。
func TestMoveBatchCrossAccountRejected(t *testing.T) {
	f := newFilesFixture(t, mock.Options{})
	f.account(t, "a1")
	f.account(t, "a2")
	ctx := context.Background()

	before, err := f.svc.Store().Transfers().CountByState(ctx)
	if err != nil {
		t.Fatalf("统计任务失败: %v", err)
	}
	_, err = f.svc.MoveBatch(ctx, []string{vpath("a1", "x.txt")}, vpath("a2", "dst"), model.MoveConflictAsk)
	if err == nil {
		t.Fatal("跨账号移动必须被拒绝")
	}
	appErr, _ := model.AsAppError(err)
	if appErr.Code != model.CodeDriverUnsupported {
		t.Fatalf("跨账号错误码 = %s，期望 DRIVER_UNSUPPORTED", appErr.Code)
	}
	after, cerr := f.svc.Store().Transfers().CountByState(ctx)
	if cerr != nil {
		t.Fatalf("统计任务失败: %v", cerr)
	}
	if len(after) != len(before) {
		t.Fatalf("跨账号被拒绝后不该产生中转任务: before=%v after=%v", before, after)
	}
}

// TestMoveBatchConflictPolicies 覆盖批内四态（ask/skip/overwrite/rename）。
func TestMoveBatchConflictPolicies(t *testing.T) {
	f := newFilesFixture(t, mock.Options{InitialFiles: []mock.SeedFile{
		{Path: "src/report.txt", Content: []byte("new")},
		{Path: "dst/report.txt", Content: []byte("old")},
	}})
	f.account(t, "a1")
	ctx := context.Background()
	src := vpath("a1", "src/report.txt")
	dst := vpath("a1", "dst")

	// ask（默认）：该条失败，整批仍 200 语义（服务层返回结果不返回错误）。
	res, err := f.svc.MoveBatch(ctx, []string{src}, dst, model.MoveConflictAsk)
	if err != nil {
		t.Fatalf("ask 策略不该整批失败: %v", err)
	}
	if len(res.Failed) != 1 || res.Failed[0].Code != string(model.CodeCloudConflict) {
		t.Fatalf("ask 策略应逐条 CLOUD_CONFLICT: %+v", res.Failed)
	}
	if len(res.RelayTaskIDs) != 0 {
		t.Fatalf("relayTaskIds 本期恒为空，实际 %v", res.RelayTaskIDs)
	}

	// skip：不调用驱动，计为成功（"已是期望状态"）。
	res, err = f.svc.MoveBatch(ctx, []string{src}, dst, model.MoveConflictSkip)
	if err != nil {
		t.Fatalf("skip 策略失败: %v", err)
	}
	if len(res.Succeeded) != 1 || len(res.Failed) != 0 {
		t.Fatalf("skip 策略应计为成功: %+v", res)
	}
	if n := f.driverOf(t, 0).CallCount("Move"); n != 0 {
		t.Fatalf("skip 策略不应调用驱动 Move，实际 %d 次", n)
	}

	// overwrite：目标是文件 → 先删后移动，内容变为 src 的内容。
	res, err = f.svc.MoveBatch(ctx, []string{src}, dst, model.MoveConflictOverwrite)
	if err != nil {
		t.Fatalf("overwrite 策略失败: %v", err)
	}
	if len(res.Succeeded) != 1 || len(res.Failed) != 0 {
		t.Fatalf("overwrite 策略应成功: %+v", res)
	}
	// mock 的回收站**保留条目占用名字**（只有 List/Stat 跳过），因此第一次
	// Move 会 CLOUD_CONFLICT，服务层退一步永久删除目标后重试一次 —— 这是
	// "换真实驱动不会有、但不处理就无法覆盖"的一条路径，故这里只断言副作用。
	if n := f.driverOf(t, 0).CallCount("Move"); n < 1 {
		t.Fatalf("overwrite 策略应调用驱动 Move，实际 %d 次", n)
	}
	if _, serr := f.svc.StatFile(ctx, vpath("a1", "dst/report.txt")); serr != nil {
		t.Fatalf("overwrite 后目标应存在: %v", serr)
	}
	if _, serr := f.svc.StatFile(ctx, src); serr == nil {
		t.Fatal("overwrite 后源不应再存在")
	}

	// rename：目标已存在 → 生成 "report (1).txt"。
	f2 := newFilesFixture(t, mock.Options{InitialFiles: []mock.SeedFile{
		{Path: "src/report.txt", Content: []byte("new")},
		{Path: "dst/report.txt", Content: []byte("old")},
	}})
	f2.account(t, "b1")
	res, err = f2.svc.MoveBatch(context.Background(),
		[]string{vpath("b1", "src/report.txt")}, vpath("b1", "dst"), model.MoveConflictRename)
	if err != nil {
		t.Fatalf("rename 策略失败: %v", err)
	}
	if len(res.Succeeded) != 1 {
		t.Fatalf("rename 策略应成功: %+v", res)
	}
	if _, err := f2.svc.StatFile(context.Background(), vpath("b1", "dst/report (1).txt")); err != nil {
		t.Fatalf("rename 后应存在 \"report (1).txt\": %v", err)
	}
}

// TestCopyBatchRecursiveFalseDirectory 覆盖 T04 验收点④的服务层部分：
// recursive=false + 目录源 → 该条 PARAM_INVALID，且 degraded=false。
func TestCopyBatchRecursiveFalseDirectory(t *testing.T) {
	f := newFilesFixture(t, mock.Options{InitialFiles: []mock.SeedFile{
		{Path: "tree/leaf.txt", Content: []byte("x")},
	}})
	f.account(t, "a1")
	ctx := context.Background()

	if _, merr := f.svc.Mkdir(ctx, vpath("a1", "target")); merr != nil {
		t.Fatalf("建目标目录失败: %v", merr)
	}
	res, err := f.svc.CopyBatch(ctx, []string{vpath("a1", "tree")}, vpath("a1", "target"),
		model.MoveConflictAsk, false)
	if err != nil {
		t.Fatalf("批量复制失败: %v", err)
	}
	if res.Degraded {
		t.Fatal("recurive=false 的目录复制不是降级，Degraded 必须为 false")
	}
	if len(res.Failed) != 1 || res.Failed[0].Code != string(model.CodeParamInvalid) {
		t.Fatalf("应逐条 PARAM_INVALID: %+v", res.Failed)
	}
	if n := f.driverOf(t, 0).CallCount("Copy"); n != 0 {
		t.Fatalf("拒绝的分支不该调用驱动 Copy，实际 %d 次", n)
	}
}
