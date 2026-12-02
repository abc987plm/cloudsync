// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_contract_qa_test.go —— QA 取证：fsapi.Attr 的 JSON tag / 毫秒口径与空集合形状。
//
// 为什么需要这个用例：§7 约定"空集合必须 [] 不能 nil"、时间统一 Unix 毫秒；
// tag 名或单位一旦被改坏，前端拿到的字段就变了，而反射看不到 tag 名变化。
// 这里用真实 JSON 编解码 + struct tag 解码来锁住形状。
//
// 边界诚实声明：本包只定义 FsProvider 接口，CGO_ENABLED=0 下仓库没有 Readdir 的
// 具体实现（fs/winfsp provider 属未交付的 cgo 分区）。因此本测试锁的是
// "接口契约要求 + Attr 形状"，不声称验证了某个真实 Readdir 实现。
package fsapi

import (
	_ "embed"
	"encoding/json"
	"strings"
	"testing"
)

// TestQA_AttrMtimeMsIsMillisecondsAndTagLocked 用真实 JSON 解码验证字段名和毫秒值。
func TestQA_AttrMtimeMsIsMillisecondsAndTagLocked(t *testing.T) {
	const mtimeMs = int64(1_700_000_000_123) // 带毫秒尾数，秒值会露馅
	attr := Attr{
		Name: "cloud.txt", IsDir: false, Size: 1024, SizeKnown: true,
		MtimeMs: mtimeMs, CloudID: "cloud-1", Readonly: true, Offline: true,
	}
	b, err := json.Marshal(attr)
	if err != nil {
		t.Fatalf("序列化 Attr 失败: %v", err)
	}
	var decoded struct {
		Name      string `json:"name"`
		IsDir     bool   `json:"isDir"`
		Size      int64  `json:"size"`
		SizeKnown bool   `json:"sizeKnown"`
		MtimeMs   int64  `json:"mtimeMs"`
		CloudID   string `json:"cloudId"`
		Readonly  bool   `json:"readonly"`
		Offline   bool   `json:"offline"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("反序列化 Attr 失败: %v body=%s", err, b)
	}
	if decoded.MtimeMs != mtimeMs {
		t.Fatalf("mtimeMs = %d，期望 %d（秒/毫秒混用）", decoded.MtimeMs, mtimeMs)
	}
	if decoded.Name != attr.Name || decoded.CloudID != attr.CloudID ||
		decoded.Size != attr.Size || decoded.IsDir != attr.IsDir ||
		decoded.SizeKnown != attr.SizeKnown || decoded.Readonly != attr.Readonly ||
		decoded.Offline != attr.Offline {
		t.Fatalf("Attr JSON tag 名被改坏: decoded=%+v raw=%s", decoded, b)
	}
}

// TestQA_EmptyReaddirSliceIsEmptyArrayNotNull 解释接口注释为何要求 Readdir 返回 []Attr{}：
// nil 切片会被 JSON 编成 null，空切片才是 []。这是形状护栏，不是某个实现的测试。
func TestQA_EmptyReaddirSliceIsEmptyArrayNotNull(t *testing.T) {
	empty := make([]Attr, 0)
	b, err := json.Marshal(empty)
	if err != nil || string(b) != "[]" {
		t.Fatalf("空切片 JSON = %s err=%v，期望 []", b, err)
	}
	var nilSlice []Attr
	nb, err := json.Marshal(nilSlice)
	if err != nil || string(nb) != "null" {
		t.Fatalf("nil 切片 JSON = %s err=%v，期望 null（这正是接口禁止 nil 的原因）", nb, err)
	}
	// 接口契约注释必须仍写着"空目录必须 []Attr{}，不得 nil"。
	// 用源码字符串取证，避免有人改注释后契约漂移。
	if !strings.Contains(contractSource, "不得 nil") {
		t.Fatal("FsProvider.Readdir 契约注释丢失了'不得 nil'约束")
	}
}

// contractSource 由 go:embed 在同目录注入，避免依赖测试运行目录。
// 若 fsapi.go 被移动/改名，编译期就会失败，正好提醒契约源已漂移。

//go:embed fsapi.go
var contractSource string
