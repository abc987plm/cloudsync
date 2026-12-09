// 0 字节文件上传的路径护栏（2026-12-10，P0：D:\script 下所有 0 字节文件全灭）。
//
// 线上故障链：0 字节文件走分片会话 → 没有分片可传 → 云端回 IncompleteUpload
// （uploaded part number less than total slice part number）→ errmap 未登记 →
// CLOUD_BUSINESS_UNMAPPED → Decide=PolicyFail → attempt=1 判终态、永不重试。
//
// 本文件锁三件事：
//  1. 0 字节**绝不**创建分片会话 / 提交分片（putMultipart 硬拒绝）；
//  2. 驱动建不出空文件时给出 PARAM_EMPTY_FILE_UNSUPPORTED，而不是
//     DRIVER_UNSUPPORTED / CLOUD_BUSINESS_UNMAPPED；
//  3. 正常路径仍然是 single_shot 成功（护栏不得把好路径一起拦掉）。
package transport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// TestRunUploadZeroByteSuccess 空文件正常路径：成功，且零分片会话。
func TestRunUploadZeroByteSuccess(t *testing.T) {
	env := newEnv(t)
	src, _ := env.writeFile(t, "empty.txt", 0)

	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/empty.txt"), 15e9)
	if got.State != model.TransferDone {
		t.Fatalf("0 字节上传应成功：state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}
	if n := env.m.CallCount("CreateUploadSession"); n != 0 {
		t.Fatalf("0 字节文件不得创建分片会话，实际 %d 次", n)
	}
	if n := env.m.CallCount("PutPart"); n != 0 {
		t.Fatalf("0 字节文件不得提交任何分片，实际 %d 次", n)
	}
}

// TestRunUploadZeroByteDriverUnsupported 驱动不支持建空文件 → 明确业务码。
//
// 断言不是 DRIVER_UNSUPPORTED（用户看不出"是空文件建不出来"），
// 也不是 CLOUD_BUSINESS_UNMAPPED（不可操作）。
func TestRunUploadZeroByteDriverUnsupported(t *testing.T) {
	env := newEnv(t)
	env.m.AddFault(mock.Fault{Method: "Upload", Code: model.CodeDriverUnsupported})
	src, _ := env.writeFile(t, "empty.txt", 0)

	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/empty.txt"), 15e9)
	if got.State != model.TransferFailed {
		t.Fatalf("驱动不支持时应终态失败：state=%s", got.State)
	}
	if got.ErrorCode != string(model.CodeParamEmptyFileUnsupported) {
		t.Fatalf("错误码 = %s，期望 %s", got.ErrorCode, model.CodeParamEmptyFileUnsupported)
	}
}

// TestRunUploadZeroByteUnmappedBecomesExplicit 空文件遇兜底码 → 转明确业务码。
//
// 兜底码对空文件毫无操作性（"云端返回未映射的业务错误"），且让它落库会把
// "这个存储建不出空文件"这条结论永久埋掉。
func TestRunUploadZeroByteUnmappedBecomesExplicit(t *testing.T) {
	env := newEnv(t)
	env.m.AddFault(mock.Fault{Method: "Upload", Code: model.CodeCloudBusinessUnmapped})
	src, _ := env.writeFile(t, "empty.txt", 0)

	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/empty.txt"), 15e9)
	if got.State != model.TransferFailed {
		t.Fatalf("应终态失败：state=%s", got.State)
	}
	if got.ErrorCode != string(model.CodeParamEmptyFileUnsupported) {
		t.Fatalf("空文件的 UNMAPPED 必须转成 %s，实际 %s（detail=%s）",
			model.CodeParamEmptyFileUnsupported, got.ErrorCode, got.ErrorDetail)
	}
}

// TestPutMultipartRejectsZeroByte 直接锁分片入口：size==0 一律拒绝，且不留会话。
//
// 这是"禁止把空内容当分片提交"的最后一道闸——即使上层路径选择出了错
// （把 0 字节判成分片方案），也绝不允许真的发出零分片会话。
func TestPutMultipartRejectsZeroByte(t *testing.T) {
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

	err = env.e.putMultipart(env.ctx, task, env.m, env.m, dst, f, 0, plan)
	if model.CodeOf(err) != model.CodeParamEmptyFileUnsupported {
		t.Fatalf("0 字节走分片必须返回 %s，实际 %v", model.CodeParamEmptyFileUnsupported, err)
	}
	if n := env.m.CallCount("CreateUploadSession"); n != 0 {
		t.Fatalf("拒绝时必须发生在建会话之前，实际建了 %d 次", n)
	}
	if n := env.m.CallCount("PutPart"); n != 0 {
		t.Fatalf("0 字节不得提交分片，实际 %d 次", n)
	}
}

// TestZeroByteEnsuresCloudParents 0 字节改道不得绕过父目录确保（QA 回归，P1）。
//
// 修复前把 `if size == 0 { return e.putEmpty(...) }` 放在 `ensureCloudParents`
// **之前**：同一 dst（`/mock/acc1/newdir/x.txt`）下，64 字节文件 `mkdir=1` 成功，
// 0 字节文件 `mkdir=0` —— 云端子目录不存在时驱动回 CLOUD_NOT_FOUND（PolicyFail
// 终态），空文件在"新目录"里必然失败，而非空文件能成功。
//
// 变异：把父目录确保移回空文件改道之后 → Mkdir 调用数为 0 / 任务失败，本用例红。
func TestZeroByteEnsuresCloudParents(t *testing.T) {
	env := newEnv(t)
	src, _ := env.writeFile(t, "x.txt", 0)

	// 目标目录在 mock 侧尚不存在（entries 里没有 newdir）。
	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/newdir/x.txt"), 15e9)
	if got.State != model.TransferDone {
		t.Fatalf("0 字节文件传到新目录应成功：state=%s code=%s detail=%s",
			got.State, got.ErrorCode, got.ErrorDetail)
	}
	if n := env.m.CallCount("Mkdir"); n < 1 {
		t.Fatalf("0 字节上传必须先确保父目录（Mkdir 调用数=%d，期望 ≥1）", n)
	}
	// 非空文件在同一目录上仍应成功（两条路径口径一致）。
	src2, _ := env.writeFile(t, "y.txt", 64)
	got2 := env.submit(t, env.newTask(model.TransferUpload, src2, "/mock/acc1/newdir2/y.txt"), 15e9)
	if got2.State != model.TransferDone {
		t.Fatalf("非空文件对照应成功：state=%s code=%s", got2.State, got2.ErrorCode)
	}
}
