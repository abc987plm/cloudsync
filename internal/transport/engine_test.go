// 传输引擎的单测（T-08 验收）：mock 驱动 + 临时 SQLite。
//
// 覆盖 M1 DoD 的核心链路与三类边界：
//  1. 上传→下载→sha256 一致（9MB，走分片路径）；
//  2. 0 字节文件（PlanChunks 的 single_shot 边界）；
//  3. 中文+空格+井号文件名（路径编码链在真实分片路径上的验证）；
//  4. 断点续传：分片中途失败 → 重试只重传失败的那一片；
//  5. 下载续传：.part 已有前半段 → 只走 DownloadRange 补后半段；
//  6. 错误策略表：每个错误码恰好落到唯一策略；
//  7. 运行中取消 → 落 canceled（不是 failed，不是幽灵 running）。

package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// fixedDrivers 把单个驱动实例固定给所有账号（测试用）。
type fixedDrivers struct{ d driver.Driver }

// Driver 实现 DriverProvider。
func (p fixedDrivers) Driver(ctx context.Context, accountID string) (driver.Driver, error) {
	return p.d, nil
}

// testEnv 是一个完整的引擎测试环境。
type testEnv struct {
	e   *Engine
	db  *sqlite.DB
	m   *mock.Driver
	dir string
	ctx context.Context
}

