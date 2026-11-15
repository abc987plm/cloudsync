//go:build windows

package sync

// intake_windows_test.go：T-12 真机集成测试（Windows/NTFS）。
//
// 覆盖：验收③（100 文件重命名 → 上传流量 < 2MB）、验收⑤（独占句柄
// copy_on_upload 不卡死）、FRN 索引真实上溯（sqlite usn_frn_index）。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// TestRenameHundredFilesLowTraffic 对应验收③：100 文件重命名 → 判定为重命名
// 而非删+传（上传流量 < 2MB）。
//
// 机制：USN 的 RENAME_OLD_NAME 与 RENAME_NEW_NAME 共享同一 FRN（T-11 验收②
// 已实测证明），renamemap 按 FRN 配对合成 OpRename，下游按云端 move 处理，
// 不上传内容。
func TestRenameHundredFilesLowTraffic(t *testing.T) {
	in, clock, sink, root := newTestIntake(t, func(o *Options) {
		// 可变 resolver：FRN → 当前路径（重命名会改）。
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{}}
	})

	// 造 100 个旧文件（100 字节 × 100 = 10KB 内容量；若被误判为删+传，
	// 上传流量也不到 2MB——所以另设 upsert==0 的强断言）。
	for i := 0; i < 100; i++ {
		p := filepath.Join(root, "old_"+itoa(uint64(i))+".dat")
		writeTestFile(t, p, strings.Repeat("x", 100))
	}

	res := in.norm.(*fakeResolver)
	const baseFRN = 3000
	// 第一批：OLD 事件（resolver 指向旧路径）。
	for i := 0; i < 100; i++ {
		res.setResolved(uint64(baseFRN+i), "r1", "old_"+itoa(uint64(i))+".dat")
	}
	oldEvents := make([]RawEvent, 0, 100)
	for i := 0; i < 100; i++ {
		oldEvents = append(oldEvents, RawEvent{VolumeID: 1, USN: 1000 + int64(i)*2,
			FRN: uint64(baseFRN + i), ParentFRN: 100,
			Name: "old_" + itoa(uint64(i)) + ".dat", Reason: usn.ReasonRenameOldName})
	}
	if err := in.FeedRaw(oldEvents); err != nil {
		t.Fatalf("Feed OLD 失败: %v", err)
	}
	// 第二批：NEW 事件（resolver 指向新路径，模拟磁盘上新名字生效）。
	for i := 0; i < 100; i++ {
		res.setResolved(uint64(baseFRN+i), "r1", "new_"+itoa(uint64(i))+".dat")
	}
	newEvents := make([]RawEvent, 0, 100)
	for i := 0; i < 100; i++ {
		newEvents = append(newEvents, RawEvent{VolumeID: 1, USN: 1000 + int64(i)*2 + 1,
			FRN: uint64(baseFRN + i), ParentFRN: 100,
			Name: "new_" + itoa(uint64(i)) + ".dat", Reason: usn.ReasonRenameNewName})
	}
	if err := in.FeedRaw(newEvents); err != nil {
		t.Fatalf("Feed NEW 失败: %v", err)
	}
	clock.Advance(800 * time.Millisecond)
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}

	renames := 0
	upserts := 0
	deletes := 0
	var traffic int64
	for _, c := range sink.all() {
		switch c.Kind {
		case ChangeRename:
			renames++
			if !strings.HasPrefix(c.RelPath, "new_") || !strings.HasPrefix(c.FromRelPath, "old_") {
				t.Fatalf("重命名方向错误: %+v", c)
			}
		case ChangeUpsert:
			upserts++
			if c.Size > 0 {
				traffic += c.Size
			}
		case ChangeDelete:
			deletes++
		}
	}
	if renames != 100 {
		t.Fatalf("应产出 100 条重命名，实际 %d", renames)
	}
	if upserts != 0 || deletes != 0 {
		t.Fatalf("重命名不应产生上传/删除（upsert=%d delete=%d）", upserts, deletes)
	}
	const twoMB = int64(2) << 20
	if traffic >= twoMB {
		t.Fatalf("上传流量 %d ≥ 2MB", traffic)
	}
	if got := in.Stats()["rename_paired"]; got != 100 {
		t.Fatalf("rename_paired = %d，期望 100", got)
	}
	t.Logf("验收③：100 文件重命名 → rename=%d upsert=%d delete=%d 上传流量=%d 字节（<2MB）",
		renames, upserts, deletes, traffic)
}

