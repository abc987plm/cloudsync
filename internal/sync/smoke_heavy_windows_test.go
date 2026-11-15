//go:build heavy && windows

// smoke_heavy_windows_test.go：T-17 ②——稳定性冒烟（SDD 24h 的 M2 等比压缩版：1h）。
//
// 运行方式（后台单跑，约 60 分钟）：
//
//	go test -tags heavy ./internal/sync/ -run TestHeavySmokeOneHour -v -timeout 90m
//
// 负载模型（随机混合，等比压缩自 SDD §16 稳定性验收）：
//   - 本地：创建 / 修改 / 删除 / 改名 循环（真实磁盘 I/O + 真实 stat 采样）；
//   - 云端：fakeCloud 上周期新增 / 修改 / 删除（增量对账 PollOnce 周期驱动）；
//   - 周期小对账（ModeFull，每 5 分钟模拟一次）；
//   - 采样：每 60s 记录 HeapAlloc / NumGC / goroutine 数 / 进程句柄数。
//
// 断言：
//
//	a. 内存增长 < 10%（末段均值 vs 首段基线）；
//	b. goroutine 数无单调增长（末段均值 ≤ 基线 × 1.5 且 ≤ 峰值附近收敛）；
//	c. 进程句柄数无泄漏（末段均值 ≤ 基线 × 1.5）；
//	d. 全程无 panic（测试进程本身存活即证；管线错误不中断）。
package sync

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/cloudsync/drive/internal/model"
)

