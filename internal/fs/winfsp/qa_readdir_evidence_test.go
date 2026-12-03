// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_readdir_evidence_test.go —— Readdir 空集合取证（第二十四轮：由结构代理改为真实执行）。
//
// 历史：本文件原先只能做"结构层取证"，因为 `provider.go` / `handlers.go` 被
// `//go:build windows && cgo` 挡住，而本机 CGO_ENABLED=0 且无 gcc，**编译不了**。
// 当时剩下的唯一手段是读源码断言"两个调用点确实经过 NormalizeAttrs"。
//
// 第二十四轮放开了 cgo 门（cgofuse v1.5.0 自带 `!cgo,windows` 变体，纯 Go 走
// WinFsp Launcher 服务加载 winfsp-x64.dll），这两个文件现在真的会被编译，于是：
//   - 原本的"结构代理"降级为**补充**断言（仍保留，防有人删掉归一化这一层）；
//   - 新增**真实执行**用例：用 mock 驱动构造 Provider，直接调 Readdir / Stat。
//
// 仍未验到的部分写在 TestM3_ReaddirResidualGap 里，不充数。
package winfsp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/fsapi"
)

// TestQA_M3_V4_NormalizeAttrsIsTheGuarantee 执行层取证：空入参返回非 nil 空切片，
// 且空切片 JSON 是 `[]`、nil 切片 JSON 是 `null`（这正是接口禁止 nil 的原因）。
func TestQA_M3_V4_NormalizeAttrsIsTheGuarantee(t *testing.T) {
	for _, in := range [][]fsapi.Attr{nil, {}} {
		out := fsapi.NormalizeAttrs(in)
		if out == nil {
			t.Fatalf("NormalizeAttrs(%v) 返回 nil——空目录会变成读失败/null", in)
		}
		b, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("序列化失败: %v", err)
		}
		if string(b) != "[]" {
			t.Fatalf("NormalizeAttrs(%v) JSON = %s，期望 []", in, b)
		}
	}
	// 非空时必须是**拷贝**：调用方（FUSE 回调）拿到别名会与 provider 的内部切片互相污染。
	src := []fsapi.Attr{{Name: "a"}, {Name: "b"}}
	cp := fsapi.NormalizeAttrs(src)
	cp[0].Name = "mutated"
	if src[0].Name != "a" {
		t.Fatal("NormalizeAttrs 返回了底层数组别名（调用方修改会污染源切片）")
	}
}

// newTestProvider 用 mock 驱动直接构造 Provider。
// 走结构体字面量而非 NewProvider，是为了绕开 Cache/Store 必填校验——
// 本文件只验 Readdir/Stat 这条不碰缓存与索引的路径。
func newTestProvider(t *testing.T, files []mock.SeedFile, readOnly bool) *Provider {
	t.Helper()
	return &Provider{opt: ProviderOptions{
		Driver:   mock.New(mock.Options{InitialFiles: files}),
		ReadOnly: readOnly,
	}}
}

