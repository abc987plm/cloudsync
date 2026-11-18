// SPDX-License-Identifier: AGPL-3.0-or-later
// cfapi_test.go —— Provider 假实现调用序列断言（T-19 原生判据）+ Probe 理由映射。
// 假实现测试跨平台可跑；真机探测冒烟在 windows 构建的 TestProbeSmoke。
package cfapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestCreatorRegisterThenCreate 断言调用序列与参数：
// 首次 CreateFilePlaceholder → RegisterSyncRoot(root) → CreatePlaceholders(root, [rel,size])。
func TestCreatorRegisterThenCreate(t *testing.T) {
	fp := NewFakeProvider()
	c := NewCreator("{11111111-2222-3333-4444-555555555555}", fp)

	root := modelRoot(t, filepath.Join(t.TempDir(), "root"))
	rel := "a/b/c.bin"
	if err := c.CreateFilePlaceholder(root, rel, 12345, 1700000000000); err != nil {
		t.Fatalf("CreateFilePlaceholder: %v", err)
	}

	f := fp.(*fakeProvider)
	want := []string{"RegisterSyncRoot", "CreatePlaceholders"}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("调用序列错误: got=%v want=%v", f.calls, want)
	}
	if !strings.HasSuffix(filepath.ToSlash(f.root), "root") {
		t.Fatalf("注册根路径错误: %q", f.root)
	}
	if f.regOpts.Identity == "" {
		t.Fatal("SyncRootIdentity 不得为空")
	}
	if f.regOpts.ProviderID != "{11111111-2222-3333-4444-555555555555}" {
		t.Fatalf("ProviderID 未透传: %q", f.regOpts.ProviderID)
	}
	if len(f.entries) != 1 {
		t.Fatalf("占位条目数错误: %d", len(f.entries))
	}
	e := f.entries[0]
	if e.RelPath != rel || e.Size != 12345 || e.MtimeMs != 1700000000000 {
		t.Fatalf("占位参数错误: %+v", e)
	}
}

// TestCreatorIdempotentRegister 同一根重复创建不再重注册；目录创建不触发注册。
func TestCreatorIdempotentRegister(t *testing.T) {
	fp := NewFakeProvider()
	c := NewCreator("", fp)
	root := modelRoot(t, filepath.Join(t.TempDir(), "root"))

	if err := c.CreateDirPlaceholder(root, "d1/d2"); err != nil {
		t.Fatalf("CreateDirPlaceholder: %v", err)
	}
	f := fp.(*fakeProvider)
	if len(f.calls) != 0 {
		t.Fatalf("目录创建不应触发注册/占位: %v", f.calls)
	}

	if err := c.CreateFilePlaceholder(root, "f1.bin", 1, 0); err != nil {
		t.Fatalf("CreateFilePlaceholder: %v", err)
	}
	if err := c.CreateFilePlaceholder(root, "f2.bin", 2, 0); err != nil {
		t.Fatalf("CreateFilePlaceholder#2: %v", err)
	}
	if got := strings.Join(f.calls, ","); got != "RegisterSyncRoot,CreatePlaceholders,CreatePlaceholders" {
		t.Fatalf("幂等序列错误: %s", got)
	}
}

// TestCreatorRegisterErrorPropagates 注册失败透传且不产生占位调用。
func TestCreatorRegisterErrorPropagates(t *testing.T) {
	fp := NewFakeProvider()
	fp.(*fakeProvider).regErr = errors.New("ACCESS_DENIED")
	c := NewCreator("", fp)
	root := modelRoot(t, filepath.Join(t.TempDir(), "root"))

	err := c.CreateFilePlaceholder(root, "f.bin", 1, 0)
	if err == nil {
		t.Fatal("注册失败必须透传")
	}
	if strings.Join(fp.(*fakeProvider).calls, ",") != "RegisterSyncRoot" {
		t.Fatalf("注册失败后不得建占位: %v", fp.(*fakeProvider).calls)
	}
}

// TestReasonMapping 固定理由映射（决策树持久化的文案契约）。
func TestReasonMapping(t *testing.T) {
	if reasonFor(HRCloudFileAccessDenied) != ReasonAccessDenied {
		t.Fatal("ACCESSDENIED 理由映射错误")
	}
	if reasonFor(HRCloudFileNotSupported) != ReasonNotSupported {
		t.Fatal("NOT_SUPPORTED 理由映射错误")
	}
	if reasonFor(HRCloudFileProviderNotRunning) != ReasonProviderNotRun {
		t.Fatal("PROVIDER_NOT_RUNNING 理由映射错误")
	}
	if reasonFor(0x80079999) != ReasonOtherHRESULT {
		t.Fatal("未分类 HRESULT 应保守判定")
	}
}

// modelRoot 构造测试同步根（目录落盘，LocalPath 绝对路径）。
func modelRoot(t *testing.T, dir string) model.SyncRoot {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	return model.SyncRoot{ID: "root-test", LocalPath: dir}
}
