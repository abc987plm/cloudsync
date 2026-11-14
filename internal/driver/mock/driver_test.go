package mock_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// 编译期断言：mock 必须实现 Driver（含 PutParter 可选接口）。
var (
	_ driver.Driver    = (*mock.Driver)(nil)
	_ driver.PutParter = (*mock.Driver)(nil)
)

// newDriver 构造一个带初始数据的假驱动。
func newDriver(t *testing.T) *mock.Driver {
	t.Helper()
	d := mock.New(mock.Options{
		InitialFiles: []mock.SeedFile{
			{Path: "docs/", Size: 0},
			{Path: "docs/a.txt", Content: []byte("hello")},
			{Path: "docs/b.txt", Content: []byte("world!!")},
			{Path: "top.txt", Content: []byte("0123456789")},
		},
		Quota: model.Quota{Total: 100 << 20, Used: 10 << 20},
	})
	if err := d.Init(context.Background(), model.AccountConfig{AccountID: "acc-1", DriveID: "mock"}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	return d
}

// rel 构造账号内路径。
func rel(p string) model.CloudPath {
	return model.CloudPath{Drive: "mock", Account: "acc-1", RelPath: p}
}

// TestMetaAndCapability 校验元信息与能力声明自洽（能通过 Validate）。
func TestMetaAndCapability(t *testing.T) {
	d := newDriver(t)
	m := d.Meta()
	if m.ID != mock.DriverID {
		t.Fatalf("Meta.ID = %q", m.ID)
	}
	if !m.Tier.IsValid() || !m.Category.IsValid() {
		t.Fatalf("元信息分级/分类非法: %+v", m)
	}
	caps := d.Capability()
	if err := caps.Validate(); err != nil {
		t.Fatalf("默认能力声明未通过 Validate: %v", err)
	}
	if caps.DriveID != mock.DriverID {
		t.Fatalf("caps.DriveID = %q", caps.DriveID)
	}
	// 能力自洽：容量 ≥ MaxFileSize（否则大文件永远传不完）。
	if caps.MaxChunks > 0 && caps.MaxChunkSize > 0 {
		if cap64 := int64(caps.MaxChunks) * caps.MaxChunkSize; cap64 < caps.MaxFileSize {
			t.Fatalf("分片容量 %d 小于 MaxFileSize %d", cap64, caps.MaxFileSize)
		}
	}
	// Capability 与 Probe 必须一致。
	if pc, err := d.Probe(context.Background(), ""); err != nil {
		t.Fatalf("Probe 失败: %v", err)
	} else if pc.DriveID != caps.DriveID {
		t.Fatalf("Probe 返回的能力与 Capability 不一致")
	}
}

// TestSpacesAndQuota 校验单空间驱动的降级行为与配额透传。
func TestSpacesAndQuota(t *testing.T) {
	d := newDriver(t)
	spaces, err := d.Spaces(context.Background())
	if err != nil {
		t.Fatalf("Spaces 失败: %v", err)
	}
	if len(spaces) != 1 || spaces[0].ID != "root" {
		t.Fatalf("单空间驱动应返回 1 个 root 空间，实际 %+v", spaces)
	}
	q, err := d.Quota(context.Background(), "")
	if err != nil {
		t.Fatalf("Quota 失败: %v", err)
	}
	if q.Total != 100<<20 || q.Used != 10<<20 {
		t.Fatalf("配额透传错误: %+v", q)
	}
	// 多空间驱动。
	multi := mock.New(mock.Options{Spaces: []model.SpaceSpec{
		{ID: "personal", Kind: model.SpacePersonal, DisplayName: "个人盘", PathSegment: "个人盘", QuotaScoped: true},
		{ID: "backup", Kind: model.SpaceShared, DisplayName: "备份盘", PathSegment: "备份盘", Readonly: true},
	}})
	got, err := multi.Spaces(context.Background())
	if err != nil {
		t.Fatalf("多空间 Spaces 失败: %v", err)
	}
	if len(got) != 2 || !multi.Capability().SupportsMultiSpace {
		t.Fatalf("多空间声明未生效: %+v", got)
	}
	if got[1].State != model.SpaceStateReadonly {
		t.Fatalf("只读空间状态 = %s", got[1].State)
	}
}

// TestListAndPagination 校验目录列举、排序（目录在前）与游标分页。
func TestListAndPagination(t *testing.T) {
	var seeds []mock.SeedFile
	seeds = append(seeds, mock.SeedFile{Path: "d/"})
	for i := 0; i < 30; i++ {
		seeds = append(seeds, mock.SeedFile{Path: "d/f" + string(rune('a'+i%26)) + string(rune('0'+i/26)) + ".txt"})
	}
	d := mock.New(mock.Options{InitialFiles: seeds})
	if err := d.Init(context.Background(), model.AccountConfig{AccountID: "acc-1"}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}

	page := model.Page{Limit: 10}
	seen := map[string]bool{}
	for i := 0; i < 10; i++ {
		res, err := d.List(context.Background(), rel("d"), page)
		if err != nil {
			t.Fatalf("List 失败: %v", err)
		}
		for _, e := range res.Entries {
			if seen[e.Name] {
				t.Fatalf("分页出现重复条目: %s", e.Name)
			}
			seen[e.Name] = true
		}
		if !res.HasMore {
			break
		}
		if res.NextCursor == "" {
			t.Fatal("HasMore=true 但 NextCursor 为空")
		}
		page.Cursor = res.NextCursor
	}
	if len(seen) != 30 {
		t.Fatalf("分页漏条目: 收到 %d 条，期望 30", len(seen))
	}

	// 根目录：目录必须排在文件前面。
	root, err := d.List(context.Background(), rel(""), model.Page{Limit: 100})
	if err != nil {
		t.Fatalf("List 根目录失败: %v", err)
	}
	if len(root.Entries) == 0 || !root.Entries[0].IsDir {
		t.Fatalf("目录应排在文件前: %+v", root.Entries)
	}
}

// TestStatMkdirMoveCopyDelete 覆盖元数据与结构变更操作。
func TestStatMkdirMoveCopyDelete(t *testing.T) {
	d := newDriver(t)
	ctx := context.Background()

	ent, err := d.Stat(ctx, rel("docs/a.txt"))
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if ent.Size != 5 || ent.IsDir {
		t.Fatalf("Stat 结果异常: %+v", ent)
	}
	if _, err := d.Stat(ctx, rel("docs/missing.txt")); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("不存在的条目应返回 CLOUD_NOT_FOUND，实际 %v", err)
	}

	if _, err := d.Mkdir(ctx, rel("docs"), "sub"); err != nil {
		t.Fatalf("Mkdir 失败: %v", err)
	}
	if _, err := d.Mkdir(ctx, rel("docs"), "sub"); model.CodeOf(err) != model.CodeCloudConflict {
		t.Fatalf("重复 Mkdir 应返回 CLOUD_CONFLICT，实际 %v", err)
	}
	// 非法名字必须在驱动侧就被挡下。
	if _, err := d.Mkdir(ctx, rel("docs"), "a:b"); model.CodeOf(err) != model.CodeParamIllegalName {
		t.Fatalf("非法目录名应返回 PARAM_ILLEGAL_NAME，实际 %v", err)
	}

	// 移动：子树一起搬。
	if err := d.Move(ctx, rel("docs/sub"), rel("moved")); err != nil {
		t.Fatalf("Move 失败: %v", err)
	}
	if _, err := d.Stat(ctx, rel("moved")); err != nil {
		t.Fatalf("移动后目标应存在: %v", err)
	}
	if _, err := d.Stat(ctx, rel("docs/sub")); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("移动后源应消失，实际 %v", err)
	}
	// 复制：源保留。
	if err := d.Copy(ctx, rel("docs/a.txt"), rel("docs/a-copy.txt")); err != nil {
		t.Fatalf("Copy 失败: %v", err)
	}
	if _, err := d.Stat(ctx, rel("docs/a-copy.txt")); err != nil {
		t.Fatalf("复制后目标应存在: %v", err)
	}
	if _, err := d.Stat(ctx, rel("docs/a.txt")); err != nil {
		t.Fatalf("复制后源应保留: %v", err)
	}
	// 复制到已存在目标：允许覆盖（copyMode=true）。
	if err := d.Copy(ctx, rel("docs/a.txt"), rel("docs/b.txt")); err != nil {
		t.Fatalf("覆盖式 Copy 应成功: %v", err)
	}
	// 移动冲突：目标已存在必须报错。
	if err := d.Move(ctx, rel("docs/a.txt"), rel("docs/b.txt")); model.CodeOf(err) != model.CodeCloudConflict {
		t.Fatalf("移动冲突应返回 CLOUD_CONFLICT，实际 %v", err)
	}

	// 删除到回收站：条目还在但 List 看不到。
	if err := d.Delete(ctx, rel("docs/a-copy.txt"), driver.DeleteOptions{Trash: true}); err != nil {
		t.Fatalf("Delete(回收站) 失败: %v", err)
	}
	if _, err := d.Stat(ctx, rel("docs/a-copy.txt")); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("回收站条目 Stat 应不可见，实际 %v", err)
	}
	// 硬删除 + 子树级联。
	if err := d.Delete(ctx, rel("docs"), driver.DeleteOptions{}); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	if _, err := d.Stat(ctx, rel("docs/a.txt")); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("硬删除应连带子树，实际 %v", err)
	}
}

