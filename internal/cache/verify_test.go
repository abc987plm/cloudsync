// SPDX-License-Identifier: AGPL-3.0-or-later
// verify_test.go —— FR-47 缓存完整性校验作业的单元测试。
//
// 全部用真实 SQLite + 真实临时目录（不 mock 文件系统）：校验器的价值就在
// 「库里的索引」与「磁盘上的文件」对不上时能不能发现，用假 FS 测出来的绿灯
// 证明不了这件事。
package cache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// nowClock 是跟随真实时间的时钟（harness 的 FixedClock 是冻结的，ETA 恒为 0）。
type nowClock struct{}

func (nowClock) Now() time.Time { return time.Now() }

// seedVerifyRow 写一条待校验条目，返回 keyHash 与它声称的磁盘绝对路径。
// openHandles > 0 的条目应当被校验器跳过（可能正在被读）。
func seedVerifyRow(t *testing.T, h *harness, cloudID string, state model.CacheState,
	size int64, openHandles int, rel string) (string, string) {
	t.Helper()
	key := Key{AccountID: h.acctID, CloudID: cloudID, Version: "v1"}
	hash := key.Hash()
	if rel == "" {
		rel = PathFor(hash)
	}
	now := h.clock.Now().UnixMilli()
	e := &model.CacheEntry{
		KeyHash: hash, AccountID: h.acctID, CloudID: cloudID, Version: "v1",
		Size: size, State: state, StorePath: rel, BlockSize: model.DefaultBlockSize,
		BytesOnDisk: size, OpenHandles: openHandles,
		LastAccessAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := h.db.CacheEntries().Upsert(h.ctx, e); err != nil {
		t.Fatalf("seed verify row: %v", err)
	}
	return hash, AbsPath(h.root, rel)
}

// writeSized 在 path 上写 n 个字节（自动建父目录）。
func writeSized(t *testing.T, path string, n int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// waitVerify 轮询到作业进入终态（或超时失败）。
func waitVerify(t *testing.T, v *Verifier, jobID string, timeout time.Duration) *VerifySnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		snap, err := v.Progress(jobID)
		if err != nil {
			t.Fatalf("轮询进度失败: %v", err)
		}
		if snap.Phase != VerifyPhaseRunning {
			return snap
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("校验作业在 %.1fs 内未结束", timeout.Seconds())
	return nil
}

// newTestVerifier 构造一个关掉节流的校验器（测试要的是判定逻辑，不是限速）。
func newTestVerifier(h *harness) *Verifier {
	v := NewVerifier(h.db.CacheEntries(), h.mgr.Layout(), nowClock{})
	v.interval = 0
	return v
}

// TestVerifyQuickFindsMissingAndSizeMismatch 是 FR-47 的主用例：
// 一条好条目、一条文件被删、一条长度与索引不符。
//
// 断言三件事：好条目原封不动；坏条目 state 变 corrupt 且 bytes_on_disk 归零
// （否则 usedBytes 永远虚高）；磁盘上的坏文件被删掉。
func TestVerifyQuickFindsMissingAndSizeMismatch(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))

	goodKey, goodPath := seedVerifyRow(t, h, "good", model.CacheCached, 8, 0, "")
	writeSized(t, goodPath, 8)

	missingKey, missingPath := seedVerifyRow(t, h, "missing", model.CacheCached, 8, 0, "")
	// 故意不写文件。

	shortKey, shortPath := seedVerifyRow(t, h, "short", model.CacheCached, 8, 0, "")
	writeSized(t, shortPath, 3)

	v := newTestVerifier(h)
	snap, err := v.Start(context.Background(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if snap.Mode != VerifyModeQuick {
		t.Fatalf("缺省 mode = %q，期望 quick（契约 default）", snap.Mode)
	}
	if snap.JobID == "" {
		t.Fatal("jobId 为空")
	}
	done := waitVerify(t, v, snap.JobID, 5*time.Second)
	if done.Phase != VerifyPhaseDone {
		t.Fatalf("终态 = %q，期望 done", done.Phase)
	}
	if done.Checked != 3 || done.Inconsistent != 2 {
		t.Fatalf("checked/inconsistent = %d/%d，期望 3/2", done.Checked, done.Inconsistent)
	}
	if done.EtaMs != 0 {
		t.Fatalf("结束后 etaMs 应为 0，得到 %d", done.EtaMs)
	}

	g, err := h.db.CacheEntries().Get(h.ctx, goodKey)
	if err != nil {
		t.Fatalf("读好条目: %v", err)
	}
	if g.State != model.CacheCached {
		t.Fatalf("好条目被误判: state=%q", g.State)
	}
	if _, err := os.Stat(goodPath); err != nil {
		t.Fatalf("好条目的文件被删了: %v", err)
	}

	for _, c := range []struct {
		name string
		key  string
		path string
	}{{"文件缺失", missingKey, missingPath}, {"长度不符", shortKey, shortPath}} {
		e, err := h.db.CacheEntries().Get(h.ctx, c.key)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if e.State != model.CacheCorrupt {
			t.Fatalf("%s: state = %q，期望 corrupt", c.name, e.State)
		}
		if e.BytesOnDisk != 0 {
			t.Fatalf("%s: bytes_on_disk = %d，期望归零", c.name, e.BytesOnDisk)
		}
		if _, err := os.Stat(c.path); !os.IsNotExist(err) {
			t.Fatalf("%s: 坏文件未清理（stat err=%v）", c.name, err)
		}
	}
}

// TestVerifyPartialEmptyAndOversize 覆盖 partial 态的两条边界：
// 0 字节（没有可用内容）与超过总长（索引与实际互相矛盾）。
func TestVerifyPartialEmptyAndOversize(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	emptyKey, emptyPath := seedVerifyRow(t, h, "p-empty", model.CachePartial, 100, 0, "")
	writeSized(t, emptyPath, 0)
	overKey, overPath := seedVerifyRow(t, h, "p-over", model.CachePartial, 100, 0, "")
	writeSized(t, overPath, 120)
	// 合法的部分缓存：介于 (0, Size] 之间，必须放行。
	okKey, okPath := seedVerifyRow(t, h, "p-ok", model.CachePartial, 100, 0, "")
	writeSized(t, okPath, 40)

	v := newTestVerifier(h)
	snap, err := v.Start(context.Background(), VerifyModeQuick)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	done := waitVerify(t, v, snap.JobID, 5*time.Second)
	if done.Checked != 3 || done.Inconsistent != 2 {
		t.Fatalf("checked/inconsistent = %d/%d，期望 3/2", done.Checked, done.Inconsistent)
	}
	for _, key := range []string{emptyKey, overKey} {
		e, _ := h.db.CacheEntries().Get(h.ctx, key)
		if e.State != model.CacheCorrupt {
			t.Fatalf("partial 坏条目未被判死: %s → %q", key[:8], e.State)
		}
	}
	if e, _ := h.db.CacheEntries().Get(h.ctx, okKey); e.State != model.CachePartial {
		t.Fatalf("合法的部分缓存被误判: %q", e.State)
	}
}

// TestVerifySkipsOpenHandles 验证并发保护：正在被读的条目这一轮不校验，
// 也不计入 total（下一轮再来，而不是把它判成"文件缺失"跟读者抢）。
func TestVerifySkipsOpenHandles(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	seedVerifyRow(t, h, "busy", model.CacheCached, 8, 1, "") // 有打开的句柄
	key, path := seedVerifyRow(t, h, "idle", model.CacheCached, 8, 0, "")
	writeSized(t, path, 8)

	v := newTestVerifier(h)
	snap, err := v.Start(context.Background(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	done := waitVerify(t, v, snap.JobID, 5*time.Second)
	if done.Checked != 1 {
		t.Fatalf("checked = %d，期望 1（open_handles>0 的条目本轮跳过）", done.Checked)
	}
	if done.Inconsistent != 0 {
		t.Fatalf("扫出 %d 条不一致，期望 0", done.Inconsistent)
	}
	if e, _ := h.db.CacheEntries().Get(h.ctx, key); e.State != model.CacheCached {
		t.Fatalf("正常条目被改动: %q", e.State)
	}
}

// TestVerifyPaginationCoversEveryRowOnce 用 batch=2 强制翻 3 页，
// 断言键集分页不漏扫也不重扫（重扫会把同一条目判两次）。
func TestVerifyPaginationCoversEveryRowOnce(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	const n = 7
	for i := 0; i < n; i++ {
		_, p := seedVerifyRow(t, h, "pg"+string(rune('a'+i)), model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
	}
	v := newTestVerifier(h)
	v.batch = 2
	snap, err := v.Start(context.Background(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	done := waitVerify(t, v, snap.JobID, 5*time.Second)
	if done.Checked != n {
		t.Fatalf("checked = %d，期望 %d（漏扫或重扫）", done.Checked, n)
	}
	if done.Total != n {
		t.Fatalf("total = %d，期望 %d（首轮 COUNT 应给出总数）", done.Total, n)
	}
}

// TestVerifyBusyAndCancel 覆盖作业生命周期：单作业并发位、取消保留计数、
// 终态不能再取消（SYS_INVALID_STATE）、未知 jobId 404。
func TestVerifyBusyAndCancel(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	const n = 60
	for i := 0; i < n; i++ {
		_, p := seedVerifyRow(t, h, "cx"+string(rune('a'+i%26))+string(rune('0'+i/26)),
			model.CacheCached, 4, 0, "")
		writeSized(t, p, 4)
	}
	v := newTestVerifier(h)
	v.interval = 5 * time.Millisecond // 留出取消窗口
	snap, err := v.Start(context.Background(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// 单作业并发位：第二个 Start 必须 409 SYS_BUSY。
	if _, err := v.Start(context.Background(), "full"); err == nil {
		t.Fatal("并发启动第二个作业应失败")
	} else if code := codeOf(t, err); code != model.CodeSysBusy {
		t.Fatalf("并发启动错误码 = %v，期望 SYS_BUSY", code)
	}

	canceled, err := v.Cancel(snap.JobID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if canceled.Phase != VerifyPhaseCanceled {
		t.Fatalf("phase = %q，期望 canceled", canceled.Phase)
	}
	if canceled.Checked >= n {
		t.Fatalf("取消前已扫完 %d 条，用例没测到「取消」语义", canceled.Checked)
	}
	// 取消后计数冻结：再查两次必须完全一致。
	after1, _ := v.Progress(snap.JobID)
	time.Sleep(20 * time.Millisecond)
	after2, _ := v.Progress(snap.JobID)
	if after1.Checked != after2.Checked || after1.Inconsistent != after2.Inconsistent {
		t.Fatalf("取消后计数仍在变化: %d → %d", after1.Checked, after2.Checked)
	}
	if after2.Phase != VerifyPhaseCanceled {
		t.Fatalf("取消后 phase = %q", after2.Phase)
	}
	// 终态不能取消。
	if _, err := v.Cancel(snap.JobID); err == nil {
		t.Fatal("取消已结束的作业应失败")
	} else if code := codeOf(t, err); code != model.CodeSysInvalidState {
		t.Fatalf("重复取消错误码 = %v，期望 SYS_INVALID_STATE", code)
	}
	// 取消后并发位释放，可以再起一个作业。
	if _, err := v.Start(context.Background(), ""); err != nil {
		t.Fatalf("取消后应能重新启动: %v", err)
	}

	if _, err := v.Progress("vf-does-not-exist"); err == nil {
		t.Fatal("未知 jobId 应 404")
	} else if code := codeOf(t, err); code != model.CodeCloudNotFound {
		t.Fatalf("未知 jobId 错误码 = %v，期望 CLOUD_NOT_FOUND（契约 404）", code)
	}
	if _, err := v.Cancel("vf-does-not-exist"); err == nil {
		t.Fatal("取消未知 jobId 应失败")
	}
}

// TestVerifyModeValidation 锁定 mode 的字面量：大小写不做兼容，
// 否则客户端发 "Full" 会静默跑成 quick 或 400，两种都比"明确拒绝"差。
func TestVerifyModeValidation(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	v := newTestVerifier(h)
	for _, bad := range []string{"Full", "QUICK", "deep", "1"} {
		if _, err := v.Start(context.Background(), bad); err == nil {
			t.Fatalf("mode=%q 应被拒绝", bad)
		} else if code := codeOf(t, err); code != model.CodeParamInvalid {
			t.Fatalf("mode=%q 错误码 = %v，期望 PARAM_INVALID", bad, code)
		}
	}
	snap, err := v.Start(context.Background(), VerifyModeFull)
	if err != nil {
		t.Fatalf("full 模式启动失败: %v", err)
	}
	if snap.Mode != VerifyModeFull {
		t.Fatalf("mode = %q，期望 full", snap.Mode)
	}
	if done := waitVerify(t, v, snap.JobID, 5*time.Second); done.Phase != VerifyPhaseDone {
		t.Fatalf("空缓存下的 full 校验终态 = %q", done.Phase)
	}
}

// TestVerifyFullReadsWholeFile 是 full 模式的正面用例：
// 内容完整时必须一条都不判死（避免"全量读一遍"被实现成"读一遍就报坏"）。
func TestVerifyFullReadsWholeFile(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	_, p1 := seedVerifyRow(t, h, "full-a", model.CacheCached, 1024, 0, "")
	writeSized(t, p1, 1024)
	// 绝对路径形态（hydrate 写库的就是绝对路径）：两种形态都要认。
	abs := filepath.Join(h.root, "objects", "abs", "absolute.data")
	writeSized(t, abs, 64)
	seedVerifyRow(t, h, "full-b", model.CacheCached, 64, 0, abs)

	v := newTestVerifier(h)
	snap, err := v.Start(context.Background(), VerifyModeFull)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	done := waitVerify(t, v, snap.JobID, 5*time.Second)
	if done.Checked != 2 || done.Inconsistent != 0 {
		t.Fatalf("checked/inconsistent = %d/%d，期望 2/0", done.Checked, done.Inconsistent)
	}
}

// TestVerifyNotBuilt 未装配时必须给可判定的 SYS_NOT_BUILT（不能 panic、不能 404）。
func TestVerifyNotBuilt(t *testing.T) {
	v := NewVerifier(nil, nil, nil)
	if _, err := v.Start(context.Background(), ""); err == nil {
		t.Fatal("未装配时应返回错误")
	} else if code := codeOf(t, err); code != model.CodeSysNotBuilt {
		t.Fatalf("错误码 = %v，期望 SYS_NOT_BUILT", code)
	}
}

// TestVerifyAdvanceFrozenAfterCancel 直接打内部计数守卫：作业一旦不是 running，
// 进度就只读。
//
// 为什么不靠 Cancel 的行为测试来覆盖：取消与"最后一条刚好处理完"之间的窗口
// 在外部无法稳定复现（模型变异验证时这条守卫被证明可被删掉而不红）。而这个窗口
// 一旦漏掉，DELETE 返回的 checked 会和紧接着 GET 到的值对不上——UI 上就是
// "点了取消，进度条又自己跳了 1%"。
func TestVerifyAdvanceFrozenAfterCancel(t *testing.T) {
	v := NewVerifier(nil, nil, nil)
	running := &verifyJob{id: "vf-run", phase: VerifyPhaseRunning}
	v.advance(running, false)
	v.advance(running, true)
	if running.checked != 2 || running.inconsistent != 1 {
		t.Fatalf("running 态计数 = %d/%d，期望 2/1", running.checked, running.inconsistent)
	}
	for _, phase := range []string{VerifyPhaseCanceled, VerifyPhaseDone, VerifyPhaseFailed} {
		j := &verifyJob{id: "vf-" + phase, phase: phase}
		v.advance(j, true)
		if j.checked != 0 || j.inconsistent != 0 {
			t.Fatalf("%s 态仍在计数: %d/%d", phase, j.checked, j.inconsistent)
		}
	}
}

// TestVerifyHundredCorruptWithinBudget 复刻 SDD §15 T-30 判据③：
// 「人为删 100 个缓存文件 → 校验后 5 分钟内全部纠正」。
//
// 这里用**真实节流**（10ms/条）跑，不关 interval：判据里那个"5 分钟"是节流后的
// 预算，关掉节流测出来的耗时证明不了它。100 条 × 10ms ≈ 1s，余量 300 倍。
func TestVerifyHundredCorruptWithinBudget(t *testing.T) {
	h := newHarness(t, DefaultConfig(), time.UnixMilli(1_700_000_000_000))
	const n = 100
	keys := make([]string, 0, n)
	for i := 0; i < n; i++ {
		key, _ := seedVerifyRow(t, h, fmt.Sprintf("bulk-%03d", i), model.CacheCached, 16, 0, "")
		keys = append(keys, key) // 故意一个文件都不写：等价于"全被删了"
	}
	v := NewVerifier(h.db.CacheEntries(), h.mgr.Layout(), nowClock{}) // 保留 10ms 节流
	start := time.Now()
	snap, err := v.Start(context.Background(), "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	done := waitVerify(t, v, snap.JobID, 60*time.Second)
	elapsed := time.Since(start)
	if done.Phase != VerifyPhaseDone || done.Inconsistent != n {
		t.Fatalf("phase/inconsistent = %s/%d，期望 done/%d", done.Phase, done.Inconsistent, n)
	}
	if elapsed > 5*time.Minute {
		t.Fatalf("100 条校验耗时 %v，超出 T-30 判据③ 的 5 分钟预算", elapsed)
	}
	for _, key := range keys {
		e, err := h.db.CacheEntries().Get(h.ctx, key)
		if err != nil {
			t.Fatalf("读回条目失败: %v", err)
		}
		if e.State != model.CacheCorrupt {
			t.Fatalf("条目 %s 未被纠正，state=%q", key[:8], e.State)
		}
	}
	t.Logf("T-30③ 工程侧：100 条损坏条目全部纠正，耗时 %v（预算 5min）", elapsed.Round(time.Millisecond))
}

// codeOf 取错误里的业务码（非 AppError 一律返回空串）。
func codeOf(t *testing.T, err error) model.Code {
	t.Helper()
	ae, ok := model.AsAppError(err)
	if !ok {
		t.Fatalf("错误不是 AppError: %v", err)
	}
	return ae.Code
}
