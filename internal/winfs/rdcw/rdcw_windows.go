//go:build windows

// rdcw_windows.go：ReadDirectoryChangesW 实时触发器（T-11，SDD §3.4 / §4.2）。
//
// 定位（SDD 决策表）：RDCW 是**触发器**，不是事实来源——事件不可重放、
// 内核缓冲溢出即丢且不知丢什么、无 FRN 无法配对重命名。
// 职责：① 唤醒 USN reader（"有变更，快去读游标"）；② 重命名提示（加速配对）。
// 因此本包的 Trigger 只带路径与动作，不带内容断言；溢出必须显式上抛
// Overflow 触发信号（调用方据此启动全量对账，绝不静默吞掉）。
//
// 完成机制（2026-11-14 本机真机踩坑记录，探针实测）：
//  1. 同步调用（无 OVERLAPPED）：事件投递 100% 可靠（连续 5 轮 create/modify/
//     rename/delete 全捕获）；唯一问题是 Stop 不能直接 CloseHandle（死等 pending I/O），
//     必须先 CancelIoEx(h, nil)（实测可中止另一线程的同步挂起调用）；
//  2. OVERLAPPED + 事件（auto/manual-reset 均试过）：完成不置位事件，间歇 40% 复现；
//  3. OVERLAPPED + IOCP：首次 issue 成功，收割后**再次 issue 必报
//     ERROR_INVALID_PARAMETER**（新 OVERLAPPED 也一样），不可用。
//
// 结论：本机环境下同步调用 + CancelIoEx 是唯一可靠组合，本实现采用。
// （注意：RDCW 要求 lpOverlapped 非空时 ov.HEvent 必须非空，否则参数错误——
//
//	这是探针阶段绕的弯，同步模式不涉及。）
package rdcw

import (
	"fmt"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/cloudsync/drive/internal/logx"
)

// 动作类型（FILE_NOTIFY_INFORMATION.Action 的语义化）。
const (
	KindAdded     = "added"      // FILE_ACTION_ADDED
	KindRemoved   = "removed"    // FILE_ACTION_REMOVED
	KindModified  = "modified"   // FILE_ACTION_MODIFIED
	KindRenameOld = "rename_old" // FILE_ACTION_RENAMED_OLD_NAME
	KindRenameNew = "rename_new" // FILE_ACTION_RENAMED_NEW_NAME
	KindOverflow  = "overflow"   // 内核缓冲溢出（事件已丢，需全量对账信号）
)

// notifyChangeMask 是订阅的变更类别（名字/大小/属性/写时间——与同步语义相关全集）。
const notifyChangeMask = windows.FILE_NOTIFY_CHANGE_FILE_NAME |
	windows.FILE_NOTIFY_CHANGE_DIR_NAME |
	windows.FILE_NOTIFY_CHANGE_ATTRIBUTES |
	windows.FILE_NOTIFY_CHANGE_SIZE |
	windows.FILE_NOTIFY_CHANGE_LAST_WRITE

// Trigger 是一次目录变更触发（或溢出信号）。
type Trigger struct {
	// Dir 是 watcher 根目录（绝对路径）。
	Dir string
	// Path 是相对 Dir 的变更对象路径（含名字；Overflow 时为空）。
	Path string
	// Kind 是动作类型（上方 Kind* 常量）。
	Kind string
}

// Watcher 是一个目录树的实时触发器（每同步盘 1 个，SDD §3.3 goroutine 表）。
type Watcher struct {
	dir  string
	h    windows.Handle
	trig chan Trigger

	mu      sync.Mutex
	stopped bool
	wg      sync.WaitGroup

	// 诊断面（测试与运维用）。
	loopExited bool
	lastErr    error
}

// procReadDirectoryChangesW 是 ReadDirectoryChangesW 的延迟绑定（x/sys 未导出）。
var procReadDirectoryChangesW = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadDirectoryChangesW")

// NewWatcher 开始监听 dir（递归子树，NTFS 自动传播）。
//
// 返回的 Watcher 已有独立 goroutine 在跑；调用方必须 defer Stop()。
// Triggers() 缓冲 4096：普通触发允许丢（USN 是事实来源），
// 但 Overflow 信号绝不丢——溢出时阻塞投递（最多阻塞本 watcher 一个 goroutine）。
func NewWatcher(dir string) (*Watcher, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return nil, fmt.Errorf("rdcw: 目录路径非法 %q: %w", dir, err)
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, // 目录必须；同步模式，不加 OVERLAPPED
		0)
	if err != nil {
		return nil, fmt.Errorf("rdcw: 打开目录失败 %s: %w", dir, err)
	}
	w := &Watcher{
		dir:  dir,
		h:    h,
		trig: make(chan Trigger, 4096),
	}
	w.wg.Add(1)
	// panic 兜底（P1 十八轮）：本循环是"读目录变更 → 投递触发"的常驻线程，
	// FILE_NOTIFY_INFORMATION 解析（变长记录、UTF-16 边界、越界指针）是本仓
	// 最容易 panic 的地方之一。兜住后 loop 自身的 defer 仍会跑（loopExited
	// 置位 + wg.Done），因此 Stop() 不会死等；Watcher 降级为"不再触发"，
	// USN reader 由字节/时间触发兜底，同步不停摆。本包无 logger（纯 winapi
	// 封装），传 nil 回落 slog.Default()。
	go logx.Guard("usn_reader", nil, w.loop)
	return w, nil
}

