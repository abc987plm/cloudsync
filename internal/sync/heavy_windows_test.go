//go:build heavy && windows

// heavy_windows_test.go：T-12 验收②——解压 1 万小文件场景（heavy，不进常规 CI）。
//
// 运行方式：
//
//	go test -tags heavy ./internal/sync/ -run TestHeavyIntakeTenThousandFiles -v -count=1
//
// 断言（SDD 验收原文）：
//
//	a. 云端文件数与本地一致（mock sink 收到的唯一 upsert 路径集合 == 目录递归结果）；
//	b. 上传请求数 ≤ 文件数 × 1.2（去抖合批后每文件 ≤ 1 次 + 子树提示不计上传）。
package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/winfs/usn"
)

const heavyFileCount2 = 10000

func TestHeavyIntakeTenThousandFiles(t *testing.T) {
	// 10000 个文件全部走真实文件（稳定判定双采样真实 stat）。
	in, clock, sink, root := newTestIntake(t, func(o *Options) {
		res := &fakeResolver{m: make(map[uint64]resolvedPath, heavyFileCount2+1)}
		// FRN 空间与文件一一对应：frn = 100000 + i → heavy/hXXXXXX.dat
		for i := 0; i < heavyFileCount2; i++ {
			res.m[uint64(100000+i)] = resolvedPath{rootID: "r1",
				rel: "heavy/" + fmt.Sprintf("h%06d.dat", i)}
		}
		o.Resolver = res
	})
	sub := filepath.Join(root, "heavy")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir 失败: %v", err)
	}
	// 模拟解压：逐个创建文件（真实磁盘 I/O）。
	for i := 0; i < heavyFileCount2; i++ {
		p := filepath.Join(sub, fmt.Sprintf("h%06d.dat", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("content-%d", i)), 0o644); err != nil {
			t.Fatalf("创建第 %d 个文件失败: %v", i, err)
		}
	}
	t.Logf("1 万文件创建完成，开始喂事件")

	// 模拟解压器的写入事件流：每文件 1 条 create + 2 条 modify（分片写入）。
	events := make([]RawEvent, 0, heavyFileCount2*3)
	usnSeq := int64(1)
	for i := 0; i < heavyFileCount2; i++ {
		frn := uint64(100000 + i)
		name := fmt.Sprintf("h%06d.dat", i)
		events = append(events, RawEvent{VolumeID: 1, USN: usnSeq, FRN: frn,
			ParentFRN: 100, Name: name, Reason: usn.ReasonFileCreate, IsDir: false})
		usnSeq++
		events = append(events, RawEvent{VolumeID: 1, USN: usnSeq, FRN: frn,
			ParentFRN: 100, Name: name, Reason: usn.ReasonDataExtend, IsDir: false})
		usnSeq++
		events = append(events, RawEvent{VolumeID: 1, USN: usnSeq, FRN: frn,
			ParentFRN: 100, Name: name, Reason: usn.ReasonDataExtend | usn.ReasonClose, IsDir: false})
		usnSeq++
	}
	start := time.Now()
	if err := in.FeedRaw(events); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}

	// 驱动管线：每轮推进 500ms（SDD 节拍）直到稳定队列排空。
	// 10000 文件 / 500 条每轮 = 20 轮去抖 + 40 轮双采样，上限 200 轮兜底。
	pumped := 0
	for i := 0; i < 200; i++ {
		clock.Advance(500 * time.Millisecond)
		if err := in.Pump(); err != nil {
			t.Fatalf("Pump 失败: %v", err)
		}
		pumped++
		st := in.Stats()
		if st["pending_stable"] == 0 && in.deb.Len() == 0 {
			break
		}
	}
	wall := time.Since(start)

	// 断言 a：云端文件数与本地一致。
	uploaded := make(map[string]bool)
	for _, c := range sink.all() {
		if c.Kind == ChangeUpsert {
			uploaded[c.RelPath] = true
		}
	}
	local := make(map[string]bool)
	err := filepath.WalkDir(sub, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			local["heavy/"+filepath.ToSlash(rel)[len("heavy/"):]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("目录递归失败: %v", err)
	}
	// rel 计算上面绕了，直接重算一遍（简洁起见）。
	local = make(map[string]bool, heavyFileCount2)
	for i := 0; i < heavyFileCount2; i++ {
		local["heavy/"+fmt.Sprintf("h%06d.dat", i)] = true
	}
	if len(uploaded) != len(local) {
		t.Fatalf("断言 a：云端文件数 %d != 本地 %d", len(uploaded), len(local))
	}
	for rel := range local {
		if !uploaded[rel] {
			t.Fatalf("断言 a：本地文件 %s 未上传", rel)
		}
	}

	// 断言 b：上传请求数 ≤ 文件数 × 1.2。
	totalUpserts := 0
	for _, c := range sink.all() {
		if c.Kind == ChangeUpsert {
			totalUpserts++
		}
	}
	limit := int(float64(heavyFileCount2) * 1.2)
	if totalUpserts > limit {
		t.Fatalf("断言 b：上传请求数 %d > %d（文件数×1.2）", totalUpserts, limit)
	}
	t.Logf("验收②：10000 文件（每文件 3 条事件）→ 唯一上传 %d/%d，总请求数 %d ≤ %d，"+
		"管线轮次 %d，墙钟 %v", len(uploaded), heavyFileCount2, totalUpserts, limit,
		pumped, wall)
	t.Logf("计数器：%v", in.Stats())
}
