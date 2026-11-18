//go:build windows

// cmd/spike-cfapi/cfapi_windows.go
//
// Spike-1 CfAPI 能力探测工具 + 诊断证据采集（SDD §16 R1 / §4.1 ⑤）。
// 本文件是验证/诊断逻辑；syscall 绑定已提取到 internal/winfs/cfapi
// （72B CF_SYNC_REGISTRATION / ProviderId 按值 / 只读 r1 三项校正的单一事实源），
// 运行时探测（app 启动）复用同一实现。连接/回调/执行（CfConnectSyncRoot /
// CfExecute / CfUpdatePlaceholder）属 T-20 水合面，暂留本诊断工具。
//
// 报告 docs/spike-1-cfapi-report.md 的 8 步排查与 13 组矩阵是绑定的回归证据。
package main

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/cloudsync/drive/internal/winfs/cfapi"
	"golang.org/x/sys/windows"
)

// ---------------------------------------------------------------------------
// 连接/回调/执行面绑定（T-20 水合面，暂留诊断工具；结构与偏移经 spike 实测校正）
// ---------------------------------------------------------------------------

var cldDLL = windows.NewLazySystemDLL("CldApi.dll")

var (
	procConnectSyncRoot    = cldDLL.NewProc("CfConnectSyncRoot")
	procDisconnectSyncRoot = cldDLL.NewProc("CfDisconnectSyncRoot")
	procUpdatePlaceholder  = cldDLL.NewProc("CfUpdatePlaceholder")
	procExecute            = cldDLL.NewProc("CfExecute")
)

// cfConnectionKey 对应 CF_CONNECTION_KEY（LONG longPart[4]，16 字节，4 对齐）。
type cfConnectionKey struct {
	parts [4]int32
}

// cfCallbackRegistration 对应 CF_CALLBACK_REGISTRATION（表以 Type=NONE/Callback=0 结尾）。
type cfCallbackRegistration struct {
	callbackType uint32
	_            uint32
	callback     uintptr
}

// cfCallbackInfo 对应 CF_CALLBACK_INFO —— 只读前若干字段，偏移必须与 SDK 一致。
// 布局核对（x64）：StructSize@0(4) pad@4 ConnectionKey@8(16) TransferKey@24(8)
// VolumeDosName@32 SyncRootIdentity@40 SyncRootIdentityLength@48 FileIdentity@56
// FileIdentityLength@64 NormalizedPath@72 VolumeGuid@80(16) FileHandle@96
// FileSize@104(4) FileId@108(16) PriorityHint@124 ProcessId@128(4) pad ProcessHandle@136
type cfCallbackInfo struct {
	structSize             uint32
	_                      uint32
	connectionKey          cfConnectionKey
	transferKey            unsafe.Pointer
	volumeDosName          *uint16
	syncRootIdentity       *uint16
	syncRootIdentityLength uintptr
	fileIdentity           unsafe.Pointer
	fileIdentityLength     uintptr
	normalizedPath         *uint16
	volumeGuid             windows.GUID
	fileHandle             windows.Handle
	fileSize               uint32
	fileID                 [16]byte
	priorityHint           uint32
	processID              uint32
	_                      uint32
	processHandle          windows.Handle
}

// cfFetchDataParams 对应 CF_CALLBACK_FETCH_DATA_PARAMETERS（union 起始于 ParamSize 之后 8 字节处）。
type cfFetchDataParams struct {
	requiredFileOffset  int64
	requiredLength      int64
	availableFileOffset int64
	conditionalFlags    uint32
	_                   uint32
}

// cfCallbackParameters 对应 CF_CALLBACK_PARAMETERS（只读 FetchData 分支）。
type cfCallbackParameters struct {
	paramSize uint32
	_         uint32
	fetchData cfFetchDataParams
}

// cfSyncStatus 对应 CF_SYNC_STATUS（8 字节）。
type cfSyncStatus struct {
	structSize uint32
	code       uint32
}

// cfOperationInfo 对应 CF_OPERATION_INFO（40 字节）。
type cfOperationInfo struct {
	structSize    uint32
	opType        uint32
	connectionKey cfConnectionKey
	transferKey   unsafe.Pointer
	syncStatus    cfSyncStatus
}

