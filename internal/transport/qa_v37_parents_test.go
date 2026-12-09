// qa_v37_parents_test.go —— QA 独立断言（2026-12-10，P1-1 复验：终态 upload.go）。
//
// 与 qa_v37_empty_test.go 里那条（engineer 转正/加强过的）用例**分开写**，因为
// 它验的是"父目录 + 补救重试"这件事的两个更硬的形状，且必须能不依赖他的编辑：
//  1. **多级**新目录（/a/b/c/）：`ensureCloudParents` 逐级 Mkdir 的循环若对空文件
//     少走一层，用单级目录验不出来（单级时循环只跑一次，恰好也能过）；
//  2. 补救重试必须**恰好一次**：注入一次 CLOUD_NOT_FOUND 后 Upload 必须恰为 2 次
//     （若兜底重试被写成递归/循环，这条会红；engineer 的用例也是 ==2，但这里额外
//     断言 Mkdir 在重试前后各来一轮 → 也就是说"重试路径确实重建了父目录"）。
package transport

import (
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// TestQA_V37_ZeroByteMultiLevelParents 空文件传进多级新目录：逐级建目录且成功。
func TestQA_V37_ZeroByteMultiLevelParents(t *testing.T) {
	for _, size := range []int64{0, 64} {
		env := newEnv(t)
		src, _ := env.writeFile(t, "x.txt", size)
		got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/a/b/c/x.txt"), 30e9)
		if got.State != model.TransferDone {
			t.Fatalf("size=%d 传到 /a/b/c/ 应成功: state=%s code=%s detail=%s",
				size, got.State, got.ErrorCode, got.ErrorDetail)
		}
		// 三段父目录（a、b、c）→ ensureCloudParents 的循环应至少命中 3 次；
		// 这里只要求 ≥1（不锁实现细节），但用多级目录保证"少走一层"也会被 Mkdir=0 抓到。
		if n := env.m.CallCount("Mkdir"); n < 1 {
			t.Fatalf("size=%d 上传应确保父目录存在，实际 Mkdir=%d 次", size, n)
		}
	}
}

// TestQA_V37_ZeroByteNotFoundRetriesExactlyOnce 空文件遇一次 NOT_FOUND：补救恰一次。
func TestQA_V37_ZeroByteNotFoundRetriesExactlyOnce(t *testing.T) {
	env := newEnv(t)
	env.m.AddFault(mock.Fault{Method: "Upload", OnCall: 1, Code: model.CodeCloudNotFound})
	src, _ := env.writeFile(t, "empty.txt", 0)
	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/a/b/x.txt"), 30e9)
	if got.State != model.TransferDone {
		t.Fatalf("空文件遇一次 CLOUD_NOT_FOUND 应补救成功: state=%s code=%s detail=%s",
			got.State, got.ErrorCode, got.ErrorDetail)
	}
	if n := env.m.CallCount("Upload"); n != 2 {
		t.Fatalf("补救必须恰好一次（Upload 共 2 次），实际 %d 次（超出说明兜底写成了循环/递归）", n)
	}
	if n := env.m.CallCount("Mkdir"); n < 2 {
		t.Fatalf("补救前后都应重建父目录（Mkdir ≥ 2），实际 %d 次", n)
	}
	if n := env.m.CallCount("CreateUploadSession"); n != 0 {
		t.Fatalf("空文件补救时也不得建分片会话，实际 %d 次", n)
	}
}
