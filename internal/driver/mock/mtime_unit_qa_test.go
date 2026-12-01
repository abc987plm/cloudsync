// mtime_unit_qa_test.go：QA 独立取证的 mock 驱动时间单位口径（V1 跨驱动一致性）。
//
// 为什么需要：本轮修的是 alistadapter 的秒→毫秒。要证明"修改后与既有驱动同口径"，
// 就必须把**其它驱动**的量级也实测出来对照，而不是只信"mock 一直用 UnixMilli"
// 这条代码印象（mock 用的是 d.now().UnixMilli()，但那是实现细节，不是行为证据）。
//
// 构造口径刻意与 alistadapter/webdav 的用例保持一致：
// "写一个真实时间就是刚刚的文件 → 从 List 读回 Mtime → 必须落在 now 的毫秒邻域内"。
package mock

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// qaMsMagnitudeFloor 是毫秒时间戳的量级下限（秒值在 2026 年是 1.7e9，差三个数量级）。
const qaMsMagnitudeFloor = int64(1e12)

// TestQAMtimeIsUnixMilli 断言 mock 驱动产出的 Mtime 是 Unix 毫秒。
func TestQAMtimeIsUnixMilli(t *testing.T) {
	before := time.Now().UnixMilli()
	d := New(Options{InitialFiles: []SeedFile{
		{Path: "qa-ms.txt", Content: []byte("x")},
	}})
	res, err := d.List(context.Background(),
		model.CloudPath{Drive: DriverID, Account: "acc-1"}, model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	after := time.Now().UnixMilli()

	var got *model.CloudEntry
	for i := range res.Entries {
		if res.Entries[i].Name == "qa-ms.txt" {
			got = &res.Entries[i]
		}
	}
	if got == nil {
		t.Fatalf("List 未返回 qa-ms.txt：%+v", res.Entries)
	}
	if got.Mtime < qaMsMagnitudeFloor {
		t.Fatalf("mock 的 Mtime = %d 不是毫秒量级（应 > %d）", got.Mtime, qaMsMagnitudeFloor)
	}
	// 文件刚被种入，Mtime 必须落在 [before, after] 的毫秒窗口内（不允许 1000 倍偏差）。
	if got.Mtime < before || got.Mtime > after {
		t.Fatalf("mock 的 Mtime = %d 不在 [%d, %d] 内：单位或时钟不对",
			got.Mtime, before, after)
	}
	t.Logf("mock 实测 Mtime=%d（窗口 [%d,%d]）", got.Mtime, before, after)
}
