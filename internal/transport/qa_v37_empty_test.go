// qa_v37_empty_test.go —— QA 独立验收（2026-12-10，0 字节上传 P0，#37）。
//
// 与 engineer 的 zero_byte_guard_test.go 的分工：
//   - 他验"护栏抛出的码对不对"；
//   - 本文件验**行为边界**：分片入口的拒绝时机（必须在建会话之前）、
//     改道是否只作用于 0 字节（不能一刀切把所有文件都打成整文件单发）、
//     以及 putEmpty 会不会吞掉本来可自愈的重试语义。
//
// 另含对本次修复引入的新回归（P1-1：空文件绕过父目录创建）的断言——
// engineer 已修复（改道移入 doUpload 闭包，父目录确保 + NOT_FOUND 兜底共用），
// 本用例由 t.Skip 转正为正式断言。
package transport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// TestQA_V37_PutMultipartRejectsBeforeSession 分片入口的拒绝必须在**建会话之前**：
// 一旦先 CreateUploadSession 再拒绝，云端就已经多了一个零分片的孤儿会话。
func TestQA_V37_PutMultipartRejectsBeforeSession(t *testing.T) {
	env := newEnv(t)
	path := filepath.Join(env.dir, "empty.bin")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("创建空文件失败: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("打开空文件失败: %v", err)
	}
	defer f.Close()

	task := env.newTask(model.TransferUpload, path, "/mock/acc1/empty.bin")
	dst, _ := model.ParseCloudPath(task.DstPath)
	plan := model.Plan{Mode: model.PlanMultipart, ChunkSize: 1 << 20, ChunkCount: 1}

	uerr := env.e.putMultipart(env.ctx, task, env.m, env.m, dst, f, 0, plan)
	if model.CodeOf(uerr) != model.CodeParamEmptyFileUnsupported {
		t.Fatalf("0 字节走分片必须返回 %s，实际 %v", model.CodeParamEmptyFileUnsupported, uerr)
	}
	if n := env.m.CallCount("CreateUploadSession"); n != 0 {
		t.Fatalf("拒绝必须发生在建会话之前，实际建了 %d 个会话（云端孤儿会话）", n)
	}
	if n := env.m.CallCount("PutPart"); n != 0 {
		t.Fatalf("0 字节不得提交任何分片，实际 %d 次", n)
	}
	if n := env.m.CallCount("Upload"); n != 0 {
		t.Fatalf("拒绝时不得再向驱动发起整文件上传，实际 %d 次", n)
	}
	// 拒绝不得留下"看起来有断点"的会话字段：否则下次尝试会去 Resume 一个不存在的会话。
	if task.RemoteSession != "" || task.ChunkCount != 0 {
		t.Fatalf("拒绝后任务不得残留会话状态: remote=%q chunks=%d", task.RemoteSession, task.ChunkCount)
	}
}

// TestQA_V37_DiversionAppliesOnlyToZero 改道边界：0 字节整文件单发，非空仍走分片。
//
// 防的是"一刀切"式误修：把所有文件都塞进 putWhole 也能让 0 字节用例变绿，
// 但会丢掉分片/断点续传（大文件重传全量）。
func TestQA_V37_DiversionAppliesOnlyToZero(t *testing.T) {
	// ① 0 字节：零会话、零分片、一次整文件上传。
	env0 := newEnv(t)
	src0, _ := env0.writeFile(t, "empty.txt", 0)
	got0 := env0.submit(t, env0.newTask(model.TransferUpload, src0, "/mock/acc1/empty.txt"), 15e9)
	if got0.State != model.TransferDone {
		t.Fatalf("0 字节应成功: state=%s code=%s", got0.State, got0.ErrorCode)
	}
	if n := env0.m.CallCount("CreateUploadSession"); n != 0 {
		t.Fatalf("0 字节不得建分片会话，实际 %d 次", n)
	}
	if n := env0.m.CallCount("PutPart"); n != 0 {
		t.Fatalf("0 字节不得提交分片，实际 %d 次", n)
	}
	if n := env0.m.CallCount("Upload"); n != 1 {
		t.Fatalf("0 字节应恰好整文件上传 1 次，实际 %d 次", n)
	}

	// ② 9MB（> mock 的 SingleShotMaxSize=4MB）：必须仍走分片（会话 1 + 多片）。
	env1 := newEnv(t)
	src1, _ := env1.writeFile(t, "big.bin", 9<<20)
	got1 := env1.submit(t, env1.newTask(model.TransferUpload, src1, "/mock/acc1/big.bin"), 60e9)
	if got1.State != model.TransferDone {
		t.Fatalf("9MB 应成功: state=%s code=%s detail=%s", got1.State, got1.ErrorCode, got1.ErrorDetail)
	}
	if n := env1.m.CallCount("CreateUploadSession"); n != 1 {
		t.Fatalf("大文件应建 1 个分片会话，实际 %d 次（改道被一刀切了？）", n)
	}
	if n := env1.m.CallCount("PutPart"); n < 2 {
		t.Fatalf("大文件应多次分片上传，实际 %d 次（退化成整文件单发了）", n)
	}
}

