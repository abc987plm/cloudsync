// SPDX-License-Identifier: AGPL-3.0-or-later
// QA 独立复验 V1：端到端证明「线上 S3 超时 → 真的重试成功」，而不是仅错误码变好看。
//
// 与工程师的 errmap_net_test.go 的区别：
//   - 工程师测的是 mapError 纯函数 + Adapter.Upload 单次调用；
//   - 本文件用**真实 transport.Engine + 真实 SQLite + 真实 alistadapter.Adapter**
//     跑完整链路（提交 → 裁决 → 退避 → 重试 → 落库），断言 transfer_tasks
//     的终态 / attempt / EventRetry，并对三个方向做对照（可自愈 / 耗尽 / 真业务码）。
package alistadapter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
	"github.com/cloudsync/drive/internal/transport"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
)

// ---- 可注入 Put 失败的 fake 驱动（第 N 次 Put 返回指定错误）----

type qaPutFaultDriver struct {
	*fakeAlistDriver
	mu    sync.Mutex
	calls int
	err   error
	once  bool // true：只有第 1 次 Put 失败；false：每次都失败
}

func (d *qaPutFaultDriver) Put(ctx context.Context, dstDir alistmodel.Obj,
	file alistmodel.FileStreamer, up alistdriver.UpdateProgress) (alistmodel.Obj, error) {

	d.mu.Lock()
	d.calls++
	n := d.calls
	d.mu.Unlock()

	if d.err != nil && (!d.once || n == 1) {
		// 关键：错误原样返回（不包装），由 Adapter.Upload → mapError 负责映射。
		return nil, d.err
	}
	return d.fakeAlistDriver.Put(ctx, dstDir, file, up)
}

func (d *qaPutFaultDriver) PutCalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// ---- 引擎装配 ----

type qaDrivers struct{ d driver.Driver }

func (p qaDrivers) Driver(context.Context, string) (driver.Driver, error) { return p.d, nil }

type qaEnv struct {
	e    *transport.Engine
	db   *sqlite.DB
	ctx  context.Context
	mu   sync.Mutex
	evts []transport.Event
	wg   sync.WaitGroup
}

// newQAEnv 用「真实 sqlite + 真实 alistadapter」装配传输引擎。
// RetryBase 压到 1ms，只为把 5 次退避从 7.5s 缩到毫秒级（attempt 语义不变）。
func newQAEnv(t *testing.T, d driver.Driver, caps model.Capability) *qaEnv {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "qa.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	if err := db.UpsertDrive(ctx, "fake", "Fake", "1.0.0", caps); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{ID: "acc-1", DriveID: "fake", Alias: "acc-1"}); err != nil {
		t.Fatalf("创建账号行失败: %v", err)
	}
	e, err := transport.New(transport.Options{
		Store: db, Drivers: qaDrivers{d}, RetryBase: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("构造引擎失败: %v", err)
	}
	if err := e.Start(ctx); err != nil {
		t.Fatalf("启动引擎失败: %v", err)
	}
	env := &qaEnv{e: e, db: db, ctx: ctx}
	env.wg.Add(1)
	go func() {
		defer env.wg.Done()
		for ev := range e.Events() {
			env.mu.Lock()
			env.evts = append(env.evts, ev)
			env.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = e.Stop(ctx)
		env.wg.Wait()
		_ = db.Close()
	})
	return env
}

// events 返回已收集事件快照。
func (env *qaEnv) events() []transport.Event {
	env.mu.Lock()
	defer env.mu.Unlock()
	return append([]transport.Event(nil), env.evts...)
}