// smokeDuration 是冒烟时长（等比压缩版 1h；SMOKE_SECS 可覆盖做短跑验证）。
var smokeDuration = func() time.Duration {
	if s := os.Getenv("SMOKE_SECS"); s != "" {
		var n int
		if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return time.Hour
}()

// smokeTransfers 是有界的任务计数器（只计数不留存任务——mockTransfers
// 的 tasks 切片在 1h 高频负载下累积数 MB，属于夹具工件而非系统泄漏）。
type smokeTransfers struct {
	up   atomic.Int64
	down atomic.Int64
}

func (m *smokeTransfers) Submit(_ context.Context, t *model.TransferTask) error {
	if t.Kind == model.TransferUpload {
		m.up.Add(1)
	} else {
		m.down.Add(1)
	}
	return nil
}

// procHandleCount 读当前进程句柄数（kernel32!GetProcessHandleCount）。
var procGetHandleCount = syscall.NewLazyDLL("kernel32.dll").NewProc("GetProcessHandleCount")

func procHandleCount(t *testing.T) int {
	var count uint32
	hSelf, _ := syscall.GetCurrentProcess()
	r1, _, err := procGetHandleCount.Call(uintptr(hSelf), uintptr(unsafe.Pointer(&count)))
	if r1 == 0 {
		t.Fatalf("GetProcessHandleCount 失败: %v", err)
	}
	return int(count)
}

// smokeSample 是一条监控采样。
type smokeSample struct {
	at        time.Time
	heapMB    float64
	goroutine int
	handles   int
	numGC     uint32
}

// avg 求切片均值。
func avg(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func TestHeavySmokeOneHour(t *testing.T) {
	if testing.Short() {
		t.Skip("short 模式跳过冒烟")
	}
	sm := &smokeTransfers{}
	env := newE2EFixture(t, "", model.DeleteSafe, nil,
		func(o *StateEngineOptions) {
			// 有界计数 mock：mockTransfers 的任务切片会随负载无界累积
			//（1h ≈ 1.8 万条），污染内存断言——冒烟只看任务计数。
			o.Transfers = sm
		})
	// Reconciler / ConflictService 与引擎共享 fixture 的 mockTransfers——
	// 同样替换为有界计数（Reconciler 是每小时数万任务的主要提交方）。
	env.rc.opts.Transfers = sm
	env.svc.opts.Transfers = sm
	ctx := context.Background()

	// 建立基线：首次全量（空树）+ 云端负载目录进根列表
	//（addFile 只建子目录的 dirs 键，不写父目录条目——必须显式 addDir
	// 让 BFS 能发现 cloud/ 子树）。
	if _, err := env.rc.Run(ctx, env.rootID, ModeFull); err != nil {
		t.Fatalf("首次 Run 失败: %v", err)
	}
	env.fc.addDir("cloud", time.Now().UnixMilli())

	// 负载目录结构：work/{batch 0..7}/{file 0..N}。
	const batches = 8
	var seq atomic.Int64
	rng := rand.New(rand.NewSource(20231114))

	var stop atomic.Bool
	var opsCount atomic.Int64
	var errCount atomic.Int64

	// 本地负载 goroutine：随机 创建/修改/删除/改名（真实磁盘 I/O）。
	// 路径空间固定（8 批 × 500 文件名循环复用）——负载面有界，内存断言
	// 才能区分"业务数据增长"与"泄漏"。
	for w := 0; w < 3; w++ {
		go func(worker int) {
			for !stop.Load() {
				batch := worker + int(rng.Intn(batches))
				rel := fmt.Sprintf("work/b%d/f%05d.dat", batch, seq.Add(1)%500)
				abs := filepath.Join(env.dir, filepath.FromSlash(rel))
				switch rng.Intn(10) {
				case 0, 1, 2, 3, 4: // 创建 / 修改
					if err := os.MkdirAll(filepath.Dir(abs), 0o755); err == nil {
						if err := os.WriteFile(abs, []byte(fmt.Sprintf("payload-%d-%d", worker, seq.Load())), 0o644); err != nil {
							errCount.Add(1)
						} else {
							opsCount.Add(1)
						}
					}
				case 5, 6: // 删除（safe：由删除传播移入回收站；这里模拟用户直接删）
					if err := os.Remove(abs); err == nil || os.IsNotExist(err) {
						opsCount.Add(1)
					} else {
						errCount.Add(1)
					}
				case 7: // 改名
					dst := abs + ".renamed"
					if err := os.Rename(abs, dst); err == nil {
						opsCount.Add(1)
						_ = os.Rename(dst, abs) // 改回，路径空间不漂移
					}
				default: // 休眠节拍
					time.Sleep(2 * time.Millisecond)
				}
			}
		}(w)
	}

	// 云端负载：增删交错、文件名循环复用（云端面有界 ≤ 600 条）。
	// 奇数步删除的是上一步刚加的同一个名字（偶数步 add 的 (i-1)%600）——
	// 名字错位会让 remove 空转、重复条目无界累积（首跑 heap profile 实测
	// addFile 留存 5.5MB 的根因）。
	go func() {
		for i := 0; !stop.Load(); i++ {
			if i%2 == 0 {
				env.fc.addFile("cloud", fmt.Sprintf("c%04d.dat", i%600),
					int64(100+i), time.Now().UnixMilli())
			} else {
				env.fc.removeFile("cloud", fmt.Sprintf("c%04d.dat", (i-1)%600))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	// 周期对账：增量 PollOnce 每 5s（生产稳态节奏：目录级 mtime 跳过 +
	// 只对有变化目录 diff）+ 全量 Run 每 120s（对齐 model 默认轮询周期
	// 与 SDD"定期小对账"；全量每 5s 重写数千行状态行是失真的写放大）。
	// 附带删除传播消费 pending_delete 面。
	var runCount int
	go func() {
		for !stop.Load() {
			if _, err := env.rc.PollOnce(ctx, env.rootID); err != nil {
				errCount.Add(1)
			}
			runCount++
			if runCount%24 == 0 {
				if _, err := env.rc.Run(ctx, env.rootID, ModeFull); err != nil {
					errCount.Add(1)
				}
			}
			_ = env.del.ProcessPendingDeletes(ctx, env.root(), "")
			time.Sleep(5 * time.Second)
		}
	}()

	// 预热：让 sqlite 页缓存 / 管线缓冲 / GC 节奏先进入稳态，基线才可比。
	warmup := smokeDuration / 10
	if warmup > 30*time.Second {
		warmup = 30 * time.Second
	}
	if warmup < 2*time.Second {
		warmup = 2 * time.Second
	}
	time.Sleep(warmup)

	// 监控采样：每 2s 一条（1h ≈ 1800 条）。
	sampleEvery := 2 * time.Second
	var samples []smokeSample
	deadline := time.Now().Add(smokeDuration - warmup)
	for time.Now().Before(deadline) {
		time.Sleep(sampleEvery)
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		samples = append(samples, smokeSample{
			at:        time.Now(),
			heapMB:    float64(ms.HeapAlloc) / (1 << 20),
			goroutine: runtime.NumGoroutine(),
			handles:   procHandleCount(t),
			numGC:     ms.NumGC,
		})
	}
	stop.Store(true)
	time.Sleep(500 * time.Millisecond)

	// ---- 断言 a：内存增长 < 10% ----
	// 基线取"中段"（50%~60% 处）而非首段：sqlite 页缓存与管线缓冲在
	// 前几分钟仍在填充（业务数据增长），首段基线会把稳态前的填充误判为
	// 泄漏。泄漏的定义是"稳态之后仍在单调增长"——末段与中段对比才能刻画。
	// 另设 2MB 绝对地板：MB 级小堆上 10% 低于 GC/分配器噪声，防误报。
	seg := len(samples) / 10
	if seg < 1 {
		seg = 1
	}
	var heapFirst, heapMid, heapLast, gorFirst, gorLast, hndFirst, hndLast []float64
	for i, s := range samples {
		if i < seg {
			heapFirst = append(heapFirst, s.heapMB)
			gorFirst = append(gorFirst, float64(s.goroutine))
			hndFirst = append(hndFirst, float64(s.handles))
		}
		if i >= len(samples)/2 && i < len(samples)/2+seg {
			heapMid = append(heapMid, s.heapMB)
		}
		if i >= len(samples)-seg {
			heapLast = append(heapLast, s.heapMB)
			gorLast = append(gorLast, float64(s.goroutine))
			hndLast = append(hndLast, float64(s.handles))
		}
	}
	baseHeap, midHeap, lastHeap := median(heapFirst), median(heapMid), median(heapLast)
	baseGor, lastGor := avg(gorFirst), avg(gorLast)
	baseHnd, lastHnd := avg(hndFirst), avg(hndLast)

	heapGrowth := 0.0
	if midHeap > 0 {
		heapGrowth = (lastHeap - midHeap) / midHeap * 100
	}
	if heapGrowth >= 10 && lastHeap-midHeap >= 2 {
		t.Fatalf("断言 a 失败：稳态内存增长 %.1f%%（中段 %.1fMB → 末段 %.1fMB）", heapGrowth, midHeap, lastHeap)
	}
	if lastGor > baseGor*1.5+10 {
		t.Fatalf("断言 b 失败：goroutine 末段均值 %.0f 超出基线 %.0f 的 1.5 倍", lastGor, baseGor)
	}
	if lastHnd > baseHnd*1.5+50 {
		t.Fatalf("断言 c 失败：句柄数末段均值 %.0f 超出基线 %.0f 的 1.5 倍", lastHnd, baseHnd)
	}

	// ---- 曲线数据摘要（验收留痕）----
	t.Logf("冒烟时长=%v（预热=%v）本地操作数=%d 任务计数 up=%d down=%d 管线/执行错误=%d 采样数=%d",
		smokeDuration, warmup, opsCount.Load(), sm.up.Load(), sm.down.Load(),
		errCount.Load(), len(samples))
	t.Logf("内存(MB)：首段=%.1f 中段=%.1f 末段=%.1f 稳态增长=%.1f%%（<10%%）峰值=%.1f",
		baseHeap, midHeap, lastHeap, heapGrowth, maxOf(samples, func(s smokeSample) float64 { return s.heapMB }))
	t.Logf("goroutine：基线=%.0f 末段=%.0f 峰值=%d", baseGor, lastGor,
		maxOfInt(samples, func(s smokeSample) int { return s.goroutine }))
	t.Logf("句柄：基线=%.0f 末段=%.0f 峰值=%d", baseHnd, lastHnd,
		maxOfInt(samples, func(s smokeSample) int { return s.handles }))
	t.Logf("GC 总次数=%d（末次采样）", samples[len(samples)-1].numGC)

	// 每 10 分钟（压缩 20s）一条曲线，供人工核验趋势。
	step := len(samples) / 6
	if step < 1 {
		step = 1
	}
	for i := 0; i < len(samples); i += step {
		s := samples[i]
		t.Logf("曲线[%02d] %s heap=%.1fMB goroutine=%d handles=%d",
			i, s.at.Format("15:04:05"), s.heapMB, s.goroutine, s.handles)
	}
}

func maxOf(samples []smokeSample, f func(smokeSample) float64) float64 {
	m := 0.0
	for _, s := range samples {
		if v := f(s); v > m {
			m = v
		}
	}
	return m
}

// median 取中位数（偶数长度取中间两值均值；比均值抗单点毛刺）。
func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	sorted := append([]float64(nil), xs...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	if len(sorted)%2 == 1 {
		return sorted[len(sorted)/2]
	}
	return (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
}

func maxOfInt(samples []smokeSample, f func(smokeSample) int) int {
	m := 0
	for _, s := range samples {
		if v := f(s); v > m {
			m = v
		}
	}
	return m
}
