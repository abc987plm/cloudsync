// placeholder_upload_test.go —— 上传链路的占位护栏（第三十三轮数据丢失事故）。
//
// 状态机的离线判定是第一道防线，这里是第二道：即使某条路径漏判了占位，
// 上传执行层也必须拒绝把"内容不在本地"的文件当内容上传（否则就是静默的
// 云端覆盖，且 size 校验永远拦不住——占位的逻辑大小与云端完全一致）。
package transport

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

func TestRunUploadRejectsPlaceholderSource(t *testing.T) {
	e := &Engine{opts: Options{
		IsPlaceholder: func(string) bool { return true },
	}}
	task := &model.TransferTask{
		ID:      "t-placeholder",
		Kind:    model.TransferUpload,
		SrcPath: `D:\home\test3\投标书.docx`,
		// 故意给非法云端路径（只 1 段）：护栏是函数第一道判断。若它失效，
		// runUpload 会继续走到 ParseCloudPath 并返回 PARAM_INVALID——让变异
		// 表现为断言失败，而不是在未装配驱动时 panic（panic 会掩盖"拦没拦"）。
		DstPath: "/x",
	}

	err := e.runUpload(context.Background(), task)
	if err == nil {
		t.Fatal("占位文件上传未被拒绝（期望 SYS_INVALID_STATE）——" +
			"这会让全零内容覆盖云端原件")
	}
	if got := model.CodeOf(err); got != model.CodeSysInvalidState {
		t.Fatalf("错误码 = %s，期望 %s", got, model.CodeSysInvalidState)
	}
	if msg := err.Error(); !containsAll(msg, "占位", "拒绝上传") {
		t.Fatalf("错误消息未说明原因: %s", msg)
	}
}

// TestPlaceholderGuardDefaultsToPlatformProbe 断言未注入时走平台探测且不 panic。
func TestPlaceholderGuardDefaultsToPlatformProbe(t *testing.T) {
	e := &Engine{opts: Options{}}
	// 不存在的路径：探测失败按"非占位"处理（不得因为探测失败就拒绝上传）。
	if e.isPlaceholder(`D:\definitely\not\exists\file.bin`) {
		t.Fatal("不存在的路径被判成占位，会让正常上传被误拦")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
