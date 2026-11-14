// 本文件覆盖 WebDAV 的传输面（T-05 验收项 3、6）。
//
// 重点是三件事：
//  1. 整文件 PUT 上下行必须字节级一致（含进度回调）；
//  2. Range 被忽略时必须**自己跳过前缀**并记降级，绝不能把错位数据返回给上层；
//  3. ctx 取消/超时必须立刻失败、且不泄漏 goroutine（传输层最常见的慢性泄漏）。

package webdav

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// TestUploadDownloadRoundTrip 覆盖整文件上传/下载与进度回调。
func TestUploadDownloadRoundTrip(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()

	content := bytes.Repeat([]byte("CloudSync-WebDAV-"), 4096) // ~70KB
	var sent int64
	calls := 0
	ent, err := d.Upload(ctx, driver.UploadSession{
		Path: pathOf("big.bin"),
		Size: int64(len(content)),
		Plan: singleShot(int64(len(content))),
		Progress: func(n int64) {
			calls++
			if n < sent {
				t.Fatalf("上传进度回退: %d → %d", sent, n)
			}
			sent = n
		},
	}, bytes.NewReader(content))
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	if sent != int64(len(content)) {
		t.Fatalf("进度回调最终值 = %d，期望 %d", sent, len(content))
	}
	if calls == 0 {
		t.Fatal("整文件 PUT 也必须上报中间进度（否则进度条永远 0→100 跳变）")
	}
	if ent.Size != int64(len(content)) {
		t.Fatalf("返回条目大小 = %d，期望 %d", ent.Size, len(content))
	}

	// 下载并逐字节比对（顺带验证 SHA-256，与 T-08 DoD 同口径）。
	var got bytes.Buffer
	var recv int64
	if err := d.Download(ctx, pathOf("big.bin"), &got, driver.DownloadOptions{
		ExpectedSize: int64(len(content)),
		Progress:     func(n int64) { recv = n },
	}); err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	if recv != int64(len(content)) {
		t.Fatalf("下载进度最终值 = %d，期望 %d", recv, len(content))
	}
	if sha256Hex(got.Bytes()) != sha256Hex(content) {
		t.Fatalf("下载内容 SHA-256 不匹配（收到 %d 字节）", got.Len())
	}
	if !bytes.Equal(f.readFile(t, "big.bin"), content) {
		t.Fatal("服务端落盘内容与上传内容不一致")
	}
}

// TestUploadRejectsMultipartPlan 保护"不支持分片就别假装分片"。
func TestUploadRejectsMultipartPlan(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	_, err := d.Upload(context.Background(), driver.UploadSession{
		Path: pathOf("x.bin"),
		Size: 100,
		Plan: model.ChunkPlan{ChunkSize: 10, ChunkCount: 10, LastSize: 10, Mode: model.PlanMultipart},
	}, bytes.NewReader(make([]byte, 100)))
	if codeOf(err) != model.CodeDriverUnsupported {
		t.Fatalf("多分片方案应返回 DRIVER_UNSUPPORTED，实际 %v", err)
	}
	// size 未知（-1）必须明确拒绝，而不是上传个空文件。
	_, err = d.Upload(context.Background(), driver.UploadSession{
		Path: pathOf("y.bin"), Size: -1, Plan: singleShot(0),
	}, bytes.NewReader(nil))
	if codeOf(err) != model.CodeParamInvalid {
		t.Fatalf("size=-1 应返回 PARAM_INVALID，实际 %v", err)
	}
}

// TestEmptyFileUpload 保护 0 字节文件的边界（Content-Length 必须为 0）。
func TestEmptyFileUpload(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()
	uploadBytes(t, d, pathOf("empty.txt"), nil)
	if !f.exists("empty.txt") {
		t.Fatal("空文件未创建")
	}
	st, err := d.Stat(ctx, pathOf("empty.txt"))
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if st.Size != 0 || !st.SizeKnown {
		t.Fatalf("空文件大小应为 0 且已知，实际 size=%d known=%v", st.Size, st.SizeKnown)
	}
	if got := downloadBytes(t, d, pathOf("empty.txt")); len(got) != 0 {
		t.Fatalf("空文件下载得到 %d 字节", len(got))
	}
}