// newEnv 装配引擎：临时库 + mock 驱动（默认能力：1–8MB 分片、支持 Range）。
func newEnv(t *testing.T, opts ...func(*mock.Options)) *testEnv {
	t.Helper()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var mo mock.Options
	for _, fn := range opts {
		fn(&mo)
	}
	m := mock.New(mo)
	cfg := model.AccountConfig{AccountID: "acc1", DriveID: "mock", Alias: "acc1"}
	if err := m.Init(ctx, cfg); err != nil {
		t.Fatalf("初始化 mock 驱动失败: %v", err)
	}

	// transfer_tasks.account_id 有外键：先落驱动镜像与账号行。
	if err := db.UpsertDrive(ctx, "mock", "Mock 驱动", "1.0.0", mock.DefaultCapability()); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{ID: "acc1", DriveID: "mock", Alias: "acc1"}); err != nil {
		t.Fatalf("创建账号行失败: %v", err)
	}

	e, err := New(Options{
		Store:   db,
		Drivers: fixedDrivers{d: m},
		Now:     time.Now,
	})
	if err != nil {
		t.Fatalf("构造引擎失败: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop(ctx) })
	if err := e.Start(ctx); err != nil {
		t.Fatalf("启动引擎失败: %v", err)
	}

	return &testEnv{e: e, db: db, m: m, dir: t.TempDir(), ctx: ctx}
}

// newEnvWithDriver 用指定驱动实例装配引擎（mkdir 测试注入包装驱动用）。
// 驱动必须以 "mock" 驱动 + "acc1" 账号初始化，与 newEnv 的约定一致。
func newEnvWithDriver(t *testing.T, m *mock.Driver, drv driver.Driver) *testEnv {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.UpsertDrive(ctx, "mock", "Mock 驱动", "1.0.0", mock.DefaultCapability()); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	if err := db.Accounts().Create(ctx, &model.Account{ID: "acc1", DriveID: "mock", Alias: "acc1"}); err != nil {
		t.Fatalf("创建账号行失败: %v", err)
	}
	e, err := New(Options{Store: db, Drivers: fixedDrivers{d: drv}, Now: time.Now})
	if err != nil {
		t.Fatalf("构造引擎失败: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop(ctx) })
	if err := e.Start(ctx); err != nil {
		t.Fatalf("启动引擎失败: %v", err)
	}
	return &testEnv{e: e, db: db, m: m, dir: t.TempDir(), ctx: ctx}
}

// writeFile 在临时目录写一个指定字节数的随机文件，返回路径与 sha256。
func (env *testEnv) writeFile(t *testing.T, name string, size int64) (string, string) {
	t.Helper()
	path := filepath.Join(env.dir, name)
	var src io.Reader
	if size > 0 {
		src = io.LimitReader(rand.Reader, size)
	} else {
		src = bytes.NewReader(nil)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建源文件失败: %v", err)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), src); err != nil {
		t.Fatalf("写入源文件失败: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("关闭源文件失败: %v", err)
	}
	return path, hexHash(h)
}

// hexHash 取 sha256 的十六进制。
func hexHash(h interface{ Sum([]byte) []byte }) string {
	return string(encodeHex(h.Sum(nil)))
}

// encodeHex 十六进制编码（避免引入测试专用依赖）。
func encodeHex(b []byte) []byte {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0xf]
	}
	return out
}

// fileHash 计算本地文件 sha256。
func fileHash(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("打开文件失败 %s: %v", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("读取文件失败 %s: %v", path, err)
	}
	return string(encodeHex(h.Sum(nil)))
}

// newTask 构造一个满足 NOT NULL 约束（drive_id/priority/file_key）的任务骨架。
func (env *testEnv) newTask(kind model.TransferKind, src, dst string) *model.TransferTask {
	return &model.TransferTask{
		Kind: kind, AccountID: "acc1", DriveID: "mock",
		Priority: model.PriorityUser, FileKey: dst,
		SrcPath: src, DstPath: dst,
	}
}

// submit 提交并等待终态，返回终态任务。
func (env *testEnv) submit(t *testing.T, task *model.TransferTask, timeout time.Duration) *model.TransferTask {
	t.Helper()
	if err := env.e.Submit(env.ctx, task); err != nil {
		t.Fatalf("提交任务失败: %v", err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		got, err := env.db.Transfers().Get(env.ctx, task.ID)
		if err == nil {
			switch got.State {
			case model.TransferDone, model.TransferFailed, model.TransferCanceled:
				return got
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 %s 在 %v 内未到终态", task.ID, timeout)
	return nil
}

// TestRoundTripMultipart 覆盖 M1 DoD：上传 9MB（2 分片）→ 下载 → 哈希一致。
func TestRoundTripMultipart(t *testing.T) {
	env := newEnv(t)
	src, want := env.writeFile(t, "payload.bin", 9<<20)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/dir/payload.bin")
	if got := env.submit(t, up, 30*time.Second); got.State != model.TransferDone {
		t.Fatalf("上传未成功：state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}

	dst := filepath.Join(env.dir, "downloaded.bin")
	down := env.newTask(model.TransferDownload, "/mock/acc1/dir/payload.bin", dst)
	if got := env.submit(t, down, 30*time.Second); got.State != model.TransferDone {
		t.Fatalf("下载未成功：state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}

	if h := fileHash(t, dst); h != want {
		t.Fatalf("哈希不一致：上传前 %s，下载后 %s", want, h)
	}
	// 下载必须走 .part 原子落盘：成功后临时文件不应残留。
	if _, err := os.Stat(dst + partSuffix); !os.IsNotExist(err) {
		t.Fatalf(".part 临时文件在完成后仍存在（err=%v）", err)
	}
}

// TestUploadZeroByte 0 字节文件：single_shot 边界（chunkSize=0、1 片）。
func TestUploadZeroByte(t *testing.T) {
	env := newEnv(t)
	src, _ := env.writeFile(t, "empty.txt", 0)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/empty.txt")
	if got := env.submit(t, up, 15*time.Second); got.State != model.TransferDone {
		t.Fatalf("0 字节上传失败：state=%s code=%s", got.State, got.ErrorCode)
	}

	dst := filepath.Join(env.dir, "empty-dl.txt")
	down := env.newTask(model.TransferDownload, "/mock/acc1/empty.txt", dst)
	if got := env.submit(t, down, 15*time.Second); got.State != model.TransferDone {
		t.Fatalf("0 字节下载失败：state=%s code=%s", got.State, got.ErrorCode)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Size() != 0 {
		t.Fatalf("0 字节下载结果异常：err=%v size=%d", err, fi.Size())
	}
}

// TestUploadChineseName 中文+空格+井号文件名（路径链在真实分片路径上的验证）。
func TestUploadChineseName(t *testing.T) {
	env := newEnv(t)
	const name = "报告 #最终版 v2.txt"
	src, want := env.writeFile(t, name, 5<<20) // 5MB > 4MB 单发上限 → 分片

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/资料/"+name)
	if got := env.submit(t, up, 30*time.Second); got.State != model.TransferDone {
		t.Fatalf("中文名上传失败：state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}

	dst := filepath.Join(env.dir, "中文回传.txt")
	down := env.newTask(model.TransferDownload, "/mock/acc1/资料/"+name, dst)
	if got := env.submit(t, down, 30*time.Second); got.State != model.TransferDone {
		t.Fatalf("中文名下载失败：state=%s code=%s", got.State, got.ErrorCode)
	}
	if h := fileHash(t, dst); h != want {
		t.Fatalf("中文名文件哈希不一致")
	}
}

// TestUploadRetryOnlyFailedPart 断点续传（上传侧）：
// 2 分片方案 + 第 2 片失败 → 重试时第 1 片不得重传（PutPart 总调用数 = 3）。
func TestUploadRetryOnlyFailedPart(t *testing.T) {
	// 用 MaxChunks=2 把 9MB 压成 2 片，让"跳片"信号可被精确计数。
	caps := mock.DefaultCapability()
	caps.MaxChunks = 2
	env := newEnv(t, func(o *mock.Options) {
		o.Caps = caps
		o.Faults = []mock.Fault{{
			Method: "PutPart", OnCall: 2, // 第 2 次 PutPart 调用注入网络重置
			Code: model.CodeNetReset,
		}}
	})
	src, want := env.writeFile(t, "retry.bin", 9<<20)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/retry.bin")
	got := env.submit(t, up, 60*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("注入一次网络错误后任务应重试成功：state=%s code=%s detail=%s",
			got.State, got.ErrorCode, got.ErrorDetail)
	}
	// 片 1 成功 1 次 + 片 2 失败 1 次成功 1 次 = 3；若断点失效会 ≥4。
	if n := env.m.CallCount("PutPart"); n != 3 {
		t.Fatalf("PutPart 调用数 = %d，期望 3（断点未生效，重试重传了已成功分片）", n)
	}
	// 内容必须与源一致（不是重传拼接出的假成功）。
	var buf bytes.Buffer
	if err := env.m.Download(context.Background(),
		mustPath(t, "/mock/acc1/retry.bin"), &buf, driver.DownloadOptions{}); err != nil {
		t.Fatalf("从 mock 取回内容失败: %v", err)
	}
	if sum := sha256.Sum256(buf.Bytes()); string(encodeHex(sum[:])) != want {
		t.Fatalf("重试后的云端内容与源不一致（半文件防线失效）")
	}
}

// TestDownloadResumeFromPart 断点续传（下载侧）：
// .part 已有前 4MB 且与任务记录一致 → 只补后半段，不得整文件重下。
func TestDownloadResumeFromPart(t *testing.T) {
	env := newEnv(t)
	src, want := env.writeFile(t, "dl.bin", 8<<20)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/dl.bin")
	if got := env.submit(t, up, 30*time.Second); got.State != model.TransferDone {
		t.Fatalf("准备上传失败：%s", got.State)
	}

	// 预置半截 .part：真实的前 4MB。
	dst := filepath.Join(env.dir, "restored.bin")
	if err := os.WriteFile(dst+partSuffix, mustFirstBytes(t, src, 4<<20), 0o644); err != nil {
		t.Fatalf("预置 .part 失败: %v", err)
	}
	down := env.newTask(model.TransferDownload, "/mock/acc1/dl.bin", dst)
	down.UploadedBytes, down.Size = 4<<20, 8<<20
	got := env.submit(t, down, 30*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("续传下载失败：state=%s code=%s", got.State, got.ErrorCode)
	}
	if n := env.m.CallCount("Download"); n != 0 {
		t.Fatalf("续传时整文件 Download 被调用 %d 次（应只用 DownloadRange）", n)
	}
	if n := env.m.CallCount("DownloadRange"); n == 0 {
		t.Fatalf("续传未使用 DownloadRange")
	}
	if h := fileHash(t, dst); h != want {
		t.Fatalf("续传产物哈希不一致")
	}
}

// TestDecideTable 错误策略表：每个错误码恰好落到唯一策略。
func TestDecideTable(t *testing.T) {
	cases := []struct {
		code   model.Code
		policy Policy
	}{
		{model.CodeNetTimeout, PolicyBackoff},
		{model.CodeNetReset, PolicyBackoff},
		{model.CodeNetDNS, PolicyBackoff},
		{model.CodeLocalFileLocked, PolicyBackoff},
		{model.CodeLocalDiskFull, PolicyFail},
		{model.CodeNetTLS, PolicyFail},
		{model.CodeNetCanceled, PolicyFail},
		{model.CodeAuthExpired, PolicyAccountStop},
		{model.CodeAuthFailed, PolicyAccountStop},
		{model.CodeAuthCaptchaRequired, PolicyAccountStop},
		{model.CodeLimitRate429, PolicyAccountStop},
		{model.CodeLimitTempBlocked, PolicyAccountStop},
		{model.CodeCloudNotFound, PolicyFail},
		{model.CodeCloudConflict, PolicyFail},
		{model.CodeParamFileTooLarge, PolicyFail},
		{model.CodePermDenied, PolicyFail},
		{model.CodeSysBusy, PolicyBackoff},
		{model.CodeDriverPanic, PolicyRetry},
		{model.CodeDriverUnsupported, PolicyFail},
		// 2026-12-10：新增码必须各有唯一落点（上传会话不完整=可续传；
		// 版权限制/空文件不支持=终态）。
		{model.CodeCloudUploadIncomplete, PolicyBackoff},
		{model.CodePermCopyrightLimited, PolicyFail},
		{model.CodeParamEmptyFileUnsupported, PolicyFail},
	}
	for _, c := range cases {
		d := Decide(model.E(c.code, "测试"), 1)
		if d.Policy != c.policy {
			t.Errorf("%s → %s，期望 %s", c.code, d.Policy, c.policy)
		}
	}
	// 账号停用策略的具体落点。
	d := Decide(model.E(model.CodeAuthExpired, "x"), 1)
	if d.AccountStatus != model.AccountNeedReauth || d.Retry {
		t.Errorf("AUTH_EXPIRED 应停账号且不可续：status=%s retry=%v", d.AccountStatus, d.Retry)
	}
	d = Decide(model.E(model.CodeLimitRate429, "x"), 1)
	if d.AccountStatus != model.AccountRestricted || !d.Retry {
		t.Errorf("LIMIT_RATE_429 应停账号且可续：status=%s retry=%v", d.AccountStatus, d.Retry)
	}
	// 未知码：宁可早失败，不盲目重试。
	d = Decide(model.E(model.CodeSysInternal, "x"), 1)
	if d.Policy != PolicyFail {
		t.Errorf("未知错误码应终态失败，实际 %s", d.Policy)
	}
}

// TestCancelRunningTask 运行中取消：落 canceled（不是 failed，更不是幽灵 running）。
func TestCancelRunningTask(t *testing.T) {
	env := newEnv(t, func(o *mock.Options) {
		o.Faults = []mock.Fault{{Method: "PutPart", Sleep: 3 * time.Second}} // 每片睡 3s，制造取消窗口
	})
	src, _ := env.writeFile(t, "cancel.bin", 9<<20)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/cancel.bin")
	if err := env.e.Submit(env.ctx, up); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	// 等任务进入 running 再取消。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := env.db.Transfers().Get(env.ctx, up.ID)
		if err == nil && got.State == model.TransferRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := env.e.Cancel(env.ctx, up.ID); err != nil {
		t.Fatalf("取消失败: %v", err)
	}

	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got, err := env.db.Transfers().Get(env.ctx, up.ID)
		if err == nil && got.State == model.TransferCanceled {
			if got.ErrorCode != string(model.CodeNetCanceled) {
				t.Fatalf("取消落库的错误码 = %s，期望 NET_CANCELED", got.ErrorCode)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务未在取消后落 canceled 态（疑似幽灵 running 或误判 failed）")
}

// mustPath 解析虚拟路径（失败即 Fatal）。
func mustPath(t *testing.T, s string) model.CloudPath {
	t.Helper()
	p, err := model.ParseCloudPath(s)
	if err != nil {
		t.Fatalf("解析虚拟路径 %s 失败: %v", s, err)
	}
	return p
}

// mustFirstBytes 取文件前 n 字节。
func mustFirstBytes(t *testing.T, path string, n int64) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("打开文件失败: %v", err)
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF {
		t.Fatalf("读取文件失败: %v", err)
	}
	return buf[:read]
}

// TestDownloadOverSparsePlaceholder 覆盖已存在的稀疏占位（P0 十三轮验收）：
// 目标先被建成"逻辑大小=N、内容全 0"的稀疏文件，下载后必须是真实内容
// （首字节非 0 且哈希与源一致），不得残留 .part。
func TestDownloadOverSparsePlaceholder(t *testing.T) {
	env := newEnv(t)
	src, want := env.writeFile(t, "book.bin", 512<<10)

	up := env.newTask(model.TransferUpload, src, "/mock/acc1/经典阅读/book.bin")
	if got := env.submit(t, up, 30*time.Second); got.State != model.TransferDone {
		t.Fatalf("上传失败: %s %s", got.State, got.ErrorDetail)
	}

	// 模拟 L1 稀疏占位：同尺寸、内容全 0、mtime 设为云端 mtime。
	dst := filepath.Join(env.dir, "经典阅读", "book.bin")
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	ph, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	if err := ph.Truncate(512 << 10); err != nil {
		t.Fatal(err)
	}
	_ = ph.Close()
	old := time.Unix(1700000000, 0)
	_ = os.Chtimes(dst, old, old)

	down := env.newTask(model.TransferDownload, "/mock/acc1/经典阅读/book.bin", dst)
	if got := env.submit(t, down, 30*time.Second); got.State != model.TransferDone {
		t.Fatalf("覆盖占位下载失败: %s %s", got.State, got.ErrorDetail)
	}
	if h := fileHash(t, dst); h != want {
		t.Fatalf("占位覆盖后内容不一致: want %s got %s", want, h)
	}
	data, _ := os.ReadFile(dst)
	if len(data) == 0 || data[0] == 0 {
		t.Fatal("占位覆盖后首字节仍为 0（稀疏区未落数据）")
	}
	if _, serr := os.Stat(dst + partSuffix); !os.IsNotExist(serr) {
		t.Fatal("应无 .part 残留")
	}
}

// TestDownloadFailureCleansPart 下载失败（云端拒发链接等）不得残留 0 字节 .part
// （P0 十三轮：实测天翼"版权限制"曾在用户目录留下小王子.txt.part）。
func TestDownloadFailureCleansPart(t *testing.T) {
	env := newEnv(t)
	dst := filepath.Join(env.dir, "no-such.bin")
	down := env.newTask(model.TransferDownload, "/mock/acc1/no-such.bin", dst)
	got := env.submit(t, down, 20*time.Second)
	if got.State != model.TransferFailed {
		t.Fatalf("不存在的云端文件应失败: %s", got.State)
	}
	if _, err := os.Stat(dst + partSuffix); !os.IsNotExist(err) {
		t.Fatalf("失败后不得残留 .part（err=%v）", err)
	}
}