// TestUploadDownloadRoundTrip 校验整文件上传/下载，含 Range 与进度回调。
func TestUploadDownloadRoundTrip(t *testing.T) {
	d := newDriver(t)
	ctx := context.Background()
	payload := []byte("cloudsync-drive-payload")
	src := bytes.NewReader(payload)

	sess := driver.UploadSession{
		Path: rel("up/payload.bin"), Size: int64(len(payload)),
		Plan: model.Plan{ChunkSize: int64(len(payload)), ChunkCount: 1, LastSize: int64(len(payload)), Mode: model.PlanSingleShot},
	}
	ent, err := d.Upload(ctx, sess, src)
	if err != nil {
		t.Fatalf("Upload 失败: %v", err)
	}
	if ent.Size != int64(len(payload)) {
		t.Fatalf("上传后大小 = %d", ent.Size)
	}

	var buf bytes.Buffer
	var lastProgress int64
	err = d.Download(ctx, rel("up/payload.bin"), &buf, driver.DownloadOptions{
		ExpectedSize: -1,
		Progress:     func(done int64) { lastProgress = done },
	})
	if err != nil {
		t.Fatalf("Download 失败: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("下载内容不一致: %q", buf.String())
	}
	if lastProgress != int64(len(payload)) {
		t.Fatalf("进度回调 = %d", lastProgress)
	}

	// Range 下载。
	var part bytes.Buffer
	br := model.ByteRange{Start: 0, Length: 5}
	if err := d.Download(ctx, rel("up/payload.bin"), &part, driver.DownloadOptions{Range: &br, ExpectedSize: -1}); err != nil {
		t.Fatalf("Range 下载失败: %v", err)
	}
	if part.String() != "cloud" {
		t.Fatalf("Range 结果 = %q", part.String())
	}
	// 越界 Range 必须报错。
	badRange := model.ByteRange{Start: 0, Length: 9999}
	if err := d.Download(ctx, rel("up/payload.bin"), io.Discard, driver.DownloadOptions{Range: &badRange, ExpectedSize: -1}); model.CodeOf(err) != model.CodeParamOutOfRange {
		t.Fatalf("越界 Range 应返回 PARAM_OUT_OF_RANGE，实际 %v", err)
	}
	// 下载目录必须报错。
	if err := d.Download(ctx, rel("docs"), io.Discard, driver.DownloadOptions{ExpectedSize: -1}); model.CodeOf(err) != model.CodeParamCloudNotDir {
		t.Fatalf("下载目录应返回 PARAM_CLOUD_NOT_DIR，实际 %v", err)
	}

	// DownloadRange。
	dst := make([]byte, 5)
	n, err := d.DownloadRange(ctx, rel("up/payload.bin"), 0, 5, dst)
	if err != nil || n != 5 || string(dst) != "cloud" {
		t.Fatalf("DownloadRange = %d %q %v", n, string(dst), err)
	}
	if _, err := d.DownloadRange(ctx, rel("up/payload.bin"), 0, 9999, dst); model.CodeOf(err) != model.CodeParamOutOfRange {
		t.Fatalf("越界 DownloadRange 应报错，实际 %v", err)
	}
}

// TestMultipartUploadSession 覆盖分片会话的完整生命周期与断点续传判定。
func TestMultipartUploadSession(t *testing.T) {
	d := newDriver(t)
	ctx := context.Background()
	const size = 10
	data, err := d.CreateUploadSession(ctx, rel("mp/big.bin"), size,
		model.Plan{ChunkSize: 4, ChunkCount: 3, LastSize: 2, Mode: model.PlanMultipart})
	if err != nil {
		t.Fatalf("CreateUploadSession 失败: %v", err)
	}
	if data.UploadID == "" || data.ChunkCount != 3 {
		t.Fatalf("会话数据异常: %+v", data)
	}
	// 续传判定：同尺寸同路径为 true。
	if ok, err := d.ResumeUploadSession(ctx, data, rel("mp/big.bin"), size); err != nil || !ok {
		t.Fatalf("ResumeUploadSession = %v %v，期望 true", ok, err)
	}
	if ok, _ := d.ResumeUploadSession(ctx, data, rel("mp/big.bin"), size+1); ok {
		t.Fatal("尺寸变化时应判定不可续传")
	}

	// 传两个分片后完成，最后一片缺省为空 → 内容长度按实际拼接。
	if _, err := d.PutPart(ctx, data, 0, 0, []byte("abcd")); err != nil {
		t.Fatalf("PutPart(0) 失败: %v", err)
	}
	if _, err := d.PutPart(ctx, data, 1, 4, []byte("efgh")); err != nil {
		t.Fatalf("PutPart(1) 失败: %v", err)
	}
	if _, err := d.PutPart(ctx, data, 2, 8, []byte("ij")); err != nil {
		t.Fatalf("PutPart(2) 失败: %v", err)
	}
	ent, err := d.CompleteUpload(ctx, data)
	if err != nil {
		t.Fatalf("CompleteUpload 失败: %v", err)
	}
	if ent.Size != size {
		t.Fatalf("合并后大小 = %d，期望 %d", ent.Size, size)
	}
	var buf bytes.Buffer
	if err := d.Download(ctx, rel("mp/big.bin"), &buf, driver.DownloadOptions{ExpectedSize: -1}); err != nil {
		t.Fatalf("下载合并结果失败: %v", err)
	}
	if buf.String() != "abcdefghij" {
		t.Fatalf("合并内容 = %q", buf.String())
	}
	// 会话已消费，重复完成必须报错。
	if _, err := d.CompleteUpload(ctx, data); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("重复 CompleteUpload 应返回 CLOUD_NOT_FOUND，实际 %v", err)
	}
	// Abort 后会话消失。
	d2, err := d.CreateUploadSession(ctx, rel("mp/other.bin"), 4, model.Plan{ChunkSize: 4, ChunkCount: 1, LastSize: 4})
	if err != nil {
		t.Fatalf("CreateUploadSession(2) 失败: %v", err)
	}
	if err := d.AbortUpload(ctx, d2); err != nil {
		t.Fatalf("AbortUpload 失败: %v", err)
	}
	if ok, _ := d.ResumeUploadSession(ctx, d2, rel("mp/other.bin"), 4); ok {
		t.Fatal("Abort 后不应可续传")
	}
}