// TestM3_ReaddirEmptyDirReturnsNonNilSlice 真实执行：空目录必须返回非 nil 空切片。
// 这是 FUSE 契约的硬要求——nil 会被 cgofuse 视为读失败，资源管理器直接报错而不是显示空文件夹。
func TestM3_ReaddirEmptyDirReturnsNonNilSlice(t *testing.T) {
	p := newTestProvider(t, nil, true)

	got, err := p.Readdir(context.Background(), "/")
	if err != nil {
		t.Fatalf("空目录 Readdir 返回错误: %v", err)
	}
	if got == nil {
		t.Fatal("空目录 Readdir 返回 nil——cgofuse 会当成读失败")
	}
	if len(got) != 0 {
		t.Fatalf("空目录 Readdir 返回了 %d 个条目，期望 0", len(got))
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if string(b) != "[]" {
		t.Fatalf("空目录 Readdir 序列化 = %s，期望 []", b)
	}
}

// TestM3_ReaddirMapsEntries 真实执行：驱动条目正确映射为 FUSE 属性（名字/目录位/尺寸/只读）。
func TestM3_ReaddirMapsEntries(t *testing.T) {
	p := newTestProvider(t, []mock.SeedFile{
		{Path: "sub/"},
		{Path: "a.txt", Size: 1234},
	}, true)

	got, err := p.Readdir(context.Background(), "/")
	if err != nil {
		t.Fatalf("Readdir 失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("条目数 = %d，期望 2（%+v）", len(got), got)
	}
	byName := map[string]fsapi.Attr{}
	for _, a := range got {
		byName[a.Name] = a
	}
	dir, ok := byName["sub"]
	if !ok {
		t.Fatalf("缺少目录条目 sub（实际 %v）", byName)
	}
	if !dir.IsDir {
		t.Errorf("sub 的 IsDir = false，期望 true")
	}
	file, ok := byName["a.txt"]
	if !ok {
		t.Fatalf("缺少文件条目 a.txt（实际 %v）", byName)
	}
	if file.IsDir {
		t.Errorf("a.txt 的 IsDir = true，期望 false")
	}
	if file.Size != 1234 {
		t.Errorf("a.txt 的 Size = %d，期望 1234", file.Size)
	}
	// 只读挂载必须把每个条目都标成只读，否则资源管理器允许用户发起写操作后再吃 EACCES。
	if !file.Readonly {
		t.Errorf("只读挂载下 a.txt 的 Readonly = false")
	}
}

// TestM3_StatRootIsDir 真实执行：挂载根恒定是目录，且只读位跟随挂载配置。
func TestM3_StatRootIsDir(t *testing.T) {
	p := newTestProvider(t, nil, true)

	a, err := p.Stat(context.Background(), "/")
	if err != nil {
		t.Fatalf("根 Stat 失败: %v", err)
	}
	if a == nil || !a.IsDir {
		t.Fatalf("根不是目录: %+v", a)
	}
	if !a.Readonly {
		t.Error("只读挂载下根的 Readonly = false")
	}
}

// TestM3_ReadonlyMountRejectsWrites 真实执行：只读挂载的写操作必须被拒绝（不是静默通过）。
func TestM3_ReadonlyMountRejectsWrites(t *testing.T) {
	p := newTestProvider(t, nil, true)
	ctx := context.Background()

	if err := p.Mkdir(ctx, "/newdir"); err == nil {
		t.Error("只读挂载下 Mkdir 未报错")
	}
	if err := p.Unlink(ctx, "/a.txt"); err == nil {
		t.Error("只读挂载下 Unlink 未报错")
	}
	if err := p.Rename(ctx, "/a.txt", "/b.txt"); err == nil {
		t.Error("只读挂载下 Rename 未报错")
	}
}

// TestM3_StatFile 真实执行：单文件元数据原样透出（尺寸/mtime 毫秒/只读位由挂载配置附加）。
func TestM3_StatFile(t *testing.T) {
	p := newTestProvider(t, []mock.SeedFile{{Path: "a.txt", Size: 1234}}, true)

	a, err := p.Stat(context.Background(), "/a.txt")
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if a.IsDir {
		t.Error("a.txt 被报成目录")
	}
	if a.Size != 1234 {
		t.Errorf("Size = %d，期望 1234", a.Size)
	}
	if !a.Readonly {
		t.Error("只读挂载下未标只读")
	}
	if a.Name != "a.txt" {
		t.Errorf("Name = %q，期望 a.txt", a.Name)
	}
}

// TestM3_StatMissingFileIsNotFound 真实执行：不存在的文件必须映射成"找不到"，
// 而不是成功返回空属性——后者会让资源管理器显示一个 0 字节幽灵文件。
func TestM3_StatMissingFileIsNotFound(t *testing.T) {
	p := newTestProvider(t, nil, true)

	if _, err := p.Stat(context.Background(), "/nope.txt"); err == nil {
		t.Fatal("不存在的文件 Stat 未报错")
	}
}

// TestQA_M3_V4_CallSitesAreNormalized 补充断言：两个 call site 仍经过 NormalizeAttrs。
// 构建标签断言已随 cgo 门放开而删除（不再是 windows&&cgo）；保留归一化断言，
// 因为它防的是"有人把这一层删掉、空目录重新变成 nil"。
func TestQA_M3_V4_CallSitesAreNormalized(t *testing.T) {
	cases := []struct {
		file   string
		anchor string // 该文件里必须出现的归一化调用/语句
	}{
		{"provider.go", "return fsapi.NormalizeAttrs(out), nil"},
		{"handlers.go", "for _, a := range fsapi.NormalizeAttrs(attrs)"},
	}
	for _, tc := range cases {
		b, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", tc.file, err)
		}
		if !strings.Contains(string(b), tc.anchor) {
			t.Fatalf("%s 缺少空集合归一化调用 %q（空目录可能返回 nil）", tc.file, tc.anchor)
		}
	}
}

// TestM3_ReaddirResidualGap 记录仍未验到的部分（不充数、不静默）。
func TestM3_ReaddirResidualGap(t *testing.T) {
	t.Log("未验到（环境/路径约束，非缺陷）：" +
		"① 资源管理器对空目录的实际呈现（需人工目视，自动化无法替代）；" +
		"② 真实驱动分页游标的翻页行为——本用例用 mock 单页返回，" +
		"多页拼接路径由 provider.Readdir 的 cursor 循环覆盖，尚无真实驱动样本；" +
		"③ Read 路径的回源时序（providerFileHandle.ensureFile 需要 Cache/Hydrate 装配）。" +
		"已验到：空目录返回非 nil 空切片、条目映射、根 Stat、只读写拒绝（均为真实执行）。")
}
