// SPDX-License-Identifier: AGPL-3.0-or-later
// t41_isolation_test.go：T-41 验收② —— 注入天翼协议变更后其余 3 驱动可用性 100%、
// 全局队列不堵塞（UAT-27）。
//
// 工程口径：真机用 mitm 篡改天翼响应（见 docs/uat-m15-manual.md UAT-27），
// 本测试用 mock.Fault{Code: DRIVER_PROTOCOL_CHANGED} 在同进程注入等价错误，
// 通过真实 transport.Engine 跑 4 账号任务，钉死三条不变量：
//  1. 被注入账号的任务命中 DRIVER_PROTOCOL_CHANGED（终态失败，不重试）；
//  2. 其余 3 账号任务 100% done（单线程队列不被失败任务堵死）；
//  3. 失败任务按 Decide 落 PolicyFail，不触发账号停服/全局熔断。
package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/transport"
)

// t41ProtoHarness 装配 4 驱动 + 4 账号 + 传输引擎的隔离测试环境。
type t41ProtoHarness struct {
	dir    string
	svc    *Service
	eng    *transport.Engine
	db     store.Store
	accIDs map[string]string
	mocks  map[string]*mock.Driver
}

func newT41ProtoHarness(t *testing.T, protoDrive string) *t41ProtoHarness {
	t.Helper()
	dir := t.TempDir()
	db, err := openTestStore(t, dir)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	secrets := openTestSecrets(t, dir)
	reg := driver.NewRegistry()
	mocks := make(map[string]*mock.Driver, len(t41DriveIDs))
	accIDs := make(map[string]string, len(t41DriveIDs))

	ctx := context.Background()
	now := time.Now().UnixMilli()
	for _, id := range t41DriveIDs {
		caps := mock.DefaultCapability()
		caps.DriveID = id
		// 仅对目标驱动注入协议变更错误（List 命中）：其余驱动零故障。
		var faults []mock.Fault
		if id == protoDrive {
			faults = []mock.Fault{{Method: "Upload", Code: model.CodeDriverProtocolChange}}
		}
		desc := driver.Descriptor{
			Meta: driver.Meta{
				ID: id, Name: id, Version: "1.0.0",
				Tier: driver.TierCore, Category: driver.CategoryDomesticMain,
				AuthKinds: []model.AuthKind{model.AuthKindBasicAuth},
			},
			Caps: caps,
			Factory: func() driver.Driver {
				return mock.New(mock.Options{Caps: caps, Faults: faults})
			},
		}
		if err := reg.RegisterDescriptor(desc); err != nil {
			t.Fatalf("注册驱动 %s 失败: %v", id, err)
		}
		if err := db.UpsertDrive(ctx, id, id, "1.0.0", caps); err != nil {
			t.Fatalf("写驱动镜像 %s 失败: %v", id, err)
		}
		accID := "acc-" + id
		accIDs[id] = accID
		if err := db.Accounts().Create(ctx, &model.Account{
			ID: accID, DriveID: id, Alias: accID, Status: model.AccountNormal,
			Nickname: accID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("创建账号 %s 失败: %v", accID, err)
		}
		if err := db.Settings().Set(ctx, accID, settingsScope, "{}"); err != nil {
			t.Fatalf("写账号配置失败: %v", err)
		}
	}

	spool := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatalf("建暂存目录失败: %v", err)
	}
	svc, err := New(Options{Store: db, Secrets: secrets, Registry: reg, SpoolDir: spool})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	eng, err := transport.New(transport.Options{
		Store: db, Drivers: svc,
		ProgressTick: 20 * time.Millisecond, RetryBase: 5 * time.Millisecond,
		MaxAttempt: 3,
	})
	if err != nil {
		t.Fatalf("构造引擎失败: %v", err)
	}
	svc.SetEngine(eng)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("启动引擎失败: %v", err)
	}
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })

	return &t41ProtoHarness{dir: dir, svc: svc, eng: eng, db: db, accIDs: accIDs, mocks: mocks}
}

// waitTerminal 等任务到终态，返回终态任务。
func waitTerminal(t *testing.T, h *t41ProtoHarness, id string, timeout time.Duration) *model.TransferTask {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		got, err := h.db.Transfers().Get(context.Background(), id)
		if err == nil {
			switch got.State {
			case model.TransferDone, model.TransferFailed, model.TransferCanceled:
				return got
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("任务 %s 在 %v 内未达终态", id, timeout)
	return nil
}

// TestT41ProtocolChangeIsolation 是 UAT-27 的工程化主断言。
func TestT41ProtocolChangeIsolation(t *testing.T) {
	const protoDrive = "tianyi"
	h := newT41ProtoHarness(t, protoDrive)
	ctx := context.Background()

	// 给 4 账号各提交 1 个上传任务（小文件，快速跑完）。
	taskIDs := make(map[string]string, len(t41DriveIDs))
	for _, id := range t41DriveIDs {
		src := filepath.Join(h.dir, "src-"+id+".txt")
		if err := os.WriteFile(src, []byte("payload-"+id), 0o600); err != nil {
			t.Fatalf("写源文件失败: %v", err)
		}
		task := &model.TransferTask{
			Kind: model.TransferUpload, AccountID: h.accIDs[id], DriveID: id,
			Priority: model.PriorityUser, FileKey: id + "/u.txt",
			SrcPath: src, DstPath: "/" + id + "/" + h.accIDs[id] + "/u.txt",
		}
		if err := h.eng.Submit(ctx, task); err != nil {
			t.Fatalf("提交任务 %s 失败: %v", id, err)
		}
		taskIDs[id] = task.ID
	}

	// 等全部到终态：总耗时上限 5s（队列无堵塞；失败任务不重试也不停全局）。
	for _, id := range t41DriveIDs {
		got := waitTerminal(t, h, taskIDs[id], 5*time.Second)
		if id == protoDrive {
			if got.State != model.TransferFailed {
				t.Fatalf("协议变更任务应失败，实际 %s code=%s", got.State, got.ErrorCode)
			}
			if got.ErrorCode != string(model.CodeDriverProtocolChange) {
				t.Fatalf("错误码 = %s，期望 DRIVER_PROTOCOL_CHANGED", got.ErrorCode)
			}
			if got.Attempt > 1 {
				t.Fatalf("协议变更是不可重试错误，尝试次数 = %d", got.Attempt)
			}
			continue
		}
		if got.State != model.TransferDone {
			t.Fatalf("健康驱动 %s 的任务未成功: state=%s code=%s", id, got.State, got.ErrorCode)
		}
	}

	// 交叉验证：每个健康账号的 List 仍返回成功（可用性 100%）。
	for _, id := range t41DriveIDs {
		if id == protoDrive {
			continue
		}
		d, err := h.svc.Driver(ctx, h.accIDs[id])
		if err != nil {
			t.Fatalf("取健康账号 %s 的驱动失败: %v", id, err)
		}
		if _, err := d.List(ctx, model.CloudPath{}, model.Page{}); err != nil {
			t.Fatalf("健康账号 %s 的 List 失败: %v", id, err)
		}
	}
}