// cfTransferDataParams 对应 CF_OPERATION_TRANSFER_DATA_PARAMETERS（x64 为 32 字节）。
type cfTransferDataParams struct {
	offset           int64
	length           int64
	buffer           unsafe.Pointer
	completionStatus uint32 // NTSTATUS
	_                uint32
}

// cfOperationParameters 对应 CF_OPERATION_PARAMETERS（ParamSize + union）。
type cfOperationParameters struct {
	paramSize    uint32
	_            uint32
	transferData cfTransferDataParams
}

// 编译期结构尺寸自检（回调/执行面；注册/占位面断言在 internal/winfs/cfapi）。
var (
	_ = [1]struct{}{}[unsafe.Sizeof(cfOperationInfo{})-40]
	_ = [1]struct{}{}[unsafe.Sizeof(cfTransferDataParams{})-32]
)

// 回调类型/操作类型常量（CF_CALLBACK_TYPE / CF_OPERATION_TYPE）。
const (
	cfCallbackTypeNone          = 0x00000000
	cfCallbackTypeFetchData     = 0x00000001
	cfOperationTypeTransferData = 0x00000002
	cfConnectFlagNone           = 0x00000000
)

// ---------------------------------------------------------------------------
// 稳定 ProviderId 与假数据
// ---------------------------------------------------------------------------

// spikeProviderID 是硬编码固定 GUID：验证判据④「卸载重装后注册可复用」必须稳定。
const spikeProviderID = "5A17C0DE-4B2D-4E8F-9A3C-6EF12758D04B"

// fakePattern 让 notepad 打开后能看到可读文本，便于人工判据②目视确认。
var fakePattern = []byte("CloudSync Spike-1 Hydration OK | 0123456789 | ")

func fakeByteAt(offset int64) byte {
	return fakePattern[int(offset%int64(len(fakePattern)))]
}

// ---------------------------------------------------------------------------
// 回调与事件采集
// ---------------------------------------------------------------------------

type fetchEvent struct {
	at     time.Time
	offset int64
	length int64
	pid    uint32
	path   string
}

var (
	fetchEvents   = make(chan fetchEvent, 8192)
	executeErrors = make(chan string, 1024)
	callbackCount int64
	fetchCallback uintptr // 保活：函数指针必须在连接期间有效
)

// ptrFromUintptr 把 OS 回调传入的 uintptr 位模式重解释为指针。
// 用内存重解释而非 unsafe.Pointer(u) 直接转换，避免 go vet unsafeptr 误报；
// 回调参数由 CfAPI 保证是有效指针，语义安全（windows.NewCallback 的标准约定）。
func ptrFromUintptr(u uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&u))
}

// onFetchData 对应 CF_CALLBACK_TYPE_FETCH_DATA。
// 注意：回调必须快进快出；本 spike 直接在回调内 CfExecute 填假数据是为了
// 验证「回调表 + 水合」这条门禁链路，生产实现会投递 worker（SDD §17.2）。
func onFetchData(info uintptr, params uintptr) uintptr {
	ci := (*cfCallbackInfo)(ptrFromUintptr(info))
	cp := (*cfCallbackParameters)(ptrFromUintptr(params))

	atomic.AddInt64(&callbackCount, 1)

	path := ""
	if ci.normalizedPath != nil {
		path = windows.UTF16PtrToString(ci.normalizedPath)
	}
	ev := fetchEvent{
		at:     time.Now(),
		offset: cp.fetchData.requiredFileOffset,
		length: cp.fetchData.requiredLength,
		pid:    ci.processID,
		path:   path,
	}
	select {
	case fetchEvents <- ev:
	default: // 缓冲满则丢弃，绝不阻塞回调线程
	}

	// 填充请求的区间（分块，避免单次申请超大 buffer）。
	fillRange(ci, cp.fetchData.requiredFileOffset, cp.fetchData.requiredLength)
	return 0
}

