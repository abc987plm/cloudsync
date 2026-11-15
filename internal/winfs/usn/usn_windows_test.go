//go:build windows

// usn_windows_test.go：真机 NTFS 验收测试（T-11 验收 ①②③）。
//
// 前提：t.TempDir() 与测试进程同卷（NTFS）；journal 若未启用会自动创建。
package usn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// newTestReader 在 t.TempDir() 所在卷上构造 reader（journal 不存在则自动创建）。
func newTestReader(t *testing.T) (*Reader, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := NewReaderForDir(dir)
	if err != nil {
		t.Fatalf("构造 reader 失败: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, dir
}

// waitForNextUsn 轮询直到 NextUsn 稳定（连续两次查询相同）或超时——
// USN 记录由 NTFS 同步写，但批处理/杀软可能延迟；稳定性轮询消除抖动。
func waitForNextUsn(t *testing.T, r *Reader, timeout time.Duration) int64 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := int64(0)
	for {
		info, err := r.Query()
		if err != nil {
			t.Fatalf("Query 失败: %v", err)
		}
		if info.NextUsn == last && last > 0 {
			return info.NextUsn
		}
		last = info.NextUsn
		if time.Now().After(deadline) {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// touchFiles 在 dir 下创建 count 个内容唯一的文件（名字带序号）。
func touchFiles(t *testing.T, dir, prefix string, from, count int) {
	t.Helper()
	for i := from; i < from+count; i++ {
		name := fmt.Sprintf("%s%05d.txt", prefix, i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(fmt.Sprintf("content-%d", i)), 0o644); err != nil {
			t.Fatalf("创建 %s 失败: %v", name, err)
		}
	}
}

// collectCreateEvents 回调收集 kind=create 的事件。
func collectCreateEvents(rec Record) (string, bool) {
	if EventKindOf(rec.Reason) == EventCreate {
		return rec.Name, true
	}
	return "", false
}

// TestVolumePathAndJournalInfo：卷定位与 journal 查询（验收前置）。
func TestVolumePathAndJournalInfo(t *testing.T) {
	r, dir := newTestReader(t)
	if want := `\\.\` + filepath.VolumeName(dir); r.VolumePath() != want {
		t.Fatalf("卷路径 = %q, 期望 %q", r.VolumePath(), want)
	}
	info, err := r.Query()
	if err != nil {
		t.Fatalf("Query 失败: %v", err)
	}
	if info.JournalID == 0 {
		t.Fatalf("journal 元数据异常: %+v", info)
	}
	// NextUsn 可能为 0：同卷的其他测试可能刚重建过 journal（全新 journal 从 0 起步）。
}

// TestReplayFromMidCursor 验收 ①：1000 个文件变更，从中间游标重放，
// 事件序号（USN）严格递增、无丢失（后 500 个文件的 create 事件一个不少）。
func TestReplayFromMidCursor(t *testing.T) {
	r, dir := newTestReader(t)
	ctx := context.Background()

	// 前半段：500 个文件。
	touchFiles(t, dir, "a-", 0, 500)
	waitForNextUsn(t, r, 3*time.Second)
	cursor1, err := r.Query()
	if err != nil {
		t.Fatalf("取游标失败: %v", err)
	}

	// 后半段：再 500 个。
	touchFiles(t, dir, "b-", 500, 500)
	usn2 := waitForNextUsn(t, r, 5*time.Second)

	// 从中间游标重放到当前 NextUsn。
	var (
		created   = map[string]bool{}
		lastUsn   = int64(-1)
		monotonic = true
	)
	err = r.Replay(ctx, cursor1.NextUsn, usn2, func(rec Record) error {
		if rec.Usn <= lastUsn {
			monotonic = false
		}
		lastUsn = rec.Usn
		if name, ok := collectCreateEvents(rec); ok {
			created[name] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Replay 失败: %v", err)
	}

	// 后半段 500 个文件的 create 事件一个不少；前半段的名字一个不该出现。
	// 注意：C: 是共享卷，重放区间内会混入其他进程的文件事件——
	// 只校验"我们的 500 个全部在场 + 前半段不在场"，不限定总数。
	missing := 0
	for i := 500; i < 1000; i++ {
		name := fmt.Sprintf("b-%05d.txt", i)
		if !created[name] {
			missing++
			t.Logf("重放丢失 create 事件: %s", name)
		}
	}
	if missing > 0 {
		t.Fatalf("重放丢失 %d 个 create 事件（事件捕获不完整）", missing)
	}
	for name := range created {
		if len(name) > 2 && name[0] == 'a' && name[1] == '-' {
			t.Fatalf("重放混入前半段事件（游标语义错误）: %s", name)
		}
	}
	if !monotonic {
		t.Fatal("重放事件 USN 非单调递增（序号丢失）")
	}
}

// TestRenameOldNewSameFRN 验收 ②：真重命名产生 OLD/NEW 两条记录且 FRN 相同。
func TestRenameOldNewSameFRN(t *testing.T) {
	r, dir := newTestReader(t)
	ctx := context.Background()

	src := filepath.Join(dir, "改名前.txt")
	dst := filepath.Join(dir, "改名后.txt")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	waitForNextUsn(t, r, 3*time.Second)
	cursor := int64(0)
	if info, err := r.Query(); err == nil {
		cursor = info.NextUsn
	}

	if err := os.Rename(src, dst); err != nil {
		t.Fatalf("重命名失败: %v", err)
	}
	usnEnd := waitForNextUsn(t, r, 3*time.Second)

	type pair struct {
		name string
		frn  uint64
	}
	var olds, news []pair
	err := r.Replay(ctx, cursor, usnEnd, func(rec Record) error {
		switch EventKindOf(rec.Reason) {
		case EventRenameOld:
			olds = append(olds, pair{rec.Name, rec.FRN})
		case EventRenameNew:
			news = append(news, pair{rec.Name, rec.FRN})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Replay 失败: %v", err)
	}

	var old, new *pair
	for i := range olds {
		if olds[i].name == "改名前.txt" {
			old = &olds[i]
		}
	}
	for i := range news {
		if news[i].name == "改名后.txt" {
			new = &news[i]
		}
	}
	if old == nil || new == nil {
		t.Fatalf("重命名事件缺失: olds=%+v news=%+v", olds, news)
	}
	if old.frn != new.frn {
		t.Fatalf("OLD/NEW 的 FRN 不同: %#x vs %#x（重命名配对失效）", old.frn, new.frn)
	}
}

// TestJournalTruncated 验收 ③：删除并重建 journal 后，旧游标读取必须上抛
// 专用错误类型（errors.Is(err, usn.ErrJournalEntryDeleted)）。
func TestJournalTruncated(t *testing.T) {
	r, dir := newTestReader(t)

	touchFiles(t, dir, "t-", 0, 3)
	waitForNextUsn(t, r, 3*time.Second)
	savedCursor, err := r.Query()
	if err != nil {
		t.Fatalf("Query 失败: %v", err)
	}

	// 人为截断：删除 journal（DeviceIoControl FSCTL_DELETE_USN_JOURNAL）。
	// 内核语义：DELETE 后卷处于 NOT_ACTIVE(1179)/DELETE_IN_PROGRESS(1178)，
	// 此时读旧游标必须得到 ERROR_JOURNAL_ENTRY_DELETED 语义错误——
	// 本实现把两类 Errno 统一翻译成 JournalEntryDeletedError（丢的范围不可知 → 全量对账）。
	if err := r.DeleteJournal(); err != nil {
		t.Fatalf("DeleteJournal 失败: %v", err)
	}
	_, err = r.ReadBatch(savedCursor.NextUsn - 1)
	if err == nil {
		t.Fatal("删除 journal 后读旧游标应报错")
	}
	var jde *JournalEntryDeletedError
	if !errors.As(err, &jde) {
		t.Fatalf("错误类型不符（应上抛 JournalEntryDeletedError）: %v", err)
	}
	if !errors.Is(err, ErrJournalEntryDeleted) {
		t.Fatal("errors.Is(ErrJournalEntryDeleted) 失败")
	}
	if jde.VolumePath != r.VolumePath() {
		t.Fatalf("错误上下文卷路径不符: %q vs %q", jde.VolumePath, r.VolumePath())
	}

	// 重建：EnsureJournal 语义（轮询等待 DELETE_IN_PROGRESS 结束），
	// 重建后新游标读取恢复正常（补偿流程的"回到正常路径"）。
	var r2 *Reader
	deadline := time.Now().Add(15 * time.Second)
	for {
		var rerr error
		r2, rerr = NewReader(r.VolumePath())
		if rerr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("journal 重建超时: %v", rerr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer func() { _ = r2.Close() }()
	fresh, err := r2.Query()
	if err != nil {
		t.Fatalf("重建后 Query 失败: %v", err)
	}
	if _, err := r2.ReadBatch(fresh.NextUsn); err != nil {
		t.Fatalf("重建后新游标读取应成功: %v", err)
	}
}

// TestCursorPersistRoundtrip：游标落库复用 sync_roots（UpdateUSNCursor + Get 回读），
// 不重复造 store 面（主理人指令：先 grep 复用）。
func TestCursorPersistRoundtrip(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	caps := model.Capability{DriveID: "mock", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "mock", "Mock", "1.0.0", caps); err != nil {
		t.Fatalf("UpsertDrive 失败: %v", err)
	}
	acc := &model.Account{ID: "acc-usn", DriveID: "mock", Alias: "usn-test"}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatalf("Create 失败: %v", err)
	}
	sr := &model.SyncRoot{
		ID: "sr-usn", AccountID: acc.ID, CloudRelPath: "", LocalPath: `C:\素材`,
		LocalPathLower: `c:\素材`, State: model.SyncRootActive,
	}
	if err := db.SyncRoots().Create(ctx, sr); err != nil {
		t.Fatalf("SyncRoot Create 失败: %v", err)
	}

	if err := db.SyncRoots().UpdateUSNCursor(ctx, sr.ID, 0xDEADBEEF, 123456, 999); err != nil {
		t.Fatalf("UpdateUSNCursor 失败: %v", err)
	}
	got, err := db.SyncRoots().Get(ctx, sr.ID)
	if err != nil {
		t.Fatalf("Get 失败: %v", err)
	}
	if got.USNJournalID != 0xDEADBEEF || got.USNCursor != 123456 || got.USNCursorAt != 999 {
		t.Fatalf("游标回读不符: journalID=%#x cursor=%d at=%d",
			got.USNJournalID, got.USNCursor, got.USNCursorAt)
	}
}