// Triggers 返回触发事件流（只读）。
func (w *Watcher) Triggers() <-chan Trigger { return w.trig }

// Stop 停止监听并关闭事件流（幂等）。
//
// 取消路径：CancelIoEx(h, nil) 中止另一线程上挂起的同步 RDCW（调用以
// ERROR_OPERATION_ABORTED 返回）→ loop 退出 → 收尾。绝不能先 CloseHandle——
// 同步模式下它会死等 pending I/O。
// 循环重试 CancelIoEx：它可能与 loop 的"两次调用间隙"竞态（此刻无挂起 I/O 可取消）。
func (w *Watcher) Stop() {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	w.stopped = true
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	for {
		select {
		case <-done:
			_ = windows.CloseHandle(w.h)
			close(w.trig)
			return
		default:
			_ = windows.CancelIoEx(w.h, nil)
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// Diag 返回诊断信息（事件循环是否已退出、最后一次错误）。
func (w *Watcher) Diag() (exited bool, lastErr error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.loopExited, w.lastErr
}

// recordErr 记录最后一次错误（诊断面）。
func (w *Watcher) recordErr(err error) {
	w.mu.Lock()
	w.lastErr = err
	w.mu.Unlock()
}

// loop 是事件循环：同步阻塞 RDCW → 解析 → 投递。
func (w *Watcher) loop() {
	defer func() {
		w.mu.Lock()
		w.loopExited = true
		w.mu.Unlock()
		w.wg.Done()
	}()
	const bufSize = 64 * 1024 // 内核默认缓冲同尺寸（SDD §3.4：溢出即丢，靠信号兜底）
	buf := make([]byte, bufSize)
	for {
		if w.pollStopped() {
			return
		}
		var returned uint32
		r1, _, e1 := procReadDirectoryChangesW.Call(
			uintptr(w.h),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			1, // WatchSubtree = true
			uintptr(notifyChangeMask),
			uintptr(unsafe.Pointer(&returned)),
			0) // 同步模式：无 OVERLAPPED
		if r1 == 0 {
			w.recordErr(e1)
			if w.pollStopped() {
				return // CancelIoEx 中止/关停：正常退出
			}
			// 非关停错误（目录被删、句柄失效等）：溢出信号 + 退出。
			w.emit(Trigger{Dir: w.dir, Kind: KindOverflow})
			return
		}
		if returned == 0 {
			// 缓冲溢出（内核丢弃了本次全部事件）：必须让调用方知道。
			w.emit(Trigger{Dir: w.dir, Kind: KindOverflow})
			continue
		}
		// 解析 FILE_NOTIFY_INFORMATION 链（NextEntryOffset 链表）。
		off := 0
		for off+12 <= int(returned) {
			next := int(*(*uint32)(unsafe.Pointer(&buf[off])))
			action := *(*uint32)(unsafe.Pointer(&buf[off+4]))
			nameLen := int(*(*uint32)(unsafe.Pointer(&buf[off+8]))) / 2
			name := utf16ToString(buf[off+12:], nameLen)
			w.emit(Trigger{Dir: w.dir, Path: name, Kind: kindOf(action)})
			if next == 0 {
				break
			}
			off += next
		}
	}
}

// pollStopped 读取停止标志。
func (w *Watcher) pollStopped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopped
}

// emit 投递触发；通道满时普通触发丢弃（USN 是事实来源，允许丢），
// 溢出信号阻塞投递（见 NewWatcher 注释）。
func (w *Watcher) emit(t Trigger) {
	if t.Kind == KindOverflow {
		w.trig <- t
		return
	}
	select {
	case w.trig <- t:
	default:
	}
}

// kindOf 把 FILE_ACTION_* 翻译成 Trigger.Kind。
func kindOf(action uint32) string {
	switch action {
	case 1: // FILE_ACTION_ADDED
		return KindAdded
	case 2: // FILE_ACTION_REMOVED
		return KindRemoved
	case 3: // FILE_ACTION_MODIFIED
		return KindModified
	case 4: // FILE_ACTION_RENAMED_OLD_NAME
		return KindRenameOld
	case 5: // FILE_ACTION_RENAMED_NEW_NAME
		return KindRenameNew
	default:
		return "unknown"
	}
}

// utf16ToString 把 UTF-16LE 字节切片转 UTF-8 字符串。
func utf16ToString(b []byte, n int) string {
	if n <= 0 {
		return ""
	}
	if n > len(b)/2 {
		n = len(b) / 2
	}
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = uint16(b[i*2]) | uint16(b[i*2+1])<<8
	}
	return string(utf16.Decode(u16))
}