// TestDownloadRangeSupported 覆盖 Range 支持时的区间下载。
func TestDownloadRangeSupported(t *testing.T) {
	f := newFixture(t)
	content := []byte("0123456789abcdefghij")
	f.seedFile(t, "r.bin", content)
	d := newDriverFor(t, f)
	ctx := context.Background()

	// 驱动级 DownloadRange
	buf := make([]byte, 5)
	n, err := d.DownloadRange(ctx, pathOf("r.bin"), 7, 5, buf)
	if err != nil {
		t.Fatalf("DownloadRange 失败: %v", err)
	}
	if n != 5 || string(buf) != "789ab" {
		t.Fatalf("区间内容 = %q (n=%d)，期望 \"789ab\"", buf[:n], n)
	}

	// Download 带 Range
	var out bytes.Buffer
	if err := d.Download(ctx, pathOf("r.bin"), &out, driver.DownloadOptions{
		Range: &model.ByteRange{Start: 10, Length: 5},
	}); err != nil {
		t.Fatalf("带 Range 的 Download 失败: %v", err)
	}
	if out.String() != "abcde" {
		t.Fatalf("区间下载 = %q，期望 \"abcde\"", out.String())
	}
	if d.Capability().SupportsRange != true {
		t.Fatal("支持 Range 的服务端不该被降级")
	}

	// 参数防护
	if _, err := d.DownloadRange(ctx, pathOf("r.bin"), -1, 5, buf); codeOf(err) != model.CodeParamOutOfRange {
		t.Fatalf("负 offset 应 PARAM_OUT_OF_RANGE，实际 %v", err)
	}
	if _, err := d.DownloadRange(ctx, pathOf("r.bin"), 0, 9, make([]byte, 5)); codeOf(err) != model.CodeParamOutOfRange {
		t.Fatalf("缓冲不足应 PARAM_OUT_OF_RANGE，实际 %v", err)
	}
	if err := d.Download(ctx, pathOf("r.bin"), io.Discard, driver.DownloadOptions{
		Range: &model.ByteRange{Start: 0, Length: 0},
	}); codeOf(err) != model.CodeParamOutOfRange {
		t.Fatalf("非法区间应 PARAM_OUT_OF_RANGE，实际 %v", err)
	}
}

// TestDownloadRangeIgnoredDegrades 覆盖验收项 3 的运行期面：
// 服务器忽略 Range 时，驱动必须自己跳过前缀并记降级，返回的字节必须是对的。
func TestDownloadRangeIgnoredDegrades(t *testing.T) {
	f := newFixture(t, withNoRange())
	content := []byte("0123456789abcdefghij")
	f.seedFile(t, "r.bin", content)
	d := newDriverFor(t, f)
	ctx := context.Background()

	// ① DownloadRange：服务器回 200 全量，驱动自己跳 7 字节再取 5 字节。
	buf := make([]byte, 5)
	n, err := d.DownloadRange(ctx, pathOf("r.bin"), 7, 5, buf)
	if err != nil {
		t.Fatalf("Range 被忽略时 DownloadRange 仍须成功: %v", err)
	}
	if n != 5 || string(buf) != "789ab" {
		t.Fatalf("区间内容 = %q (n=%d)，期望 \"789ab\"", buf[:n], n)
	}
	if !hasAspect(d.Degradations(), AspectRange) {
		t.Fatalf("应记录 range 降级，实际 %+v", d.Degradations())
	}
	if d.Capability().SupportsRange {
		t.Fatal("实测到忽略 Range 后 SupportsRange 必须为 false")
	}
	if d.Capability().MaxConcurrentDownload != 1 {
		t.Fatalf("无 Range 时并发下载必须为 1，实际 %d", d.Capability().MaxConcurrentDownload)
	}

	// ② Download 带 Range：同上，且结果必须精确到区间。
	var out bytes.Buffer
	if err := d.Download(ctx, pathOf("r.bin"), &out, driver.DownloadOptions{
		Range: &model.ByteRange{Start: 10, Length: 5},
	}); err != nil {
		t.Fatalf("Range 被忽略时 Download 仍须成功: %v", err)
	}
	if out.String() != "abcde" {
		t.Fatalf("区间下载 = %q，期望 \"abcde\"", out.String())
	}

	// ③ 整体下载不受影响。
	if got := downloadBytes(t, d, pathOf("r.bin")); !bytes.Equal(got, content) {
		t.Fatalf("整体下载内容不符: %q", got)
	}
}

