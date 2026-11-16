package model

import "testing"

// TestCloudPathSpaceAccessors 覆盖 CloudPath 的多空间访问器（增量设计 §6.4）：
// 空间段是 RelPath 第 1 段；账号根没有空间段；家庭组名不进路径（DisplayName 可变、
// PathSegment 不变），因此访问器只操作段字符串，不做任何展示名映射。
func TestCloudPathSpaceAccessors(t *testing.T) {
	p := CloudPath{Drive: "189", Account: "acc1", RelPath: "family/相册/2024/a.jpg"}

	if seg := p.SpaceSegment(); seg != "family" {
		t.Fatalf("SpaceSegment=%q", seg)
	}
	if p.IsSpaceRoot() {
		t.Fatal("多段路径不是空间根")
	}
	if p.Depth() != 4 {
		t.Fatalf("Depth=%d", p.Depth())
	}

	// InSpace：剥掉空间段。
	in := p.InSpace()
	if in.RelPath != "相册/2024/a.jpg" {
		t.Fatalf("InSpace=%q", in.RelPath)
	}
	// InSpace 是值拷贝，原路径不被改动。
	if p.SpaceSegment() != "family" {
		t.Fatal("InSpace 不得修改接收者")
	}

	// RootInSpace：同账号同空间的空间根。
	root := p.RootInSpace()
	if root.RelPath != "family" || !root.IsSpaceRoot() {
		t.Fatalf("RootInSpace=%q IsSpaceRoot=%v", root.RelPath, root.IsSpaceRoot())
	}

	// 空间根本身：SpaceSegment == 自身、InSpace 为账号内空路径。
	sp := CloudPath{Drive: "189", Account: "acc1", RelPath: "personal"}
	if !sp.IsSpaceRoot() {
		t.Fatal("单段路径应为空间根")
	}
	if in := sp.InSpace(); in.RelPath != "" {
		t.Fatalf("空间根 InSpace 应为空，实际 %q", in.RelPath)
	}
	if in := sp.InSpace(); !in.IsAccountRoot() {
		t.Fatal("空间根 InSpace 应为账号根")
	}
	if root := sp.RootInSpace(); root.RelPath != "personal" {
		t.Fatalf("空间根 RootInSpace 应为自身，实际 %q", root.RelPath)
	}

	// 账号根：无空间段，访问器全部退化为账号根语义。
	accRoot := CloudPath{Drive: "189", Account: "acc1"}
	if seg := accRoot.SpaceSegment(); seg != "" {
		t.Fatalf("账号根 SpaceSegment 应为空，实际 %q", seg)
	}
	if accRoot.IsSpaceRoot() {
		t.Fatal("账号根不是空间根")
	}
	if in := accRoot.InSpace(); !in.IsAccountRoot() {
		t.Fatal("账号根 InSpace 应为自身")
	}
	if root := accRoot.RootInSpace(); !root.IsAccountRoot() {
		t.Fatal("账号根 RootInSpace 应为自身")
	}

	// 跨空间同名不冲突：唯一性由"含空间段的完整 RelPath"保证（§11.4）。
	a := CloudPath{Drive: "d", Account: "acc", RelPath: "personal/a.txt"}
	b := CloudPath{Drive: "d", Account: "acc", RelPath: "family/a.txt"}
	if a.String() == b.String() {
		t.Fatal("跨空间同名的虚拟路径必须可区分")
	}
}