// TestQA_V37_PutEmptyKeepsSelfHealingErrors 空文件护栏不得吞掉可自愈错误。
//
// putEmpty 只应把 DRIVER_UNSUPPORTED / 兜底 UNMAPPED 转成空文件业务码；
// NET_TIMEOUT 这类可退避错误必须原样透出，否则一次网络抖动就会让空文件永久失败。
func TestQA_V37_PutEmptyKeepsSelfHealingErrors(t *testing.T) {
	// ① 只失败第一次：必须自动重试并成功（证明没被转成不可重试的 PARAM_ 码）。
	env := newEnv(t)
	env.m.AddFault(mock.Fault{Method: "Upload", OnCall: 1, Code: model.CodeNetTimeout})
	src, _ := env.writeFile(t, "empty.txt", 0)
	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/empty.txt"), 30e9)
	if got.State != model.TransferDone {
		t.Fatalf("首次超时后应重试成功: state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}
	if n := env.m.CallCount("Upload"); n != 2 {
		t.Fatalf("应恰好重试一次（共 2 次 Upload），实际 %d 次", n)
	}

	// ② 每次都超时：终态码必须是 NET_TIMEOUT（可诊断），不是"空文件不支持"（误导）。
	env2 := newEnv(t)
	env2.m.AddFault(mock.Fault{Method: "Upload", Code: model.CodeNetTimeout})
	src2, _ := env2.writeFile(t, "empty.txt", 0)
	task := env2.newTask(model.TransferUpload, src2, "/mock/acc1/empty.txt")
	task.MaxAttempt = 3
	got2 := env2.submit(t, task, 60e9)
	if got2.State != model.TransferFailed {
		t.Fatalf("持续超时应终态失败: state=%s", got2.State)
	}
	if got2.ErrorCode != string(model.CodeNetTimeout) {
		t.Fatalf("错误码 = %s，期望 %s（网络问题不能被报成「不支持空文件」）", got2.ErrorCode, model.CodeNetTimeout)
	}
	if got2.Attempt < 2 {
		t.Fatalf("应真实重试过（attempt≥2），实际 attempt=%d", got2.Attempt)
	}
}

// TestQA_V37_PlanChunksZeroIsAlwaysSingleShot 规划层不变式：
// 任何"像人样"的能力声明都不会把 0 字节规划成分片方案（0 片的上传会话必被云端拒）。
func TestQA_V37_PlanChunksZeroIsAlwaysSingleShot(t *testing.T) {
	caps := []struct {
		name string
		c    model.Capability
	}{
		{"mock 默认", mock.DefaultCapability()},
		{"无分片能力", func() model.Capability {
			c := mock.DefaultCapability()
			c.SupportsMultipart = false
			return c.Normalize()
		}()},
		{"单发上限为 0", func() model.Capability {
			c := mock.DefaultCapability()
			c.SingleShotMaxSize = 0
			return c.Normalize()
		}()},
		{"最小片 10MB", func() model.Capability {
			c := mock.DefaultCapability()
			c.MinChunkSize = 10 << 20
			return c.Normalize()
		}()},
	}
	for _, cc := range caps {
		plan, err := cc.c.PlanChunks(0)
		if err != nil {
			t.Fatalf("%s: 0 字节不应规划失败: %v", cc.name, err)
		}
		if plan.Mode != model.PlanSingleShot || plan.ChunkCount != 1 || plan.ChunkSize != 0 {
			t.Fatalf("%s: 0 字节被规划为 %s/%d 片/%d 字节 —— 云端会回 IncompleteUpload",
				cc.name, plan.Mode, plan.ChunkCount, plan.ChunkSize)
		}
	}
}

// TestQA_V37_ZeroByteAlsoEnsuresParents 空文件与非空文件必须共享同一条父目录前置逻辑。
//
// 【P1-1 已修复（engineer，2026-12-10）】曾经 runUpload 把 size==0 的改道放在
// ensureCloudParents 之前：空文件传进"尚不存在的云端子目录"时 Mkdir=0，也拿不到
// CLOUD_NOT_FOUND 的一次补救重试（该码 PolicyFail，一次即终态）；同目录的非空文件却成功。
// 修法：改道移入 doUpload 闭包首行，父目录确保 + NOT_FOUND 兜底重试由调用侧共用。
func TestQA_V37_ZeroByteAlsoEnsuresParents(t *testing.T) {
	// ① 空文件与新目录：必须创建父目录且成功（非空文件为对照，两者结论必须一致）。
	for _, size := range []int64{0, 64} {
		env := newEnv(t)
		src, _ := env.writeFile(t, "x.txt", size)
		got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/newdir/sub/x.txt"), 30e9)
		if got.State != model.TransferDone {
			t.Errorf("size=%d 应成功: state=%s code=%s", size, got.State, got.ErrorCode)
		}
		if n := env.m.CallCount("Mkdir"); n < 1 {
			t.Errorf("size=%d 上传应确保父目录存在，实际 Mkdir=%d 次", size, n)
		}
	}

	// ② 空文件首次撞 CLOUD_NOT_FOUND（云端目录短暂不可见）：必须补救重试后成功，
	//    不得把空文件判成终态失败——这正是 P1-1 里"少一次兜底"会踩到的场景。
	env := newEnv(t)
	env.m.AddFault(mock.Fault{Method: "Upload", OnCall: 1, Code: model.CodeCloudNotFound})
	src, _ := env.writeFile(t, "x.txt", 0)
	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/newdir2/sub/x.txt"), 30e9)
	if got.State != model.TransferDone {
		t.Fatalf("空文件遇一次 CLOUD_NOT_FOUND 应自动补救成功: state=%s code=%s detail=%s",
			got.State, got.ErrorCode, got.ErrorDetail)
	}
	if n := env.m.CallCount("Upload"); n != 2 {
		t.Fatalf("应恰好补救重试一次（共 2 次 Upload），实际 %d 次", n)
	}
	if n := env.m.CallCount("Mkdir"); n < 1 {
		t.Fatalf("补救重试前必须重建父目录，实际 Mkdir=%d 次", n)
	}
}
