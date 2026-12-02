// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_readdir_evidence_test.go —— V4：Readdir 空集合的"可实现取证边界"。
//
// 背景：`fsapi.FsProvider.Readdir` 要求空目录返回 `[]Attr{}` 而非 nil（nil → cgofuse
// 视为读失败，JSON 里则是 null）。真正的实现在 `internal/fs/winfsp/provider.go:63`
// 与 `handlers.go:128`，两者都是 `//go:build windows && cgo`——本机（CGO_ENABLED=0、
// 无 gcc、无 WinFsp）**编译不了**，所以不能声称"运行过真实 Readdir"。
//
// 本文件做两件能做的事，并明确各自到哪为止：
//  1. 执行层：直接跑 `fsapi.NormalizeAttrs`——两个调用点的空集合保证**都来自它**，
//     这是唯一不依赖 cgo 的等价实现路径，可以真实执行。
//  2. 结构层：断言两个调用点仍是 cgo 构建、且确实经过 NormalizeAttrs（cgo 文件
//     无法编译，一旦有人删掉这层归一化，只有源码断言能报警）。
//
// 仍未验到的部分写在 TestQA_M3_V4_ResidualGap 的日志里，不充数。
package winfsp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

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

// TestQA_M3_V4_CallSitesAreCgoAndNormalized 结构层取证：两个 call site 的构建标签与归一化调用。
func TestQA_M3_V4_CallSitesAreCgoAndNormalized(t *testing.T) {
	cases := []struct {
		file   string
		anchor string // 该文件里必须出现的归一化调用/语句
	}{
		// provider.Readdir 是 FsProvider 的实现（驱动分页聚合后统一归一化）。
		{"provider.go", "return fsapi.NormalizeAttrs(out), nil"},
		// FUSE 回调再兜一层：即使某个 provider 实现返回了 nil，也不会把 nil 交给 cgofuse。
		{"handlers.go", "for _, a := range fsapi.NormalizeAttrs(attrs)"},
	}
	for _, tc := range cases {
		b, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", tc.file, err)
		}
		s := string(b)
		if !strings.HasPrefix(s, "//go:build windows && cgo") {
			t.Fatalf("%s 不再是 windows&&cgo 构建（本文件的取证假设已失效，需重写）", tc.file)
		}
		if !strings.Contains(s, tc.anchor) {
			t.Fatalf("%s 缺少空集合归一化调用 %q（空目录可能返回 nil）", tc.file, tc.anchor)
		}
	}

	// 非 cgo 分区不得偷偷提供一个"看起来实现了 Readdir"的桩：
	// 否则 app 在 CGO_ENABLED=0 下可能真的把 nil 当空目录用。
	nb, err := os.ReadFile("provider_nocgo.go")
	if err != nil {
		t.Fatalf("读取 provider_nocgo.go 失败: %v", err)
	}
	if !strings.HasPrefix(string(nb), "//go:build !windows || !cgo") {
		t.Fatal("provider_nocgo.go 的构建标签不再是 !windows || !cgo")
	}
	if strings.Contains(string(nb), "func (p *Provider) Readdir") {
		t.Fatal("非 cgo 分区出现了 Readdir 实现（应只有 NewProvider 桩）")
	}
}

// TestQA_M3_V4_ResidualGap 记录本机无法验到的部分（不充数、不静默）。
// 为什么单列一个用例：让"未验到"在测试输出里可见，而不是藏在报告里被忽略。
func TestQA_M3_V4_ResidualGap(t *testing.T) {
	t.Log("未验到（环境约束，非缺陷）：windows&&cgo 下 Provider.Readdir 的**真实执行**——" +
		"本机 CGO_ENABLED=0 且无 gcc，cgo 文件不可编译；" +
		"同样未验到 FUSE AddDir 回调在空目录时不调用 fill 的实际行为。" +
		"已验到的等价保证：NormalizeAttrs 的空集合语义（执行）+ 两个 call site 经它归一化（结构）。" +
		"真机窗口需补：空目录 Readdir 返回 [] 且资源管理器显示空文件夹而非报错。")
}