// TestDownloadExpectedSizeMismatch 保护"字节数不符必须报错而不是静默截断"。
func TestDownloadExpectedSizeMismatch(t *testing.T) {
	f := newFixture(t)
	f.seedFile(t, "s.bin", []byte("12345"))
	d := newDriverFor(t, f)
	err := d.Download(context.Background(), pathOf("s.bin"), io.Discard, driver.DownloadOptions{
		ExpectedSize: 99,
	})
	if codeOf(err) != model.CodeNetReset {
		t.Fatalf("字节数不符应返回可重试的 NET_RESET，实际 %v", err)
	}
}

// TestDownloadContextCancel 覆盖验收项 6：ctx 取消 → NET_CANCELED（不可重试）。
func TestDownloadContextCancel(t *testing.T) {
	f := newFixture(t, withSlowGET(300*time.Millisecond))
	f.seedFile(t, "slow.bin", bytes.Repeat([]byte("x"), 1024))
	d := newDriverFor(t, f)

	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	err := d.Download(ctx, pathOf("slow.bin"), io.Discard, driver.DownloadOptions{})
	cancel()
	if err == nil {
		t.Fatal("取消后必须返回错误")
	}
	ae, ok := model.AsAppError(err)
	if !ok {
		t.Fatalf("错误不是 AppError: %T %v", err, err)
	}
	if ae.Code != model.CodeNetCanceled {
		t.Fatalf("取消的错误码 = %s，期望 NET_CANCELED", ae.Code)
	}
	if ae.Retryable {
		t.Fatal("取消必须不可重试（否则用户点了取消，任务会被立刻重排）")
	}

	// 关掉服务端，等 goroutine 回落（断言 ≤2 的容差，不用 goleak 依赖）。
	f.Server.Close()
	if after := waitGoroutinesSettle(before, 2, 3*time.Second); after > before+2 {
		t.Fatalf("疑似 goroutine 泄漏：前 %d 后 %d", before, after)
	}
}

// TestDownloadTimeout 覆盖验收项 6：超时 → NET_TIMEOUT（可重试）。
func TestDownloadTimeout(t *testing.T) {
	f := newFixture(t, withSlowGET(300*time.Millisecond))
	f.seedFile(t, "slow.bin", []byte("payload"))
	d := newDriverFor(t, f)

	before := runtime.NumGoroutine()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err := d.Download(ctx, pathOf("slow.bin"), io.Discard, driver.DownloadOptions{})
	if codeOf(err) != model.CodeNetTimeout {
		t.Fatalf("超时的错误码 = %s，期望 NET_TIMEOUT（err=%v）", codeOf(err), err)
	}
	ae, _ := model.AsAppError(err)
	if !ae.Retryable {
		t.Fatal("超时必须可重试")
	}
	f.Server.Close()
	if after := waitGoroutinesSettle(before, 2, 3*time.Second); after > before+2 {
		t.Fatalf("疑似 goroutine 泄漏：前 %d 后 %d", before, after)
	}
}

// TestDownloadNotFound 保护 404 → CLOUD_NOT_FOUND（而不是空文件成功）。
func TestDownloadNotFound(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	var out bytes.Buffer
	err := d.Download(context.Background(), pathOf("nope.bin"), &out, driver.DownloadOptions{})
	if codeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("下载不存在文件应 CLOUD_NOT_FOUND，实际 %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("失败时不应写出任何字节，实际 %d", out.Len())
	}
	if err := d.Download(context.Background(), pathOf("x"), nil, driver.DownloadOptions{}); codeOf(err) != model.CodeParamInvalid {
		t.Fatalf("nil Writer 应 PARAM_INVALID，实际 %v", err)
	}
}

