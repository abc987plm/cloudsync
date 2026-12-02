//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// process_windows.go —— 进程名查询（OpenGate 判黑/白名单）与短暂独占句柄。
//
// 边界（SDD:547 / §9-Q5）：Shell 层 ICopyHook 只能拦 Explorer/Shell 打开，
// 纯 Go 无法拦截任意进程的 CreateFile；这里用「短暂独占句柄」把已识别的占位
// 打开请求挡住并立即回源，其余直读属**已知边界**，不谎称全覆盖。
package winapi

import (
	"container/list"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processNameCacheTTL 是进程名缓存有效期（进程会复用 PID，超过 60s 必须重查）。
const processNameCacheTTL = 60 * time.Second

// processNameCacheCap 是 LRU 容量（超过即淘汰最久未用项）。
const processNameCacheCap = 512

// PROCESS_QUERY_LIMITED_INFORMATION（Vista+，最小权限）。
const processQueryLimitedInformation = 0x1000

var queryFullProcessImageName = windows.NewLazySystemDLL("kernel32.dll").
	NewProc("QueryFullProcessImageNameW")

type cachedProcessName struct {
	pid       uint32
	name      string
	expiresAt time.Time
}

var processNameCache = struct {
	mu    sync.Mutex
	items map[uint32]*list.Element
	lru   *list.List
}{
	items: make(map[uint32]*list.Element),
	lru:   list.New(),
}

// ProcessNameOf 返回 PID 对应的镜像文件名（basename，如 MsMpEng.exe）。
// 结果缓存 60s（LRU）；查询失败返回错误，调用方按"未知进程"处理。
func ProcessNameOf(pid uint32) (string, error) {
	if pid == 0 {
		return "", windows.ERROR_INVALID_PARAMETER
	}
	now := time.Now()
	processNameCache.mu.Lock()
	if el, ok := processNameCache.items[pid]; ok {
		entry := el.Value.(cachedProcessName)
		if now.Before(entry.expiresAt) {
			processNameCache.lru.MoveToFront(el)
			processNameCache.mu.Unlock()
			return entry.name, nil
		}
		processNameCache.lru.Remove(el)
		delete(processNameCache.items, pid)
	}
	processNameCache.mu.Unlock()

	name, err := queryProcessName(pid)
	if err != nil {
		return "", err
	}
	processNameCache.mu.Lock()
	el := processNameCache.lru.PushFront(cachedProcessName{
		pid: pid, name: name, expiresAt: now.Add(processNameCacheTTL),
	})
	processNameCache.items[pid] = el
	for processNameCache.lru.Len() > processNameCacheCap {
		oldest := processNameCache.lru.Back()
		if oldest == nil {
			break
		}
		processNameCache.lru.Remove(oldest)
		delete(processNameCache.items, oldest.Value.(cachedProcessName).pid)
	}
	processNameCache.mu.Unlock()
	return name, nil
}

// queryProcessName 调 QueryFullProcessImageNameW 并取 basename。
func queryProcessName(pid uint32) (string, error) {
	h, err := windows.OpenProcess(processQueryLimitedInformation, false, pid)
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseHandle(h) }()

	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	r1, _, e1 := queryFullProcessImageName.Call(
		uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r1 == 0 {
		if e1 != nil {
			return "", e1
		}
		return "", windows.ERROR_INSUFFICIENT_BUFFER
	}
	full := windows.UTF16ToString(buf[:size])
	if i := lastSeparator(full); i >= 0 {
		return full[i+1:], nil
	}
	return full, nil
}

// lastSeparator 返回最后一个路径分隔符的下标（找不到返回 -1）。
func lastSeparator(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '\\' || s[i] == '/' {
			return i
		}
	}
	return -1
}

// AcquireExclusive 以 FILE_SHARE_NONE 短暂独占文件，阻止其他进程在回源期间
// 读到未完成的稀疏内容（全 0）。返回的 release 必须被调用（幂等）。
func AcquireExclusive(path string) (func() error, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ,
		0, // FILE_SHARE_NONE：短暂独占，回源完成后立即释放
		nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() error {
		var closeErr error
		once.Do(func() { closeErr = windows.CloseHandle(h) })
		return closeErr
	}, nil
}
