//go:build longrun && windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// t22_longrun_windows_test.go —— T-22 ⑦ 的 24h 句柄长稳验收（自动化）。
//
// 判据（SDD §15 T-22 ⑦）：挂载 8 个盘 24h，句柄增长 < 100。
// 此前这条只有「8 卷并发 0.26s 就绪」的半条自动化，24h 时长部分一直挂 🔧。
//
// 为什么单独一个 build tag（longrun）：
//   - 默认 `go test ./...` 必须保持 5 分钟内跑完，24h 测试混进去会把 CI 挂死；
//   - 也不该用 t.Skip 门控——那样每次全量跑都会留下一条 SKIP，容易被误读成"已执行但跳过"。
//
// 运行方式（前台短跑验证夹具，再后台跑满 24h）：
//
//	# 1) 3 分钟预飞：验证挂载/采样/CSV/断言链路都通（务必先做）
//	$env:T22_HOURS="0.05"; $env:T22_SAMPLE_SECS="15"
//	go test -tags longrun ./internal/fs/winfsp/ -run TestT22_LongRun8Volumes -v -timeout 30m
//
//	# 2) 正式 24h
//	go test -tags longrun ./internal/fs/winfsp/ -run TestT22_LongRun8Volumes -v -timeout 26h
//
// 两个环境变量：
//
//	T22_HOURS      总时长（小时，可小数），默认 24
//	T22_SAMPLE_SECS 采样间隔（秒），默认 300（5 分钟 → 24h 约 288 个采样点）
//
// 数据落盘：dist/t22-7-handles-<起始时间>.csv，**每条采样立刻 flush+Sync**。
// 这样即使进程中途被杀（会话退出、误关机），已跑出的曲线仍在盘上，可据此判断
// "跑到第几小时没涨"而不是被迫从零重跑。
//
// 断言（全部通过才算 ⑦ 闭环）：
//
//	a. 句柄增长 < 100（判据原文）：末段中位数 − 预热后基线中位数 < 100；
//	b. 8 个卷全程存活：没有任何一次 readdir 失败（本地 mock 驱动，断网不影响）；
//	c. 卷间不串数据：结束时每个卷仍只看到自己的那个文件；
//	d. goroutine 无单调增长：末段中位数 ≤ 基线 + 50（辅助项，非判据）。
package winfsp

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/cloudsync/drive/internal/driver/mock"
)

// t22ProcGetHandleCount 是 kernel32!GetProcessHandleCount。
//
// 与 internal/sync/smoke_heavy_windows_test.go 的同名实现刻意重复：那个在
// package sync 里且带 heavy tag，跨包不可见；为一个 syscall 去开导出接口不值。
var t22ProcGetHandleCount = syscall.NewLazyDLL("kernel32.dll").NewProc("GetProcessHandleCount")

// t22HandleCount 返回当前进程的句柄数。返回 error 而不是直接 t.Fatalf：
// 24h 跑动中偶发一次 syscall 失败不该让整轮作废，采样层记录后跳过即可。
func t22HandleCount() (int, error) {
	var count uint32
	hSelf, _ := syscall.GetCurrentProcess()
	r1, _, err := t22ProcGetHandleCount.Call(uintptr(hSelf), uintptr(unsafe.Pointer(&count)))
	if r1 == 0 {
		return 0, fmt.Errorf("GetProcessHandleCount 失败: %w", err)
	}
	return int(count), nil
}

