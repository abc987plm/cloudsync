// QA 独立复验 V3：attempt 记账不得破坏状态机。
//
// 与 engine_attempt_test.go 的差异：
//   - 多轮失败后成功（attempt=3），而不是只测 1 次抖动；
//   - 直接验证 SaveProgress 不碰 state/error_code（读 SQL 语义，不靠推测）；
//   - 验证 recordAttempt 在 attempt<=0 时是 no-op；
//   - 注入 Store 写失败，验证 best-effort：SaveProgress 红 → SetState 仍要落终态。
package transport

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// qaFailingProgressStore 只让 SaveProgress 失败，其余全部透传（best-effort 验证用）。
type qaFailingProgressStore struct {
	store.Store
}

func (s qaFailingProgressStore) Transfers() store.TransferTaskStore {
	return qaFailingProgressTransfers{TransferTaskStore: s.Store.Transfers()}
}

type qaFailingProgressTransfers struct {
	store.TransferTaskStore
}

func (t qaFailingProgressTransfers) SaveProgress(context.Context, string, int64, []byte, string, int, *int64) error {
	return model.E(model.CodeStoreIO, "QA 注入：进度写失败")
}

// newQAEnv 装配引擎（可注入 Store 包装）；其余与 newEnv 同构但允许自定义选项。
func newQAEnv(t *testing.T, wrap func(store.Store) store.Store, opts ...func(*mock.Options)) *testEnv {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "qa.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var mo mock.Options
	for _, fn := range opts {
		fn(&mo)
	}
	m := mock.New(mo)
	if err := m.Init(ctx, model.AccountConfig{AccountID: "acc1", DriveID: "mock", Alias: "acc1"}); err != nil {
		t.Fatalf("初始化 mock 驱动失败: %v", err)
	}
	if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0", mock.DefaultCapability()); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{ID: "acc1", DriveID: "mock", Alias: "acc1"}); err != nil {
		t.Fatalf("创建账号行失败: %v", err)
	}
	var st store.Store = db
	if wrap != nil {
		st = wrap(db)
	}
	e, err := New(Options{Store: st, Drivers: fixedDrivers{d: m}, Now: time.Now, RetryBase: time.Millisecond})
	if err != nil {
		t.Fatalf("构造引擎失败: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop(ctx) })
	if err := e.Start(ctx); err != nil {
		t.Fatalf("启动引擎失败: %v", err)
	}
	return &testEnv{e: e, db: db, m: m, dir: t.TempDir(), ctx: ctx}
}

// TestQAAttemptAfterTwoFailures 连续 2 次网络失败后成功：attempt 必须是 3。
func TestQAAttemptAfterTwoFailures(t *testing.T) {
	env := newQAEnv(t, nil, func(o *mock.Options) {
		o.Faults = []mock.Fault{
			{Method: "Upload", OnCall: 1, Code: model.CodeNetTimeout},
			{Method: "Upload", OnCall: 2, Code: model.CodeNetReset},
		}
	})
	src, _ := env.writeFile(t, "two-fail.bin", 64)

	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/two-fail.bin"), 30*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("两次抖动后应成功：state=%s code=%s", got.State, got.ErrorCode)
	}
	if got.Attempt != 3 {
		t.Fatalf("attempt = %d，期望 3（第 3 次才成功）", got.Attempt)
	}
	if got.ErrorCode != "" || got.ErrorDetail != "" {
		t.Fatalf("done 任务残留错误信息：code=%q detail=%q", got.ErrorCode, got.ErrorDetail)
	}
}