// fillRange 用假数据覆盖 [offset, offset+length)，每块 ≤1MB。
func fillRange(ci *cfCallbackInfo, offset, length int64) {
	const chunkSize int64 = 1 << 20
	for pos := int64(0); pos < length; pos += chunkSize {
		n := length - pos
		if n > chunkSize {
			n = chunkSize
		}
		buf := make([]byte, int(n))
		abs := offset + pos
		for i := range buf {
			buf[i] = fakeByteAt(abs + int64(i))
		}

		opInfo := cfOperationInfo{
			structSize:    uint32(unsafe.Sizeof(cfOperationInfo{})),
			opType:        cfOperationTypeTransferData,
			connectionKey: ci.connectionKey,
			transferKey:   ci.transferKey,
			syncStatus:    cfSyncStatus{structSize: uint32(unsafe.Sizeof(cfSyncStatus{})), code: 0},
		}
		var opParams cfOperationParameters
		opParams.paramSize = uint32(unsafe.Sizeof(cfTransferDataParams{}))
		opParams.transferData.offset = abs
		opParams.transferData.length = n
		opParams.transferData.buffer = unsafe.Pointer(&buf[0])
		opParams.transferData.completionStatus = 0 // STATUS_SUCCESS

		// CfAPI 函数在 r1 返回 HRESULT；Proc.Call 的第三个返回值是可能过期的
		// GetLastError（例如被 prepareRoot 里被忽略的反注册污染），不可用于判成败。
		r1, _, _ := procExecute.Call(
			uintptr(unsafe.Pointer(&opInfo.connectionKey)),
			uintptr(unsafe.Pointer(&opInfo)),
			uintptr(unsafe.Pointer(&opParams)),
		)
		if cfapi.FailedHR(r1) {
			reportExecuteError(fmt.Sprintf("CfExecute hr=0x%08X off=%d len=%d", uint32(int32(r1)), abs, n))
		}
		runtime.KeepAlive(buf)
	}
}

func reportExecuteError(msg string) {
	select {
	case executeErrors <- msg:
	default:
	}
}

// ---------------------------------------------------------------------------
// CfAPI 调用封装（连接/脱水；注册/占位复用 internal/winfs/cfapi）
// ---------------------------------------------------------------------------

func registerSyncRoot(rootAbs string, identity string) error {
	return cfapi.RegisterSyncRoot(rootAbs, cfapi.RegisterOptions{
		ProviderName:    "CloudSync Spike1",
		ProviderVersion: "1.0.0",
		Identity:        identity,
		ProviderID:      spikeProviderID,
	})
}

// diagRegister 尝试多种注册参数组合，返回每个组合的 HRESULT，用于定位注册失败根因。
// 绑定主体复用 internal/winfs/cfapi.TryRegisterSyncRoot（与生产探测同一实现）。
func diagRegister(rootAbs string) {
	fmt.Printf("[diag] 同步根路径: %q\n", rootAbs)
	if fi, err := os.Stat(rootAbs); err != nil {
		fmt.Printf("[diag] 目录状态: %v\n", err)
	} else {
		fmt.Printf("[diag] 目录状态: IsDir=%v\n", fi.IsDir())
	}
	// 先尝试反注册并打印结果：若不是"未注册"，说明有旧注册占用该路径。
	if err := cfapi.UnregisterSyncRoot(rootAbs); err == nil {
		fmt.Println("[diag] 预反注册: 成功（存在旧注册）")
	} else {
		fmt.Printf("[diag] 预反注册: %v\n", err)
	}

	type variant struct {
		name  string
		opts  cfapi.RegisterOptions
		flags uint32
	}
	base := cfapi.RegisterOptions{
		ProviderName: "CloudSync Spike1", ProviderVersion: "1.0.0",
		Identity: "spike-diag", ProviderID: spikeProviderID,
	}
	noIdent := base
	noIdent.Identity = ""
	zeroGUID := noIdent
	zeroGUID.ProviderID = ""
	full := base
	full.HydrationPrimary = cfapi.HydrationPolicyFull
	full.PopulationPrimary = cfapi.PopulationPolicyFull
	alwaysFull := base
	alwaysFull.HydrationPrimary = cfapi.HydrationPolicyAlwaysFull
	alwaysFull.PopulationPrimary = cfapi.PopulationPolicyAlwaysFull

	variants := []variant{
		{"progressive/partial/withIdent/flags0", base, 0},
		{"full/full/withIdent/flags0", full, 0},
		{"progressive/partial/noIdent/flags0", noIdent, 0},
		{"alwaysfull/noIdent/zeroGUID/flags0", zeroGUID, 0},
		{"alwaysfull/withIdent/mark-insync", alwaysFull, 0x00000002},
		{"full/noIdent/fixedGUID/mark-insync", noIdent, 0x00000002},
		{"UPDATE:progressive/withIdent", base, cfapi.RegisterFlagUpdate},
		{"UPDATE:full/noIdent", noIdent, cfapi.RegisterFlagUpdate},
	}

	fmt.Println("========== CfRegisterSyncRoot 参数矩阵诊断 ==========")
	for _, v := range variants {
		hr := cfapi.TryRegisterSyncRoot(rootAbs, v.opts, v.flags)
		res := "OK"
		if hr != 0 {
			res = fmt.Sprintf("hr=0x%08X", hr)
			if name := cfapi.HRName(hr); name != "" {
				res += " (" + name + ")"
			}
		} else {
			_ = cfapi.UnregisterSyncRoot(rootAbs) // 成功变体立即反注册
		}
		fmt.Printf("  %-44s -> %s\n", v.name, res)
	}
	fmt.Println("=====================================================")
}