// t22EnvFloat 读浮点环境变量，缺省或非法时返回 def。
func t22EnvFloat(name string, def float64) float64 {
	s := os.Getenv(name)
	if s == "" {
		return def
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// t22EnvInt 读整数环境变量，缺省或非法时返回 def。
func t22EnvInt(name string, def int) int {
	s := os.Getenv(name)
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// t22MedianFloat 求中位数（对切片做拷贝，不改入参）。
func t22MedianFloat(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]float64(nil), xs...)
	for i := 1; i < len(cp); i++ {
		for j := i; j > 0 && cp[j] < cp[j-1]; j-- {
			cp[j], cp[j-1] = cp[j-1], cp[j]
		}
	}
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

// t22Vol 是一个参与长稳的卷。
type t22Vol struct {
	letter string
	file   string
	host   *Host
	errCh  chan error
}

func (v *t22Vol) root() string { return v.letter + ":\\" }

// t22RepoDist 返回仓库根下 dist/ 的绝对路径，并确保目录存在。
//
// 不能直接用相对路径 "dist"：`go test` 的工作目录是**包目录**
// （internal/fs/winfsp），相对路径会把曲线写进 internal/fs/winfsp/dist/，
// 与文档里写的 dist/ 不是同一个地方（第一版就踩了这个，曲线跑到了包目录里）。
func t22RepoDist(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatalf("定位当前源文件失败（runtime.Caller 返回 !ok），无法确定仓库根")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	dir := filepath.Join(root, "dist")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建 %s 失败: %v", dir, err)
	}
	return dir
}

// TestT22_LongRun8Volumes 是 T-22 ⑦ 的 24h 句柄长稳验收。
func TestT22_LongRun8Volumes(t *testing.T) {
	if !IsAvailable() {
		t.Fatalf("当前构建不含挂载能力（IsAvailable=false），长稳测试无从执行")
	}

	hours := t22EnvFloat("T22_HOURS", 24)
	sampleSecs := t22EnvInt("T22_SAMPLE_SECS", 300)
	total := time.Duration(hours * float64(time.Hour))
	interval := time.Duration(sampleSecs) * time.Second

	const want = 8
	letters := freeDriveLetters(t, want)
	if len(letters) < want {
		t.Fatalf("只有 %d 个空闲盘符，不足以做 %d 盘长稳（先释放盘符再跑）", len(letters), want)
	}

	// CSV 落盘：dist/ 已在 .gitignore 里，曲线数据不进版本库。
	csvPath := filepath.Join(t22RepoDist(t),
		fmt.Sprintf("t22-7-handles-%s.csv", time.Now().Format("20060102-150405")))
	f, err := os.Create(csvPath)
	if err != nil {
		t.Fatalf("创建 CSV 失败: %v", err)
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if err := w.Write([]string{
		"at", "elapsed_min", "handles", "goroutines", "heap_mb", "num_gc",
		"readdir_ok", "readdir_err",
	}); err != nil {
		t.Fatalf("写 CSV 表头失败: %v", err)
	}
	w.Flush()
	_ = f.Sync()

	t.Logf("T-22 ⑦ 长稳启动：%d 个卷，总时长 %v，采样间隔 %v，曲线 %s",
		want, total, interval, csvPath)

	// ---- 挂载 8 个卷（每个卷独立 Provider，用于验证卷间不串数据）----
	vols := make([]*t22Vol, 0, want)
	unmountAll := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for _, v := range vols {
			if uErr := v.host.Unmount(ctx); uErr != nil {
				t.Logf("清理卸载失败（盘符 %s 可能残留，需手工 fsptool unmount）: %v", v.letter, uErr)
			}
			select {
			case <-v.errCh:
			case <-time.After(10 * time.Second):
				t.Logf("盘符 %s 的 FUSE 循环未退出", v.letter)
			}
		}
	}

	for i, letter := range letters {
		file := fmt.Sprintf("vol-%s.bin", letter)
		p := &Provider{opt: ProviderOptions{
			Driver: mock.New(mock.Options{InitialFiles: []mock.SeedFile{
				{Path: file, Size: int64(1024 + i)},
			}}),
			ReadOnly: true,
		}}
		h, hErr := NewHost(HostOptions{
			DriveLetter: letter, VolumeLabel: "cloudsync-t22-longrun-" + letter,
			ReadOnly: true, Provider: p,
		})
		if hErr != nil {
			unmountAll()
			t.Fatalf("第 %d 个卷（%s）NewHost 失败: %v", i, letter, hErr)
		}
		v := &t22Vol{letter: letter, file: file, host: h, errCh: make(chan error, 1)}
		vols = append(vols, v)
		hv := h
		go func() { v.errCh <- hv.Mount(context.Background()) }()
	}

	// 等 8 个卷全部就绪（WinFsp 挂载是异步的）。
	readyDeadline := time.Now().Add(60 * time.Second)
	for _, v := range vols {
		for {
			if time.Now().After(readyDeadline) {
				unmountAll()
				t.Fatalf("盘符 %s 在 60s 内未就绪", v.letter)
			}
			select {
			case mErr := <-v.errCh:
				unmountAll()
				t.Fatalf("盘符 %s 挂载失败: %v", v.letter, mErr)
			default:
			}
			if _, rErr := os.ReadDir(v.root()); rErr == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	t.Logf("8 个卷全部就绪：%v", letters)

	// 就绪后一定会有一次「建立句柄」的台阶（8 个卷各自的目录句柄、WinFsp 内部
	// 连接等）。所以基线必须在预热之后取，否则 24h 的"增长"里会混进这批固定开销。
	warmup := interval
	if warmup > 2*time.Minute {
		warmup = 2 * time.Minute
	}
	t.Logf("预热 %v 后取基线（过滤 8 卷就绪的固定句柄台阶）", warmup)
	time.Sleep(warmup)

	// ---- 采样循环 ----
	type t22Sample struct {
		handles, goroutines int
		heapMB              float64
		readdirErr          int
	}
	var (
		samples        []t22Sample
		allReaddirErrs int64
		start          = time.Now()
		deadline       = start.Add(total)
	)
	for {
		now := time.Now()
		if !now.Before(deadline) {
			break
		}

		// 每个卷做一次 readdir：这是 24h 里唯一会反复打开/关闭目录句柄的动作，
		// 句柄泄漏最可能就藏在这条路径上。只读列目录，不触发 Open/Read
		// （内容面需要 Cache 装配，本测试用结构体字面量构造 Provider，Cache 为 nil）。
		rdErr := 0
		for _, v := range vols {
			if _, rErr := os.ReadDir(v.root()); rErr != nil {
				rdErr++
			}
		}

		handles, hErr := t22HandleCount()
		if hErr != nil {
			t.Logf("第 %v 采样读句柄失败，跳过本条: %v", time.Since(start).Round(time.Second), hErr)
			time.Sleep(interval)
			continue
		}
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)

		s := t22Sample{
			handles: handles, goroutines: runtime.NumGoroutine(),
			heapMB: float64(ms.HeapAlloc) / (1 << 20), readdirErr: rdErr,
		}
		samples = append(samples, s)
		allReaddirErrs += int64(rdErr)

		// 立刻落盘：中途被杀也不丢已跑出的曲线。
		if err := w.Write([]string{
			time.Now().Format(time.RFC3339),
			strconv.FormatFloat(time.Since(start).Minutes(), 'f', 1, 64),
			strconv.Itoa(handles), strconv.Itoa(s.goroutines),
			strconv.FormatFloat(s.heapMB, 'f', 2, 64),
			strconv.FormatUint(uint64(ms.NumGC), 10),
			strconv.Itoa(len(vols) - rdErr), strconv.Itoa(rdErr),
		}); err != nil {
			t.Logf("写 CSV 失败（不中断长稳）: %v", err)
		}
		w.Flush()
		_ = f.Sync()

		t.Logf("[%6.1f 分钟] 句柄=%d goroutine=%d 堆=%.1fMB readdir失败=%d",
			time.Since(start).Minutes(), handles, s.goroutines, s.heapMB, rdErr)

		// 分段睡，避免一次睡过头导致超时窗口拉长。
		slept := time.Duration(0)
		for slept < interval && time.Now().Before(deadline) {
			step := 5 * time.Second
			if interval-slept < step {
				step = interval - slept
			}
			time.Sleep(step)
			slept += step
		}
	}

	if len(samples) == 0 {
		unmountAll()
		t.Fatalf("一个采样点都没拿到（总时长 %v 短于采样间隔 %v？）", total, interval)
	}

	// ---- 断言 a：句柄增长 < 100 ----
	// 基线取前 3 个采样点的中位数；末段取后 3 个。用中位数是为了压掉单点噪声
	// （GC 时机、WinFsp 内部连接抖动都会让单点偏 1~3 个句柄）。
	head := samples[:min(3, len(samples))]
	tail := samples[max(0, len(samples)-3):]
	baseH, lastH := 0.0, 0.0
	for _, s := range head {
		baseH += float64(s.handles)
	}
	for _, s := range tail {
		lastH += float64(s.handles)
	}
	baseH /= float64(len(head))
	lastH /= float64(len(tail))

	peakH := 0
	for _, s := range samples {
		if s.handles > peakH {
			peakH = s.handles
		}
	}
	growth := lastH - baseH

	t.Logf("采样点数=%d 实际时长=%.1f 小时", len(samples), time.Since(start).Hours())
	t.Logf("句柄：基线=%.0f 末段=%.0f 增长=%.0f（判据 < 100）峰值=%d",
		baseH, lastH, growth, peakH)

	if growth >= 100 {
		unmountAll()
		t.Fatalf("断言 a 失败：%v 内句柄增长 %.0f ≥ 100（基线 %.0f → 末段 %.0f，峰值 %d）",
			total, growth, baseH, lastH, peakH)
	}

	// ---- 断言 b：8 个卷全程存活 ----
	if allReaddirErrs > 0 {
		unmountAll()
		t.Fatalf("断言 b 失败：长稳期间 readdir 累计失败 %d 次（本地 mock 驱动不应失败）", allReaddirErrs)
	}

	// ---- 断言 d：goroutine 无单调增长（辅助项）----
	baseG, lastG := 0.0, 0.0
	for _, s := range head {
		baseG += float64(s.goroutines)
	}
	for _, s := range tail {
		lastG += float64(s.goroutines)
	}
	baseG /= float64(len(head))
	lastG /= float64(len(tail))
	t.Logf("goroutine：基线=%.0f 末段=%.0f", baseG, lastG)
	if lastG > baseG+50 {
		unmountAll()
		t.Fatalf("断言 d 失败：goroutine 从 %.0f 长到 %.0f，超出基线 +50", baseG, lastG)
	}

	// ---- 断言 c：卷间不串数据，然后干净卸载 ----
	for _, v := range vols {
		ents, rErr := os.ReadDir(v.root())
		if rErr != nil {
			unmountAll()
			t.Fatalf("长稳结束时列举 %s 失败: %v", v.letter, rErr)
		}
		if len(ents) != 1 || ents[0].Name() != v.file {
			unmountAll()
			t.Fatalf("断言 c 失败：盘符 %s 看到 %v，期望只有 %q（卷间串数据）",
				v.letter, names(ents), v.file)
		}
	}

	unmountAll()
	for _, v := range vols {
		if _, sErr := os.Stat(v.root()); sErr == nil {
			t.Errorf("卸载后盘符 %s 仍可访问（悬挂卷）", v.letter)
		}
	}

	t.Logf("T-22 ⑦ 通过：%d 个卷、%.1f 小时、句柄增长 %.0f < 100，曲线见 %s",
		want, time.Since(start).Hours(), growth, csvPath)
}
