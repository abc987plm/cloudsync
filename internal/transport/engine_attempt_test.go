// attempt 记账的单测（P1）：transfer_tasks.attempt 必须等于真实尝试次数。
//
// 线上反例（2026-12-07）：任务 681b0c55-… 已经历「首轮 + 父目录重试」，
// 落库却是 attempt=0，UI 无法判断是否发生过重试。
package transport

import (
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// TestAttemptRecordedOnTerminalFailure 终态失败也要记次数（CodePermDenied → PolicyFail）。
func TestAttemptRecordedOnTerminalFailure(t *testing.T) {
	env := newEnv(t, func(o *mock.Options) {
		o.Faults = []mock.Fault{{Method: "Upload", Code: model.CodePermDenied}}
	})
	src, _ := env.writeFile(t, "denied.bin", 8)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/denied.bin")
	got := env.submit(t, up, 30*time.Second)
	if got.State != model.TransferFailed {
		t.Fatalf("注入永久失败后应落 failed：state=%s code=%s", got.State, got.ErrorCode)
	}
	if got.ErrorCode != string(model.CodePermDenied) {
		t.Errorf("错误码 = %s，期望 PERM_DENIED", got.ErrorCode)
	}
	if got.Attempt != 1 {
		t.Fatalf("失败落库的 attempt = %d，期望 1（真实尝试了 1 次）", got.Attempt)
	}
}

// TestAttemptRecordedAfterRetry 退避重试后成功：attempt 必须是 2，而不是 0/1。
//
// 这条同时锁住「重试确实发生了」（NET_TIMEOUT → PolicyBackoff）与「次数被记账」。
func TestAttemptRecordedAfterRetry(t *testing.T) {
	env := newEnv(t, func(o *mock.Options) {
		o.Faults = []mock.Fault{{
			Method: "Upload", OnCall: 1, // 首次上传网络抖动，第二次成功
			Code: model.CodeNetTimeout,
		}}
	})
	src, _ := env.writeFile(t, "flaky.bin", 8)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/flaky.bin")
	got := env.submit(t, up, 30*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("一次网络抖动后应重试成功：state=%s code=%s detail=%s",
			got.State, got.ErrorCode, got.ErrorDetail)
	}
	if got.Attempt != 2 {
		t.Fatalf("成功任务落库的 attempt = %d，期望 2（第 2 次才成功）", got.Attempt)
	}
	if n := env.m.CallCount("Upload"); n != 2 {
		t.Errorf("Upload 调用数 = %d，期望 2", n)
	}
}
