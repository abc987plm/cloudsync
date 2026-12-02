package fsapi

import "testing"

// TestNormalizeAttrsEmptyIsNotNil 锁定 FUSE/三路径共用的"空目录必须 []"契约：
// nil 切片在 WinFsp 回调与 JSON 契约里都会被解释成"读取失败"或 null。
func TestNormalizeAttrsEmptyIsNotNil(t *testing.T) {
	got := NormalizeAttrs(nil)
	if got == nil {
		t.Fatal("NormalizeAttrs(nil) 返回 nil，空目录会被当成读取失败")
	}
	if len(got) != 0 {
		t.Fatalf("空切片长度 = %d，期望 0", len(got))
	}
	got = NormalizeAttrs([]Attr{})
	if got == nil {
		t.Fatal("NormalizeAttrs([]) 返回 nil")
	}
}

// TestNormalizeAttrsCopies 防止调用方拿到底层数组别名后互相污染。
func TestNormalizeAttrsCopies(t *testing.T) {
	in := []Attr{{Name: "a", MtimeMs: 1700000000000}}
	out := NormalizeAttrs(in)
	out[0].Name = "b"
	if in[0].Name != "a" {
		t.Fatal("NormalizeAttrs 返回了底层数组别名")
	}
	if out[0].MtimeMs != 1700000000000 {
		t.Fatalf("MtimeMs = %d，期望 Unix 毫秒原值", out[0].MtimeMs)
	}
}