// TestQARecordAttemptNoopOnNonPositive 直接调 recordAttempt：attempt<=0 必须 no-op。
func TestQARecordAttemptNoopOnNonPositive(t *testing.T) {
	env := newQAEnv(t, nil)
	ctx := env.ctx

	task := &model.TransferTask{
		ID: "qa-noop", Kind: model.TransferUpload, AccountID: "acc1", DriveID: "mock",
		Priority: model.PriorityUser, FileKey: "qa:noop", SrcPath: "x", DstPath: "/mock/acc1/x",
		Attempt: 3,
	}
	if err := env.e.opts.Store.Transfers().Create(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	next := env.e.now().Add(time.Hour).UnixMilli()
	if err := env.e.opts.Store.Transfers().SaveProgress(ctx, task.ID, 0, nil, "", 3, &next); err != nil {
		t.Fatalf("预置进度失败: %v", err)
	}

	env.e.recordAttempt(ctx, task, 0)
	env.e.recordAttempt(ctx, task, -2)

	got, err := env.e.opts.Store.Transfers().Get(ctx, task.ID)
	if err != nil {
		t.Fatalf("读任务失败: %v", err)
	}
	if got.Attempt != 3 {
		t.Fatalf("attempt = %d，期望保持 3（非正值必须 no-op）", got.Attempt)
	}
	if got.NextRetryAt == nil || *got.NextRetryAt != next {
		t.Fatalf("no-op 不应改动 next_retry_at：%v", got.NextRetryAt)
	}
}

// TestQASaveProgressKeepsStateAndErrorCode 读 SQL 语义：SaveProgress 不得改
// state / error_code / error_detail，SetState 不得改 attempt。
func TestQASaveProgressKeepsStateAndErrorCode(t *testing.T) {
	env := newQAEnv(t, nil)
	ctx := env.ctx

	task := &model.TransferTask{
		ID: "qa-sql", Kind: model.TransferUpload, AccountID: "acc1", DriveID: "mock",
		Priority: model.PriorityUser, FileKey: "qa:sql", SrcPath: "x", DstPath: "/mock/acc1/x",
	}
	if err := env.e.opts.Store.Transfers().Create(ctx, task); err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	// 先落一个 failed 终态（带错误码）。
	if err := env.e.opts.Store.Transfers().SetState(ctx, task.ID, model.TransferFailed,
		string(model.CodeNetTimeout), "timed out 原文", 123); err != nil {
		t.Fatalf("置失败态失败: %v", err)
	}
	// 再写一次进度（模拟 recordAttempt 落在终态之后）。
	if err := env.e.opts.Store.Transfers().SaveProgress(ctx, task.ID, 7, []byte{1}, "", 4, nil); err != nil {
		t.Fatalf("写进度失败: %v", err)
	}
	got, err := env.e.opts.Store.Transfers().Get(ctx, task.ID)
	if err != nil {
		t.Fatalf("读任务失败: %v", err)
	}
	if got.State != model.TransferFailed || got.ErrorCode != string(model.CodeNetTimeout) {
		t.Fatalf("SaveProgress 污染了状态/错误码：state=%s code=%s", got.State, got.ErrorCode)
	}
	if got.ErrorDetail != "timed out 原文" || got.FinishedAt != 123 {
		t.Fatalf("SaveProgress 污染了终态字段：detail=%q finishedAt=%d", got.ErrorDetail, got.FinishedAt)
	}
	if got.Attempt != 4 {
		t.Fatalf("SaveProgress 未写入 attempt：%d", got.Attempt)
	}
	// 反向：SetState 不得改 attempt。
	if err := env.e.opts.Store.Transfers().SetState(ctx, task.ID, model.TransferFailed,
		string(model.CodeNetReset), "x", 456); err != nil {
		t.Fatalf("再次置失败态失败: %v", err)
	}
	got2, err := env.e.opts.Store.Transfers().Get(ctx, task.ID)
	if err != nil {
		t.Fatalf("读任务失败: %v", err)
	}
	if got2.Attempt != 4 {
		t.Fatalf("SetState 改动了 attempt：%d", got2.Attempt)
	}
}

// TestQAProgressWriteFailureDoesNotBlockFail 注入 SaveProgress 失败：
// 终态仍须落 failed 且错误码正确（best-effort 不被进度写失败阻断）。
func TestQAProgressWriteFailureDoesNotBlockFail(t *testing.T) {
	env := newQAEnv(t, func(s store.Store) store.Store { return qaFailingProgressStore{Store: s} },
		func(o *mock.Options) {
			o.Faults = []mock.Fault{{Method: "Upload", Code: model.CodePermDenied}}
		})
	src, _ := env.writeFile(t, "denied.bin", 8)

	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/denied.bin"), 20*time.Second)
	if got.State != model.TransferFailed {
		t.Fatalf("进度写失败不得阻断终态：state=%s", got.State)
	}
	if got.ErrorCode != string(model.CodePermDenied) {
		t.Fatalf("错误码 = %s，期望 PERM_DENIED", got.ErrorCode)
	}
	// 诚实记录：进度写不进 → attempt 记不下来（best-effort 的必然代价）。
	t.Logf("进度写失败时 attempt=%d（期望 0：recordAttempt 是 best-effort，失败只记日志）", got.Attempt)
}

// TestQAProgressWriteFailureDoesNotBlockDone 同一注入下的成功路径。
func TestQAProgressWriteFailureDoesNotBlockDone(t *testing.T) {
	env := newQAEnv(t, func(s store.Store) store.Store { return qaFailingProgressStore{Store: s} })
	src, _ := env.writeFile(t, "ok.bin", 16)

	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/ok.bin"), 20*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("进度写失败不得阻断成功终态：state=%s code=%s", got.State, got.ErrorCode)
	}
	t.Logf("进度写失败时 success attempt=%d", got.Attempt)
}