// TestExclusiveHandleCopyOnUpload 对应验收⑤：独占句柄文件走 copy_on_upload 不卡死。
func TestExclusiveHandleCopyOnUpload(t *testing.T) {
	in, clock, sink, dir := newTestIntake(t, func(o *Options) {
		o.Resolver = &fakeResolver{m: map[uint64]resolvedPath{800: {rootID: "r1", rel: "locked.db"}}}
		o.Stable = StableOptions{MaxProbe: 2} // 2 次探测即触发 copy_on_upload 路径
	})
	path := filepath.Join(dir, "locked.db")
	content := strings.Repeat("L", 4096)
	writeTestFile(t, path, content)

	// 用 FILE_SHARE_NONE 独占打开（模拟 Outlook .pst / 排他锁持有者）。
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p16,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // 不共享任何访问
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatalf("独占打开失败: %v", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	// ① 管线级：共享冲突 → 探测耗尽后产出 CopyOnUpload 变更（假时钟，不真睡）。
	if err := in.FeedRaw([]RawEvent{evModify(800, "locked.db")}); err != nil {
		t.Fatalf("Feed 失败: %v", err)
	}
	start := time.Now()
	clock.Advance(800 * time.Millisecond)
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	clock.Advance(500 * time.Millisecond) // probe 2（共享冲突 → reason=sharing_violation）
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	clock.Advance(500 * time.Millisecond) // probe 3（probes >= MaxProbe → copy_on_upload 产出）
	if err := in.Pump(); err != nil {
		t.Fatalf("Pump 失败: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("管线处理独占句柄文件耗时 %v（卡死嫌疑）", elapsed)
	}
	ups := sink.all()
	if len(ups) != 1 || ups[0].Kind != ChangeUpsert || !ups[0].CopyOnUpload {
		t.Fatalf("应产出 1 条 CopyOnUpload upsert，实际 %+v", ups)
	}
	if ups[0].Size != 4096 {
		t.Fatalf("CopyOnUpload 变更应带属性探测的 size（got %d）", ups[0].Size)
	}
	t.Logf("验收⑤（管线级）：独占句柄文件产出 CopyOnUpload 变更，Size=%d", ups[0].Size)

	// ② 单元级：copyOnUpload 拷贝阶梯有界返回（提权环境可能成功，非提权报错——都不卡死）。
	copyStart := time.Now()
	tmp, copyErr := copyOnUpload(path)
	elapsed := time.Since(copyStart)
	if elapsed > 5*time.Second {
		t.Fatalf("copyOnUpload 耗时 %v（>5s，卡死嫌疑）", elapsed)
	}
	if copyErr == nil {
		defer func() { _ = os.Remove(tmp) }()
		got, readErr := os.ReadFile(tmp)
		if readErr != nil {
			t.Fatalf("读拷贝失败: %v", readErr)
		}
		if string(got) != content {
			t.Fatalf("拷贝内容不一致（%d 字节 vs %d）", len(got), len(content))
		}
		t.Logf("验收⑤（单元级）：备份特权拷贝成功 %d 字节，耗时 %v", len(got), elapsed)
	} else {
		t.Logf("验收⑤（单元级）：非提权环境按预期失败（%v），耗时 %v——不卡死", copyErr, elapsed)
	}
}

// TestNormalizerRealIndex FRN 索引真实上溯：sqlite usn_frn_index 建图 → 多级路径还原。
func TestNormalizerRealIndex(t *testing.T) {
	db, err := sqlite.Open(context.Background(), sqlite.Options{
		Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	// 建图：root(100) → docs(150) → deep(160) → a.txt(200)。
	entries := []model.USNFrnEntry{
		{FRN: 150, VolumeID: 1, ParentFRN: 100, Name: "docs", IsDir: true, UpdatedUSN: 1},
		{FRN: 160, VolumeID: 1, ParentFRN: 150, Name: "deep", IsDir: true, UpdatedUSN: 2},
		{FRN: 200, VolumeID: 1, ParentFRN: 160, Name: "a.txt", IsDir: false, UpdatedUSN: 3},
	}
	if err := db.USNIndex().Upsert(ctx, entries); err != nil {
		t.Fatalf("写索引失败: %v", err)
	}

	n := NewNormalizer([]RootInfo{{ID: "r1", VolumeID: 1, RootFRN: 100, LocalPath: "X:\\root"}},
		db.USNIndex())
	rootID, rel, ok := n.Resolve(1, 200)
	if !ok || rootID != "r1" || rel != "docs/deep/a.txt" {
		t.Fatalf("上溯结果错误: ok=%v root=%s rel=%s", ok, rootID, rel)
	}
	// 第二次走缓存（结果一致）。
	_, rel2, ok2 := n.Resolve(1, 200)
	if !ok2 || rel2 != rel {
		t.Fatalf("缓存命中结果不一致: %s vs %s", rel2, rel)
	}
	// 盘外 FRN（无索引）→ false。
	if _, _, ok3 := n.Resolve(1, 999); ok3 {
		t.Fatal("未知 FRN 不应解析成功")
	}
	// 跨卷 FRN → false。
	if _, _, ok4 := n.Resolve(2, 200); ok4 {
		t.Fatal("跨卷 FRN 不应解析成功")
	}
}

// TestSelfWriteStoreCRUD sqlite self_writes 表的读写（store 层冒烟）。
func TestSelfWriteStoreCRUD(t *testing.T) {
	db, err := sqlite.Open(context.Background(), sqlite.Options{
		Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	st := db.SelfWrites()

	tk := &model.SelfWrite{VolumeID: 1, FRN: 7, RelPath: "a.txt", Kind: model.SelfWriteHydrate,
		ExpectSize: -1, ExpectMtime: -1, FloorUSN: 10, Deadline: 9999999999999, CreatedAt: 1}
	if err := st.Put(ctx, []*model.SelfWrite{tk}); err != nil {
		t.Fatalf("Put 失败: %v", err)
	}
	if tk.ID == 0 {
		t.Fatal("自增 ID 未回填")
	}
	if err := st.Seal(ctx, tk.ID, 42); err != nil {
		t.Fatalf("Seal 失败: %v", err)
	}
	rows, err := st.ListAll(ctx)
	if err != nil {
		t.Fatalf("ListAll 失败: %v", err)
	}
	if len(rows) != 1 || rows[0].SealUSN != 42 || rows[0].RelPath != "a.txt" ||
		rows[0].Kind != model.SelfWriteHydrate {
		t.Fatalf("回读不一致: %+v", rows)
	}
	if err := st.Delete(ctx, []uint64{tk.ID}); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	rows, err = st.ListAll(ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("删除后应无残留（%v, %v）", rows, err)
	}
}

// ---- fakeResolver 的可变写入（本文件专用） ----

// setResolved 更新 fakeResolver 的映射（重命名场景需要改 FRN 对应路径）。
func (r *fakeResolver) setResolved(frn uint64, rootID, rel string) {
	if r.m == nil {
		r.m = make(map[uint64]resolvedPath)
	}
	r.m[frn] = resolvedPath{rootID: rootID, rel: rel}
}