// TestUploadSessionIsPlaceholder 保护"无会话上传"的状态机契约。
func TestUploadSessionIsPlaceholder(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()

	data, err := d.CreateUploadSession(ctx, pathOf("s.bin"), 1024, singleShot(1024))
	if err != nil {
		t.Fatalf("CreateUploadSession 失败: %v", err)
	}
	if data.UploadID != uploadSessionID {
		t.Fatalf("会话 ID = %q，期望 %q", data.UploadID, uploadSessionID)
	}
	if data.Size != 1024 || data.CloudPath != "s.bin" {
		t.Fatalf("会话数据不对: %+v", data)
	}
	// 无法续传：必须返回 (false, nil) 让上层走"重启任务"而不是"任务失败"。
	okResume, err := d.ResumeUploadSession(ctx, data, pathOf("s.bin"), 1024)
	if err != nil {
		t.Fatalf("ResumeUploadSession 不应报错: %v", err)
	}
	if okResume {
		t.Fatal("WebDAV 不支持上传续传，必须返回 false")
	}
	ent, err := d.CompleteUpload(ctx, data)
	if err != nil || ent == nil {
		t.Fatalf("CompleteUpload 必须返回非 nil 条目（避免上层解引用崩溃）: ent=%v err=%v", ent, err)
	}
	if ent.Size != 1024 {
		t.Fatalf("CompleteUpload 条目大小 = %d，期望 1024", ent.Size)
	}
	if err := d.AbortUpload(ctx, data); err != nil {
		t.Fatalf("AbortUpload 应幂等成功: %v", err)
	}
	if _, err := d.CompleteUpload(ctx, model.UploadSessionData{}); codeOf(err) != model.CodeParamInvalid {
		t.Fatalf("空会话应 PARAM_INVALID，实际 %v", err)
	}
}

// TestCopyFileStreamReplaysBody 保护"重试时能重放请求体"这条硬约束：
// 复制一个稍大的文件，内容必须完整（说明 GET→PUT 的流式通道没有丢字节）。
func TestCopyFileStreamReplaysBody(t *testing.T) {
	f := newFixture(t, withCOPY405())
	content := bytes.Repeat([]byte("0123456789"), 20000) // ~200KB
	f.seedFile(t, "src.bin", content)
	d := newDriverFor(t, f)

	if err := d.Copy(context.Background(), pathOf("src.bin"), pathOf("dst.bin")); err != nil {
		t.Fatalf("复制失败: %v", err)
	}
	got := f.readFile(t, "dst.bin")
	if !bytes.Equal(got, content) {
		t.Fatalf("复制后大小 %d，期望 %d", len(got), len(content))
	}
}

// TestCopyIntoSubdirectoryRejected 保护递归复制的自引用防护。
func TestCopyIntoSubdirectoryRejected(t *testing.T) {
	f := newFixture(t)
	f.seedFile(t, "d/a.txt", []byte("a"))
	d := newDriverFor(t, f)
	err := d.Copy(context.Background(), pathOf("d"), pathOf("d", "inner"))
	if codeOf(err) != model.CodeParamMoveIntoSelf {
		t.Fatalf("复制到自身子目录应 PARAM_MOVE_INTO_SELF，实际 %v", err)
	}
}

// TestCopyTreeCancelled 保护递归复制对 ctx 的响应（大目录必须可中断）。
func TestCopyTreeCancelled(t *testing.T) {
	f := newFixture(t, withCOPY405())
	f.seedFile(t, "big/a.bin", []byte("aaaa"))
	d := newDriverFor(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := d.Copy(ctx, pathOf("big"), pathOf("big2"))
	if err == nil {
		t.Fatal("已取消的 ctx 下复制应失败")
	}
	// 只断言"失败且不是成功"，具体码允许是 NET_CANCELED / NET_TIMEOUT。
	ae, ok := model.AsAppError(err)
	if !ok {
		t.Fatalf("错误不是 AppError: %T %v", err, err)
	}
	if ae.Code != model.CodeNetCanceled && ae.Code != model.CodeNetTimeout {
		t.Fatalf("错误码 = %s，期望 NET_CANCELED/NET_TIMEOUT", ae.Code)
	}
}

// TestDownloadEmptyPathRejected 保护空路径不会被拼成 base 根（否则会"下载整个目录"）。
func TestDownloadEmptyPathRejected(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	if err := d.Download(context.Background(), pathOf(), io.Discard, driver.DownloadOptions{}); err == nil {
		t.Fatal("下载账号根（目录）应失败")
	}
}