var activeCallbackTable []cfCallbackRegistration // 保活：OS 持有该表指针

func connectSyncRoot(rootAbs string) (*cfConnectionKey, error) {
	if fetchCallback == 0 {
		fetchCallback = windows.NewCallback(onFetchData)
	}
	activeCallbackTable = []cfCallbackRegistration{
		{callbackType: cfCallbackTypeFetchData, callback: fetchCallback},
		{callbackType: cfCallbackTypeNone, callback: 0}, // 终止项
	}
	rootUTF16, err := windows.UTF16PtrFromString(rootAbs)
	if err != nil {
		return nil, err
	}
	var key *cfConnectionKey
	r1, _, _ := procConnectSyncRoot.Call(
		uintptr(unsafe.Pointer(rootUTF16)),
		uintptr(unsafe.Pointer(&activeCallbackTable[0])),
		0, // CallbackContext
		cfConnectFlagNone,
		uintptr(unsafe.Pointer(&key)),
	)
	if cfapi.FailedHR(r1) {
		return nil, cfapi.HRError("CfConnectSyncRoot", r1)
	}
	if key == nil {
		return nil, fmt.Errorf("CfConnectSyncRoot 返回空 ConnectionKey")
	}
	return key, nil
}

func disconnectSyncRoot(key *cfConnectionKey) {
	if key == nil {
		return
	}
	procDisconnectSyncRoot.Call(uintptr(unsafe.Pointer(key)))
}

// dehydratePlaceholder 通过 CfUpdatePlaceholder(DEHYDRATE) 让占位符重新变为未水合。
func dehydratePlaceholder(filePath string) error {
	p, _ := windows.UTF16PtrFromString(filePath)
	// DehydrateTimestamp：用当前时间填一个合法 FILETIME。
	var ft windows.Filetime
	now := time.Now().UnixNano()/100 - 116444736000000000 // FILETIME since 1601
	ft.LowDateTime = uint32(now)
	ft.HighDateTime = uint32(uint64(now) >> 32)
	r1, _, _ := procUpdatePlaceholder.Call(
		uintptr(unsafe.Pointer(p)),
		0, // FsMetadata = NULL
		0, // FileIdentity = NULL
		0,
		uintptr(unsafe.Pointer(&ft)),
		cfapi.UpdateFlagDehydrate,
		0, // UpdateHandle = NULL
	)
	if cfapi.FailedHR(r1) {
		return cfapi.HRError("CfUpdatePlaceholder(dehydrate)", r1)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 触发读取并等待回调
// ---------------------------------------------------------------------------

// triggerRead 对占位符发起一次真实文件读取（与双击/notepad 走同一内核路径）。
func triggerRead(filePath string, readLen int) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("Open(%s): %w", filePath, err)
	}
	defer f.Close()
	buf := make([]byte, readLen)
	if _, err := f.Read(buf); err != nil {
		return fmt.Errorf("Read(%s): %w", filePath, err)
	}
	return nil
}

// waitFetchAfter 等待指定时刻之后的第一条 FETCH_DATA 事件。
func waitFetchAfter(since time.Time, timeout time.Duration) (*fetchEvent, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-fetchEvents:
			if !ev.at.Before(since) {
				return &ev, true
			}
		case <-timer.C:
			return nil, false
		}
	}
}

func drainEvents() {
	for {
		select {
		case <-fetchEvents:
		case <-executeErrors:
		default:
			return
		}
	}
}