// TestDeltaUnsupported 校验"不支持增量"的降级路径返回 ErrUnsupported。
func TestDeltaUnsupported(t *testing.T) {
	d := newDriver(t)
	_, err := d.Delta(context.Background(), model.DeltaCursor{}, model.DeltaBudget{})
	if !errors.Is(err, model.ErrUnsupported) {
		t.Fatalf("mock 的 Delta 应返回 ErrUnsupported，实际 %v", err)
	}
	if model.CodeOf(err) != model.CodeDriverUnsupported {
		t.Fatalf("错误码 = %s", model.CodeOf(err))
	}
}

// TestFaultInjection 对应 T-04 验收点④：故障注入必须精确命中"第 N 次调用"。
func TestFaultInjection(t *testing.T) {
	d := mock.New(mock.Options{
		InitialFiles: []mock.SeedFile{{Path: "a.txt", Content: []byte("x")}},
		Faults: []mock.Fault{
			{Method: "Stat", OnCall: 2, Code: model.CodeLimitRate429, RetryAfter: 3 * time.Second},
			{Method: "List", Panic: true},
			{Method: "Download", Sleep: 200 * time.Millisecond},
		},
	})
	if err := d.Init(context.Background(), model.AccountConfig{AccountID: "a"}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	ctx := context.Background()

	// 第 1 次 Stat 正常。
	if _, err := d.Stat(ctx, rel("a.txt")); err != nil {
		t.Fatalf("第 1 次 Stat 应成功: %v", err)
	}
	// 第 2 次 Stat 命中 429 + Retry-After。
	_, err := d.Stat(ctx, rel("a.txt"))
	if model.CodeOf(err) != model.CodeLimitRate429 {
		t.Fatalf("第 2 次 Stat 错误码 = %s", model.CodeOf(err))
	}
	var ae *model.AppError
	if !errors.As(err, &ae) {
		t.Fatalf("应为 *AppError: %T", err)
	}
	if ae.RetryAfter != 3*time.Second {
		t.Fatalf("RetryAfter = %s", ae.RetryAfter)
	}
	if !ae.Retryable {
		t.Fatal("429 应标记为可重试")
	}
	// 第 3 次恢复正常（OnCall 精确命中）。
	if _, err := d.Stat(ctx, rel("a.txt")); err != nil {
		t.Fatalf("第 3 次 Stat 应恢复: %v", err)
	}

	// List 每次 panic：由调用方（Guard/test）负责恢复。
	func() {
		defer func() {
			if rec := recover(); rec == nil {
				t.Fatal("List 应注入 panic")
			}
		}()
		_, _ = d.List(ctx, rel(""), model.Page{})
	}()
	// Download 注入延迟：超时 ctx 必须能中断，且返回 NET_TIMEOUT。
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = d.Download(short, rel("a.txt"), io.Discard, driver.DownloadOptions{ExpectedSize: -1})
	if err == nil {
		t.Fatal("超时应失败")
	}
	if model.CodeOf(err) != model.CodeNetTimeout {
		t.Fatalf("超时错误码 = %s", model.CodeOf(err))
	}
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Fatalf("ctx 取消未及时中断，耗时 %s", d)
	}
	// 计数接口。
	if got := d.CallCount("Stat"); got != 3 {
		t.Fatalf("Stat 调用计数 = %d，期望 3", got)
	}
}

