// mtime_unit_qa_test.go：QA 独立取证的 webdav 驱动时间单位口径（V1 跨驱动一致性）。
//
// 为什么需要：webdav 的时间来自服务端 PROPFIND 的 getlastmodified（RFC1123，秒级精度），
// 驱动侧 parseDAVTime 用 t.UnixMilli() 转毫秒。这条链最容易出的错是"忘了乘 1000"
// 或"乘了两次"，两者都会让 reconcile 的 2000ms 容差比较永远失败。
//
// 构造口径与 alistadapter/mock 的用例一致：写一个真实 mtime = 刚刚的文件，
// 从 List 读回 Mtime，必须落在该文件真实毫秒时间的邻域内且是毫秒量级。
package webdav

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// qaMsMagnitudeFloor 是毫秒时间戳的量级下限（秒值在 2026 年是 1.7e9，差三个数量级）。
const qaMsMagnitudeFloor = int64(1e12)

// TestQAMtimeIsUnixMilli 断言 webdav 驱动产出的 Mtime 是 Unix 毫秒。
func TestQAMtimeIsUnixMilli(t *testing.T) {
	f := newFixture(t)
	const rel = "qa-ms.txt"
	f.seedFile(t, rel, []byte("hello"))

	// 真实 mtime 从本地文件系统取（服务端就是同一个目录）。
	fi, err := os.Stat(filepath.Join(f.dir, rel))
	if err != nil {
		t.Fatalf("读取服务端文件信息失败: %v", err)
	}
	realMs := fi.ModTime().UnixMilli()

	d := newDriverFor(t, f)
	res, err := d.List(context.Background(), pathOf(), model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	var got *model.CloudEntry
	for i := range res.Entries {
		if res.Entries[i].Name == rel {
			got = &res.Entries[i]
		}
	}
	if got == nil {
		t.Fatalf("List 未返回 %s：%+v", rel, res.Entries)
	}
	if got.Mtime < qaMsMagnitudeFloor {
		t.Fatalf("webdav 的 Mtime = %d 不是毫秒量级（应 > %d）", got.Mtime, qaMsMagnitudeFloor)
	}
	// Last-Modified 是秒级精度，故容差取 2000ms（与 reconcile.mtimeEqual 同口径）。
	diff := got.Mtime - realMs
	if diff < 0 {
		diff = -diff
	}
	if diff > 2000 {
		t.Fatalf("webdav 的 Mtime=%d 与文件真实毫秒值 %d 差 %dms，超出 2000ms 容差",
			got.Mtime, realMs, diff)
	}
	t.Logf("webdav 实测 Mtime=%d（文件真实 UnixMilli=%d，差 %dms）", got.Mtime, realMs, diff)
}
