// SPDX-License-Identifier: AGPL-3.0-or-later
// mkdir_test.go —— 建目录任务与"上传前确保父目录"（P0 十六轮）。
//
// 背景：D:/Docs/经典阅读/*.txt 上传全部 CLOUD_NOT_FOUND，因为云端没有该目录，
// 而引擎把驱动的 NOT_FOUND 当终态失败。这组测试锁住两条不变式：
//  1. mkdir 任务幂等（目录已存在算成功，不算失败）；
//  2. 上传前逐级建父目录，首次仍 NOT_FOUND 时补建一次再重试。
package transport

import (
	"context"
	"io"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// dirAwareDriver 包装 mock 驱动：
//   - 记录每次 Mkdir 的完整路径（断言"逐级建立"的顺序与目标）；
//   - strict=true：父目录不存在时 Upload 返回 CLOUD_NOT_FOUND（模拟天翼云端）；
//   - notFound>0：接下来 N 次 Upload 强制返回 NOT_FOUND（模拟建目录后列表延迟）。
type dirAwareDriver struct {
	*mock.Driver

	mu      stdsync.Mutex
	mkdirs  []string
	uploads int
	strict  bool
	notFunc int
}

// Mkdir 记录并委派。
func (d *dirAwareDriver) Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error) {
	child := dir
	if child.RelPath == "" {
		child.RelPath = name
	} else {
		child.RelPath = child.RelPath + "/" + name
	}
	d.mu.Lock()
	d.mkdirs = append(d.mkdirs, child.RelPath)
	d.mu.Unlock()
	return d.Driver.Mkdir(ctx, dir, name)
}

// Upload 在委派前做父目录校验 / 强制失败。
func (d *dirAwareDriver) Upload(ctx context.Context, sess driver.UploadSession,
	r io.ReaderAt) (*model.CloudEntry, error) {

	d.mu.Lock()
	d.uploads++
	forced := d.notFunc > 0
	if forced {
		d.notFunc--
	}
	d.mu.Unlock()

	if forced {
		return nil, model.E(model.CodeCloudNotFound, "mock: 父目录尚未可见（强制）")
	}
	if d.strict {
		parent := sess.Path
		rel := strings.Trim(sess.Path.RelPath, "/")
		if i := strings.LastIndexByte(rel, '/'); i >= 0 {
			parent.RelPath = rel[:i]
		} else {
			parent.RelPath = ""
		}
		if _, err := d.Driver.Stat(ctx, parent); err != nil {
			return nil, model.E(model.CodeCloudNotFound, "mock: 父目录不存在: %s", parent.RelPath)
		}
	}
	return d.Driver.Upload(ctx, sess, r)
}

func (d *dirAwareDriver) mkdirLog() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string{}, d.mkdirs...)
}

func (d *dirAwareDriver) uploadCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.uploads
}

// newDirEnv 装配一个使用包装驱动的引擎环境。
func newDirEnv(t *testing.T, strict bool) (*testEnv, *dirAwareDriver) {
	t.Helper()
	m := mock.New(mock.Options{})
	if err := m.Init(context.Background(), model.AccountConfig{
		AccountID: "acc1", DriveID: "mock", Alias: "acc1",
	}); err != nil {
		t.Fatalf("初始化 mock 驱动失败: %v", err)
	}
	d := &dirAwareDriver{Driver: m, strict: strict}
	return newEnvWithDriver(t, m, d), d
}

// TestMkdirTaskCreatesDir 建目录任务：真在云端落目录，任务 done。
func TestMkdirTaskCreatesDir(t *testing.T) {
	env, d := newDirEnv(t, false)
	task := env.newTask(model.TransferMkdir, "", "/mock/acc1/Docs/经典阅读")
	got := env.submit(t, task, 10*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("mkdir 未成功：state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}
	if _, err := d.Driver.Stat(env.ctx, mustCloud(t, "/mock/acc1/Docs/经典阅读")); err != nil {
		t.Fatalf("云端目录未建立: %v", err)
	}
}

// TestMkdirTaskIdempotent 目录已存在算成功（云端各家报错文案不一，Stat 兜底）。
func TestMkdirTaskIdempotent(t *testing.T) {
	env, d := newDirEnv(t, false)
	p := "/mock/acc1/重复目录"
	if _, err := d.Driver.Mkdir(env.ctx, mustCloud(t, "/mock/acc1"), "重复目录"); err != nil {
		t.Fatalf("预置目录失败: %v", err)
	}
	got := env.submit(t, env.newTask(model.TransferMkdir, "", p), 10*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("已存在目录应幂等成功：state=%s code=%s", got.State, got.ErrorCode)
	}
}

// TestUploadCreatesMissingParentDirs 上传前逐级建父目录（strict：父不存在即 NOT_FOUND）。
func TestUploadCreatesMissingParentDirs(t *testing.T) {
	env, d := newDirEnv(t, true)
	src, _ := env.writeFile(t, "readme.txt", 32)

	task := env.newTask(model.TransferUpload, src, "/mock/acc1/a/b/readme.txt")
	got := env.submit(t, task, 20*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("上传未成功：state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}
	log := d.mkdirLog()
	want := []string{"a", "a/b"}
	if len(log) < 2 || log[0] != want[0] || log[1] != want[1] {
		t.Fatalf("父目录建立顺序错误：got=%v want 前两级 %v", log, want)
	}
	for _, rel := range want {
		if _, err := d.Driver.Stat(env.ctx, mustCloud(t, "/mock/acc1/"+rel)); err != nil {
			t.Fatalf("父目录 %s 未建立: %v", rel, err)
		}
	}
}

// TestUploadRetriesAfterParentCreated 首传仍 NOT_FOUND（列表延迟）→ 补建后重试成功。
func TestUploadRetriesAfterParentCreated(t *testing.T) {
	env, d := newDirEnv(t, false)
	d.notFunc = 1 // 第一次上传强制 NOT_FOUND
	src, _ := env.writeFile(t, "retry.txt", 16)

	got := env.submit(t, env.newTask(model.TransferUpload, src, "/mock/acc1/x/y/retry.txt"),
		20*time.Second)
	if got.State != model.TransferDone {
		t.Fatalf("重试后仍未成功：state=%s code=%s detail=%s", got.State, got.ErrorCode, got.ErrorDetail)
	}
	if n := d.uploadCount(); n < 2 {
		t.Fatalf("应发生 2 次上传尝试（首失败 + 重试），实际 %d", n)
	}
	if _, err := d.Driver.Stat(env.ctx, mustCloud(t, "/mock/acc1/x/y/retry.txt")); err != nil {
		t.Fatalf("重试后文件未落云端: %v", err)
	}
}

// mustCloud 解析虚拟路径（测试辅助，失败即 Fatal）。
func mustCloud(t *testing.T, s string) model.CloudPath {
	t.Helper()
	p, err := model.ParseCloudPath(s)
	if err != nil {
		t.Fatalf("解析路径失败 %s: %v", s, err)
	}
	return p
}