// TestFaultInjectionRetryThenSucceed 校验"第 N 次失败后恢复"可驱动重试逻辑单测。
func TestFaultInjectionRetryThenSucceed(t *testing.T) {
	d := mock.New(mock.Options{InitialFiles: []mock.SeedFile{{Path: "a.txt", Content: []byte("hi")}}})
	if err := d.Init(context.Background(), model.AccountConfig{AccountID: "a"}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	d.AddFault(mock.Fault{Method: "Stat", OnCall: 1, Code: model.CodeNetTimeout})
	ctx := context.Background()
	if _, err := d.Stat(ctx, rel("a.txt")); model.CodeOf(err) != model.CodeNetTimeout {
		t.Fatalf("第 1 次应超时，实际 %v", err)
	}
	if _, err := d.Stat(ctx, rel("a.txt")); err != nil {
		t.Fatalf("第 2 次应成功: %v", err)
	}
}

// TestSeedCount 校验批量播种与父目录自动补齐。
func TestSeedCount(t *testing.T) {
	d := mock.New(mock.Options{SeedCount: 50})
	if err := d.Init(context.Background(), model.AccountConfig{AccountID: "a"}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	res, err := d.List(context.Background(), rel("seed"), model.Page{Limit: 100})
	if err != nil {
		t.Fatalf("List(seed) 失败: %v", err)
	}
	if len(res.Entries) != 50 {
		t.Fatalf("播种条目数 = %d，期望 50", len(res.Entries))
	}
	if res.Entries[0].Name != "file00000.txt" {
		t.Fatalf("播种命名异常: %s", res.Entries[0].Name)
	}
}

// TestAuthFlow 校验假驱动的认证流程返回可用会话。
func TestAuthFlow(t *testing.T) {
	d := mock.New(mock.Options{})
	sess, err := d.AuthFlow(context.Background(), driver.AuthRequest{Kind: model.AuthKindBasicAuth})
	if err != nil {
		t.Fatalf("AuthFlow 失败: %v", err)
	}
	if sess.Status == "" {
		t.Fatalf("AuthSession 状态为空: %+v", sess)
	}
	res, err := d.AuthProbe(context.Background())
	if err != nil {
		t.Fatalf("AuthProbe 失败: %v", err)
	}
	if res.Verdict != model.ProbeOK {
		t.Fatalf("AuthProbe verdict = %s", res.Verdict)
	}
}

// TestInitRejectsEmptyAccount 校验 Init 的参数校验。
func TestInitRejectsEmptyAccount(t *testing.T) {
	d := mock.New(mock.Options{})
	err := d.Init(context.Background(), model.AccountConfig{})
	if model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("空 accountId 应返回 PARAM_INVALID，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "accountId") {
		t.Fatalf("错误信息应指出缺失字段: %v", err)
	}
}