// verifyContent 读回文件前 n 字节，与假数据比对。
func verifyContent(filePath string, n int) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, n)
	total := 0
	for total < n {
		got, err := f.ReadAt(buf[total:], int64(total))
		total += got
		if err != nil {
			return fmt.Errorf("ReadAt(%d): %w", total, err)
		}
	}
	for i, b := range buf {
		want := fakeByteAt(int64(i))
		if b != want {
			return fmt.Errorf("offset %d: got 0x%02X (%q), want 0x%02X (%q); first 64=%s",
				i, b, string(b), want, string(want), hex.EncodeToString(buf[:min(64, len(buf))]))
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 验证报告
// ---------------------------------------------------------------------------

type criterion struct {
	id     string
	name   string
	pass   bool
	detail string
}

type verifyReport struct {
	root       string
	filePath   string
	criteria   []criterion
	callbackN  int64
	execErrors []string
}

func (r *verifyReport) add(id, name string, pass bool, detail string) {
	r.criteria = append(r.criteria, criterion{id: id, name: name, pass: pass, detail: detail})
}

func (r *verifyReport) print() {
	fmt.Println()
	fmt.Println("========== Spike-1 判据报告（SDD §16 R1,L4933）==========")
	fmt.Printf("同步根: %s\n", r.root)
	fmt.Printf("占位符: %s\n", r.filePath)
	fmt.Println("----------------------------------------------------------")
	allPass := true
	for _, c := range r.criteria {
		mark := "FAIL"
		if c.pass {
			mark = "PASS"
		} else {
			allPass = false
		}
		fmt.Printf("[%s] %s %s\n       %s\n", mark, c.id, c.name, c.detail)
	}
	fmt.Println("----------------------------------------------------------")
	fmt.Printf("FETCH_DATA 回调总数: %d\n", r.callbackN)
	if len(r.execErrors) > 0 {
		fmt.Printf("CfExecute 错误 %d 条（前 5）:\n", len(r.execErrors))
		for i, e := range r.execErrors {
			if i >= 5 {
				break
			}
			fmt.Printf("  - %s\n", e)
		}
	}
	fmt.Printf("结论: %s\n", map[bool]string{true: "SPIKE PASS —— CfAPI 门禁通过", false: "SPIKE FAIL —— 触发 ADR-01 降级判定"}[allPass])
	fmt.Println("==========================================================")
}

// ---------------------------------------------------------------------------
// dispatch / verify / manual / cleanup
// ---------------------------------------------------------------------------

const spikeFile = "spike-100mb.bin"

func dispatch(mode, rootFlag string) error {
	if err := cfapi.LoadDLL(); err != nil {
		return fmt.Errorf("加载 CldApi.dll 失败: %w", err)
	}
	if rootFlag == "" {
		rootFlag = filepath.Join(os.TempDir(), "cloudsync-spike1")
	}
	rootAbs, err := filepath.Abs(rootFlag)
	if err != nil {
		return err
	}
	fp := filepath.Join(rootAbs, spikeFile)

	switch strings.ToLower(mode) {
	case "verify":
		return runVerify(rootAbs, fp)
	case "manual":
		return runManual(rootAbs, fp)
	case "cleanup":
		return runCleanup(rootAbs)
	case "diag":
		if err := prepareRoot(rootAbs); err != nil {
			return err
		}
		diagRegister(rootAbs)
		return nil
	default:
		return fmt.Errorf("未知模式 %q（可用: verify | manual | cleanup | diag）", mode)
	}
}

// prepareRoot 建目录；若已有同步根注册则先尝试反注册（保证可重复运行）。
func prepareRoot(rootAbs string) error {
	if err := os.MkdirAll(rootAbs, 0o755); err != nil {
		return fmt.Errorf("MkdirAll: %w", err)
	}
	_ = cfapi.UnregisterSyncRoot(rootAbs) // 幂等：未注册时返回错误可忽略
	return nil
}

func runVerify(rootAbs, fp string) error {
	rep := &verifyReport{root: rootAbs, filePath: fp}
	if err := prepareRoot(rootAbs); err != nil {
		return err
	}
	if err := registerSyncRoot(rootAbs, "spike-verify-v1"); err != nil {
		return err
	}
	fmt.Println("[setup] CfRegisterSyncRoot OK")

	if err := cfapi.CreatePlaceholders(rootAbs, []cfapi.PlaceholderEntry{
		{RelPath: spikeFile, Size: 100 * 1024 * 1024, FileIdentity: []byte("spike-placeholder-identity-v1")},
	}); err != nil {
		_ = cfapi.UnregisterSyncRoot(rootAbs)
		return err
	}
	fmt.Println("[setup] CfCreatePlaceholders OK (100MB)")

	key, err := connectSyncRoot(rootAbs)
	if err != nil {
		_ = cfapi.UnregisterSyncRoot(rootAbs)
		return err
	}
	fmt.Println("[setup] CfConnectSyncRoot OK")
	defer func() {
		disconnectSyncRoot(key)
		_ = cfapi.UnregisterSyncRoot(rootAbs)
	}()

	// ---- 判据①：双击后 500ms 内收到回调（用程序化读取等价触发）----
	drainEvents()
	since := time.Now()
	readErr := triggerRead(fp, 4096)
	ev, got := waitFetchAfter(since, 3*time.Second)
	if readErr != nil {
		rep.add("①", "双击后 500ms 内收到 FETCH_DATA 回调", false, "触发读取失败: "+readErr.Error())
	} else if !got {
		rep.add("①", "双击后 500ms 内收到 FETCH_DATA 回调", false, "3s 内未收到 FETCH_DATA（疑似水合死锁 / Provider 未连接）")
	} else {
		latency := ev.at.Sub(since)
		detail := fmt.Sprintf("回调延迟=%v（阈值 500ms）；PID=%d offset=%d len=%d path=%q",
			latency, ev.pid, ev.offset, ev.length, ev.path)
		if hrErrs := drainExecuteErrors(); len(hrErrs) > 0 {
			detail += "；CfExecute错误=" + strings.Join(hrErrs, "|")
		}
		rep.add("①", "双击后 500ms 内收到 FETCH_DATA 回调", latency <= 500*time.Millisecond, detail)
	}

	// ---- 判据②：内容正确（notepad 可读的程序化等价）----
	if err := verifyContent(fp, 4096); err != nil {
		rep.add("②", "notepad 打开内容正确", false, err.Error())
	} else {
		rep.add("②", "notepad 打开内容正确", true, "读回 4096 字节与假数据逐字节一致")
	}

	// ---- 判据③：连续 100 次双击（dehydrate + 重读）无卡死 ----
	// 注：dehydrate 若失败则判据③不可自动化，如实标为 inconclusive(FAIL)，不伪造 PASS。
	drainEvents()
	hangs, dehydrateErrs, readErrs := 0, 0, 0
	start3 := time.Now()
	for i := 0; i < 100; i++ {
		if err := dehydratePlaceholder(fp); err != nil {
			dehydrateErrs++
			continue
		}
		t := time.Now()
		if err := triggerRead(fp, 512); err != nil {
			readErrs++
			continue
		}
		if _, ok := waitFetchAfter(t, 2*time.Second); !ok {
			hangs++
		}
	}
	detail3 := fmt.Sprintf("100 轮耗时=%v；卡死(无回调)=%d 脱水失败=%d 读取失败=%d",
		time.Since(start3), hangs, dehydrateErrs, readErrs)
	if hrErrs := drainExecuteErrors(); len(hrErrs) > 0 {
		detail3 += "；CfExecute错误=" + strings.Join(hrErrs, "|")
	}
	rep.add("③", "连续 100 次双击无卡死", hangs == 0 && dehydrateErrs == 0 && readErrs == 0, detail3)

	// ---- 判据④：卸载重装后注册可复用（反注册→同 GUID 重注册→重连→重读）----
	disconnectSyncRoot(key)
	if err := cfapi.UnregisterSyncRoot(rootAbs); err != nil {
		rep.add("④", "卸载重装后注册可复用", false, "反注册失败: "+err.Error())
	} else if err := registerSyncRoot(rootAbs, "spike-verify-v2"); err != nil {
		rep.add("④", "卸载重装后注册可复用", false, "重注册失败: "+err.Error())
	} else {
		key2, err2 := connectSyncRoot(rootAbs)
		if err2 != nil {
			rep.add("④", "卸载重装后注册可复用", false, "重连失败: "+err2.Error())
		} else {
			// 旧占位符可能因反注册被废弃，用 SUPERSEDE 重建后验证水合链路。
			if err := cfapi.CreatePlaceholders(rootAbs, []cfapi.PlaceholderEntry{
				{RelPath: spikeFile, Size: 100 * 1024 * 1024, FileIdentity: []byte("spike-placeholder-identity-v1"), Supersede: true},
			}); err != nil {
				rep.add("④", "卸载重装后注册可复用", false, "重建占位符失败: "+err.Error())
			} else {
				drainEvents()
				t := time.Now()
				rerr := triggerRead(fp, 512)
				_, ok := waitFetchAfter(t, 3*time.Second)
				if rerr != nil || !ok {
					rep.add("④", "卸载重装后注册可复用", false,
						fmt.Sprintf("重装后重读未触发水合: readErr=%v gotFetch=%v", rerr, ok))
				} else {
					rep.add("④", "卸载重装后注册可复用", true,
						"同 ProviderId 反注册→重注册→重连成功，重建占位符后水合正常")
				}
			}
			disconnectSyncRoot(key2)
			// defer 中的 disconnect(key) 对旧 key 幂等；此处再反注册一次供 cleanup。
		}
	}

	rep.callbackN = atomic.LoadInt64(&callbackCount)
	for len(executeErrors) > 0 {
		rep.execErrors = append(rep.execErrors, <-executeErrors)
	}
	rep.print()
	return nil
}

func drainExecuteErrors() []string {
	var out []string
	for {
		select {
		case e := <-executeErrors:
			out = append(out, e)
		default:
			return out
		}
	}
}

func runManual(rootAbs, fp string) error {
	if err := prepareRoot(rootAbs); err != nil {
		return err
	}
	if err := registerSyncRoot(rootAbs, "spike-manual-v1"); err != nil {
		return err
	}
	if err := cfapi.CreatePlaceholders(rootAbs, []cfapi.PlaceholderEntry{
		{RelPath: spikeFile, Size: 100 * 1024 * 1024, FileIdentity: []byte("spike-placeholder-identity-v1")},
	}); err != nil {
		_ = cfapi.UnregisterSyncRoot(rootAbs)
		return err
	}
	key, err := connectSyncRoot(rootAbs)
	if err != nil {
		_ = cfapi.UnregisterSyncRoot(rootAbs)
		return err
	}
	defer func() {
		disconnectSyncRoot(key)
		_ = cfapi.UnregisterSyncRoot(rootAbs)
	}()

	fmt.Printf("[manual] 同步根已就绪: %s\n", rootAbs)
	fmt.Printf("[manual] 占位符: %s（100MB）\n", fp)
	_ = exec.Command("explorer.exe", rootAbs).Start()
	fmt.Println("[manual] 已打开 Explorer。请双击 spike-100mb.bin，或用 notepad 打开确认内容。")
	fmt.Println("[manual] 每 2 秒打印一次回调计数；完成后按回车退出并清理。")

	stop := make(chan struct{})
	go func() {
		reader := bufio.NewReader(os.Stdin)
		_, _ = reader.ReadString('\n')
		close(stop)
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			goto done
		case <-ticker.C:
			fmt.Printf("[manual] FETCH_DATA 回调累计 = %d\n", atomic.LoadInt64(&callbackCount))
		case ev := <-fetchEvents:
			fmt.Printf("[manual]   ↳ FETCH_DATA PID=%d offset=%d len=%d path=%q\n",
				ev.pid, ev.offset, ev.length, ev.path)
		}
	}
done:
	fmt.Printf("[manual] 退出，累计回调=%d，CfExecute错误=%d\n",
		atomic.LoadInt64(&callbackCount), len(executeErrors))
	return nil
}

func runCleanup(rootAbs string) error {
	if err := cfapi.UnregisterSyncRoot(rootAbs); err != nil {
		fmt.Printf("[cleanup] 反注册: %v（可能未注册）\n", err)
	} else {
		fmt.Println("[cleanup] 反注册成功")
	}
	if err := os.RemoveAll(rootAbs); err != nil {
		return fmt.Errorf("RemoveAll(%s): %w", rootAbs, err)
	}
	fmt.Printf("[cleanup] 已删除 %s\n", rootAbs)
	return nil
}