// uploadTask 提交一个上传任务并等待终态（10s 上限）。
func (env *qaEnv) uploadTask(t *testing.T, name string, size int64) *model.TransferTask {
	t.Helper()
	src := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(src, make([]byte, size), 0o644); err != nil {
		t.Fatalf("写源文件失败: %v", err)
	}
	task := &model.TransferTask{
		Kind: model.TransferUpload, AccountID: "acc-1", DriveID: "fake",
		Priority: model.PriorityUser, FileKey: "qa:" + name,
		SrcPath: src, DstPath: "/fake/acc-1/QA/" + name, Size: size,
	}
	if err := env.e.Submit(env.ctx, task); err != nil {
		t.Fatalf("提交任务失败: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got, err := env.db.Transfers().Get(env.ctx, task.ID)
		if err == nil {
			switch got.State {
			case model.TransferDone, model.TransferFailed, model.TransferCanceled:
				return got
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("任务 %s 未在 10s 内到终态", task.ID)
	return nil
}

// countEvents 统计某类事件。
func countEvents(evts []transport.Event, kind transport.EventKind) int {
	n := 0
	for _, ev := range evts {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// ---- V1-a：线上原文一次超时 → 第二次成功 ----

func TestQAOnlineTimeoutThenSuccessReallyRetries(t *testing.T) {
	fake := newFakeDriver()
	drv := &qaPutFaultDriver{fakeAlistDriver: fake, err: errors.New(s3TimeoutText), once: true}
	a := newAdapterWith(t, drv)
	env := newQAEnv(t, a, a.Capability())

	got := env.uploadTask(t, "506886.pdf", 512)

	if got.State != model.TransferDone {
		t.Fatalf("线上原文超时一次后应重试成功：state=%s code=%s detail=%s",
			got.State, got.ErrorCode, got.ErrorDetail)
	}
	if got.Attempt != 2 {
		t.Fatalf("成功任务落库 attempt = %d，期望 2（第 2 次才成功）", got.Attempt)
	}
	if n := drv.PutCalls(); n != 2 {
		t.Fatalf("驱动 Put 调用数 = %d，期望 2（真的重试了，不是只改了错误码）", n)
	}
	if n := countEvents(env.events(), transport.EventRetry); n < 1 {
		t.Fatalf("过程中应至少产生 1 次 EventRetry，实际 %d", n)
	}
	// 成功终态不得残留错误码/详情（SetState("", "") 的语义）。
	if got.ErrorCode != "" || got.ErrorDetail != "" {
		t.Fatalf("done 任务残留错误码/详情：code=%q detail=%q", got.ErrorCode, got.ErrorDetail)
	}
}

// ---- V1-b：一直超时 → 5 次后终态失败，错误码必须是 NET_TIMEOUT ----

func TestQAAlwaysTimeoutEndsFailedWithNetTimeout(t *testing.T) {
	fake := newFakeDriver()
	drv := &qaPutFaultDriver{fakeAlistDriver: fake, err: errors.New(s3TimeoutText)}
	a := newAdapterWith(t, drv)
	env := newQAEnv(t, a, a.Capability())

	got := env.uploadTask(t, "506886.pdf", 512)

	if got.State != model.TransferFailed {
		t.Fatalf("持续超时应终态失败：state=%s", got.State)
	}
	if got.ErrorCode != string(model.CodeNetTimeout) {
		t.Fatalf("错误码 = %s，期望 NET_TIMEOUT（不得回落到 CLOUD_BUSINESS_UNMAPPED）", got.ErrorCode)
	}
	if got.Attempt != 5 {
		t.Fatalf("失败任务 attempt = %d，期望 5（MaxAttempt 耗尽）", got.Attempt)
	}
	if n := drv.PutCalls(); n != 5 {
		t.Fatalf("驱动 Put 调用数 = %d，期望 5", n)
	}
	if n := countEvents(env.events(), transport.EventRetry); n != 4 {
		t.Fatalf("EventRetry 次数 = %d，期望 4（前 4 次失败后重试，第 5 次耗尽）", n)
	}
}

// ---- V1-c：真未知业务码 → 仍一次终态失败且仍是 CLOUD_BUSINESS_UNMAPPED ----

func TestQAWeirdBizCodeStillUnmappedSingleShot(t *testing.T) {
	fake := newFakeDriver()
	drv := &qaPutFaultDriver{fakeAlistDriver: fake, err: errors.New("code: WEIRD_BIZ_X ,msg: 未知业务返回")}
	a := newAdapterWith(t, drv)
	env := newQAEnv(t, a, a.Capability())

	got := env.uploadTask(t, "weird.pdf", 64)

	if got.State != model.TransferFailed {
		t.Fatalf("未知业务码应终态失败：state=%s", got.State)
	}
	if got.ErrorCode != string(model.CodeCloudBusinessUnmapped) {
		t.Fatalf("错误码 = %s，期望 CLOUD_BUSINESS_UNMAPPED（兜底语义不得被改动）", got.ErrorCode)
	}
	if got.Attempt != 1 {
		t.Fatalf("未知业务码 attempt = %d，期望 1（PolicyFail，不重试）", got.Attempt)
	}
	if n := drv.PutCalls(); n != 1 {
		t.Fatalf("驱动 Put 调用数 = %d，期望 1（一次就终态）", n)
	}
	if n := countEvents(env.events(), transport.EventRetry); n != 0 {
		t.Fatalf("EventRetry 次数 = %d，期望 0", n)
	}
}
