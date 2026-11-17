//go:build windows

// cmd/spike-cfapi/cfapi_windows.go
//
// Spike-1 CfAPI 纯 syscall 绑定 + 客观验证逻辑（SDD §16 R1,L4933）。
// CldApi.dll 是 __stdcall 导出，用 windows.NewLazySystemDLL 调用，不需要 cgo。
// 所有结构布局按 Windows SDK cldapi.h（x64）逐字节对齐，StructSize 用 unsafe.Sizeof 取值。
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

	"golang.org/x/sys/windows"
)

// ---------------------------------------------------------------------------
// DLL 与函数入口
// ---------------------------------------------------------------------------

var cldAPI = windows.NewLazySystemDLL("CldApi.dll")

var (
	procRegisterSyncRoot   = cldAPI.NewProc("CfRegisterSyncRoot")
	procUnregisterSyncRoot = cldAPI.NewProc("CfUnregisterSyncRoot")
	procConnectSyncRoot    = cldAPI.NewProc("CfConnectSyncRoot")
	procDisconnectSyncRoot = cldAPI.NewProc("CfDisconnectSyncRoot")
	procCreatePlaceholders = cldAPI.NewProc("CfCreatePlaceholders")
	procUpdatePlaceholder  = cldAPI.NewProc("CfUpdatePlaceholder")
	procExecute            = cldAPI.NewProc("CfExecute")
)

// ---------------------------------------------------------------------------
// 常量（cldapi.h / winerror.h）
// ---------------------------------------------------------------------------

const (
	// CF_REGISTER_FLAGS
	cfRegisterFlagNone = 0x00000000

	// 水化/填充策略 enum 真值（cldapi.h）：PARTIAL=0 PROGRESSIVE=1 FULL=2 ALWAYS_FULL=3。
	// 旧常见写法 FULL=0/PROGRESSIVE=2 是错的，0=PARTIAL 目前不受支持 → E_INVALIDARG。
	cfHydrationPolicyPartial     = 0
	cfHydrationPolicyProgressive = 1
	cfHydrationPolicyFull        = 2
	cfHydrationPolicyAlwaysFull  = 3
	cfHydrationModifierNone      = 0x00000000

	// CF_POPULATION_POLICY_PRIMARY / MODIFIER
	cfPopulationPolicyPartial = 0
	cfPopulationPolicyFull    = 1
	cfPopulationModifierNone  = 0x00000000

	// CF_INSYNC_POLICY / CF_HARDLINK_POLICY（本 spike 不启用任何跟踪位）
	cfInSyncPolicyNone   = 0x00000000
	cfHardLinkPolicyNone = 0x00000000

	// CF_CREATE_FLAGS / CF_PLACEHOLDER_CREATE_FLAGS
	cfCreateFlagNone                  = 0x00000000
	cfPlaceholderCreateFlagNone       = 0x00000000
	cfPlaceholderCreateFlagMarkInSync = 0x00000002
	cfPlaceholderCreateFlagSupersede  = 0x00000004

	// CF_UPDATE_FLAGS
	cfUpdateFlagDehydrate = 0x00000004

	// CF_CONNECT_FLAGS
	cfConnectFlagNone = 0x00000000

	// CF_CALLBACK_TYPE（只需 FETCH_DATA）
	cfCallbackTypeNone      = 0x00000000
	cfCallbackTypeFetchData = 0x00000001

	// CF_OPERATION_TYPE
	cfOperationTypeTransferData = 0x00000002

	// 文件属性：普通存档文件 + 不被索引器索引（降低后台回源风险）
	cfFileAttrArchive           = 0x00000020
	cfFileAttrNotContentIndexed = 0x00002000
)

// 已知 HRESULT（HRESULT_FROM_WIN32(ERROR_CLOUD_FILE_*)）。
const (
	hrCloudFileNotSupported       uint32 = 0x8007017C // ERROR_CLOUD_FILE_NOT_SUPPORTED
	hrCloudFileProviderNotRunning uint32 = 0x8007017B // ERROR_CLOUD_FILE_PROVIDER_NOT_RUNNING
	hrCloudFileNotValid           uint32 = 0x8007017D
	hrCloudFileProcessTerminated  uint32 = 0x8007017E
	hrCloudFileModified           uint32 = 0x8007017F
	hrCloudFileMiscorrupted       uint32 = 0x80070180
	hrCloudFileValidationFailed   uint32 = 0x80070183
)

// ---------------------------------------------------------------------------
// cldapi.h 结构体（x64 布局，字段顺序与对齐严格照抄 SDK）
// ---------------------------------------------------------------------------

// cfConnectionKey 对应 CF_CONNECTION_KEY（LONG longPart[4]，16 字节，4 对齐）。
type cfConnectionKey struct {
	parts [4]int32
}

// cfSyncRegistration 对应 CF_SYNC_REGISTRATION（x64 共 72 字节）。
// 字段顺序严格照 cldapi.h：StructSize/ProviderName/ProviderVersion/
// SyncRootIdentity/SyncRootIdentityLength/FileIdentity/FileIdentityLength/ProviderId。
// 注意 ProviderId 是 GUID **按值**（最后一个字段），不是指针。
type cfSyncRegistration struct {
	structSize             uint32
	_                      uint32
	providerName           *uint16
	providerVersion        *uint16
	syncRootIdentity       unsafe.Pointer
	syncRootIdentityLength uint32
	_                      uint32
	fileIdentity           unsafe.Pointer
	fileIdentityLength     uint32
	providerID             windows.GUID // 按值，4 对齐，紧随 FileIdentityLength @52
	_                      uint32       // 结构体整体 8 对齐，尾部补到 72
}

// cfHydrationPolicy 对应 CF_HYDRATION_POLICY（两个 enum，各 4 字节）。
type cfHydrationPolicy struct {
	primary  uint32
	modifier uint32
}

// cfPopulationPolicy 对应 CF_POPULATION_POLICY。
type cfPopulationPolicy struct {
	primary  uint32
	modifier uint32
}

// cfSyncPolicies 对应 CF_SYNC_POLICIES（28 字节经典布局，兼容 Win10 1709+）。
type cfSyncPolicies struct {
	structSize uint32
	hydration  cfHydrationPolicy
	population cfPopulationPolicy
	inSync     uint32
	hardLink   uint32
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

// cfFileIdentity 对应 CF_FILE_IDENTITY（Buffer@0, Length@8, pad@12 → 16 字节）。
type cfFileIdentity struct {
	buffer unsafe.Pointer
	length uint32
	_      uint32
}

// cfFileBasicInfo 对应 FILE_BASIC_INFO（40 字节）。
type cfFileBasicInfo struct {
	creationTime   int64
	lastAccessTime int64
	lastWriteTime  int64
	changeTime     int64
	fileAttributes uint32
	_              uint32
}

// cfFsMetadata 对应 CF_FS_METADATA（48 字节）。
type cfFsMetadata struct {
	basicInfo cfFileBasicInfo
	fileSize  int64
}

// cfPlaceholderCreateInfo 对应 CF_PLACEHOLDER_CREATE_INFO（88 字节）。
type cfPlaceholderCreateInfo struct {
	relativeFileName *uint16
	fileIdentity     cfFileIdentity
	fsMetadata       cfFsMetadata
	flags            uint32
	result           uint32 // HRESULT
	createHandle     uintptr
}

// ---------------------------------------------------------------------------
// 编译期结构尺寸自检（防止结构体改动导致 ABI 漂移）
// ---------------------------------------------------------------------------

var (
	_ = [1]struct{}{}[unsafe.Sizeof(cfSyncRegistration{})-72]
	_ = [1]struct{}{}[unsafe.Sizeof(cfSyncPolicies{})-28]
	_ = [1]struct{}{}[unsafe.Sizeof(cfOperationInfo{})-40]
	_ = [1]struct{}{}[unsafe.Sizeof(cfTransferDataParams{})-32]
	_ = [1]struct{}{}[unsafe.Sizeof(cfPlaceholderCreateInfo{})-88]
)

// ---------------------------------------------------------------------------
// HRESULT 工具
// ---------------------------------------------------------------------------

func failedHR(r1 uintptr) bool { return int32(r1) < 0 }

func hrName(hr uint32) string {
	switch hr {
	case 0x80070005:
		return "E_ACCESSDENIED / ERROR_CLOUD_FILE_ACCESS_DENIED"
	case 0x80070057:
		return "E_INVALIDARG"
	case hrCloudFileNotSupported:
		return "ERROR_CLOUD_FILE_NOT_SUPPORTED"
	case hrCloudFileProviderNotRunning:
		return "ERROR_CLOUD_FILE_PROVIDER_NOT_RUNNING"
	case hrCloudFileNotValid:
		return "ERROR_CLOUD_FILE_NOT_VALID"
	case hrCloudFileProcessTerminated:
		return "ERROR_CLOUD_FILE_PROCESS_TERMINATED"
	case hrCloudFileModified:
		return "ERROR_CLOUD_FILE_MODIFIED"
	case hrCloudFileMiscorrupted:
		return "ERROR_CLOUD_FILE_MISCORRUPTED"
	case hrCloudFileValidationFailed:
		return "ERROR_CLOUD_FILE_VALIDATION_FAILED"
	default:
		return ""
	}
}

func hrError(op string, r1 uintptr) error {
	hr := uint32(int32(r1))
	name := hrName(hr)
	if name != "" {
		return fmt.Errorf("%s failed: HRESULT=0x%08X (%s)", op, hr, name)
	}
	return fmt.Errorf("%s failed: HRESULT=0x%08X", op, hr)
}

// ---------------------------------------------------------------------------
// 稳定 ProviderId 与假数据
// ---------------------------------------------------------------------------

// spikeProviderID 是硬编码固定 GUID：验证判据④「卸载重装后注册可复用」必须稳定。
var spikeProviderID = windows.GUID{
	Data1: 0x5A17C0DE,
	Data2: 0x4B2D,
	Data3: 0x4E8F,
	Data4: [8]byte{0x9A, 0x3C, 0x6E, 0xF1, 0x27, 0x58, 0xD0, 0x4B},
}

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
		if failedHR(r1) {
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
// CfAPI 调用封装
// ---------------------------------------------------------------------------

func registerSyncRoot(rootUTF16 *uint16, identity string) error {
	providerName, _ := windows.UTF16PtrFromString("CloudSync Spike1")
	providerVer, _ := windows.UTF16PtrFromString("1.0.0")
	identUTF16, _ := windows.UTF16PtrFromString(identity)

	// SyncRootIdentityLength 单位是**字节**：UTF-16 字符串需 len*2。
	identLen := uint32(len(identity) * 2)
	reg := cfSyncRegistration{
		structSize:             uint32(unsafe.Sizeof(cfSyncRegistration{})),
		providerName:           providerName,
		providerVersion:        providerVer,
		syncRootIdentity:       unsafe.Pointer(identUTF16),
		syncRootIdentityLength: identLen,
		fileIdentity:           nil,
		fileIdentityLength:     0,
		providerID:             spikeProviderID, // 按值
	}
	pol := cfSyncPolicies{
		structSize: uint32(unsafe.Sizeof(cfSyncPolicies{})),
		hydration: cfHydrationPolicy{
			primary:  cfHydrationPolicyProgressive,
			modifier: cfHydrationModifierNone,
		},
		population: cfPopulationPolicy{
			primary:  cfPopulationPolicyPartial,
			modifier: cfPopulationModifierNone,
		},
		inSync:   cfInSyncPolicyNone,
		hardLink: cfHardLinkPolicyNone,
	}
	r1, _, _ := procRegisterSyncRoot.Call(
		uintptr(unsafe.Pointer(rootUTF16)),
		uintptr(unsafe.Pointer(&reg)),
		uintptr(unsafe.Pointer(&pol)),
		cfRegisterFlagNone,
	)
	if failedHR(r1) {
		return hrError("CfRegisterSyncRoot", r1)
	}
	runtime.KeepAlive(reg)
	runtime.KeepAlive(pol)
	return nil
}

// cfSyncPolicies32 是含第 6 字段 PlaceholderManagement 的新版布局（Win10 1809+ SDK）。
// 新版 OS 会按 StructSize 校验；部分构建对 28 字节旧布局返回 E_INVALIDARG。
type cfSyncPolicies32 struct {
	structSize            uint32
	hydration             cfHydrationPolicy
	population            cfPopulationPolicy
	inSync                uint32
	hardLink              uint32
	placeholderManagement uint32
}

// diagRegister 尝试多种注册参数组合，返回每个组合的 HRESULT，用于定位 E_INVALIDARG 根因。
func diagRegister(rootUTF16 *uint16) {
	// 打印路径与卷信息，排除路径/卷类型问题。
	rootStr := windows.UTF16PtrToString(rootUTF16)
	fmt.Printf("[diag] 同步根路径: %q\n", rootStr)
	var volPath [windows.MAX_PATH]uint16
	if err := windows.GetVolumePathName(rootUTF16, &volPath[0], uint32(len(volPath))); err != nil {
		fmt.Printf("[diag] GetVolumePathName 失败: %v\n", err)
	} else {
		var volName, fsName [windows.MAX_PATH]uint16
		mp := windows.UTF16PtrToString(&volPath[0])
		mpUTF16, _ := windows.UTF16PtrFromString(mp)
		if err := windows.GetVolumeInformation(mpUTF16, &volName[0], uint32(len(volName)),
			nil, nil, nil, &fsName[0], uint32(len(fsName))); err != nil {
			fmt.Printf("[diag] GetVolumeInformation 失败: %v\n", err)
		} else {
			fmt.Printf("[diag] 挂载点=%q 卷标=%q 文件系统=%q\n",
				mp, windows.UTF16PtrToString(&volName[0]), windows.UTF16PtrToString(&fsName[0]))
		}
	}
	if fi, err := os.Stat(rootStr); err != nil {
		fmt.Printf("[diag] 目录状态: %v\n", err)
	} else {
		fmt.Printf("[diag] 目录状态: IsDir=%v\n", fi.IsDir())
	}
	// 先尝试反注册并打印结果：若不是"未注册"，说明有旧注册占用该路径。
	preUnreg := unregisterSyncRoot(rootUTF16)
	fmt.Printf("[diag] 预反注册结果: %v\n", preUnreg)

	// 验证进程对同步根是否具备 CfAPI 要求的 WRITE_DATA / WRITE_DAC。
	dirHandle, derr := windows.CreateFile(rootUTF16,
		windows.FILE_WRITE_DATA|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if derr != nil {
		fmt.Printf("[diag] CreateFile(WRITE_DATA|WRITE_DAC) 失败: %v → 这是 ACCESS_DENIED 根因\n", derr)
	} else {
		fmt.Printf("[diag] CreateFile(WRITE_DATA|WRITE_DAC) OK handle=%d\n", dirHandle)
		windows.CloseHandle(dirHandle)
	}

	providerName, _ := windows.UTF16PtrFromString("CloudSync Spike1")
	providerVer, _ := windows.UTF16PtrFromString("1.0.0")
	ident, _ := windows.UTF16PtrFromString("spike-diag")
	pr := cfSyncRegistration{
		structSize:             uint32(unsafe.Sizeof(cfSyncRegistration{})),
		providerName:           providerName,
		providerVersion:        providerVer,
		syncRootIdentity:       unsafe.Pointer(ident),
		syncRootIdentityLength: uint32(len("spike-diag") * 2), // UTF-16 字节数
		fileIdentity:           nil,
		fileIdentityLength:     0,
		providerID:             spikeProviderID,
	}
	prNoIdent := pr
	prNoIdent.syncRootIdentity = nil
	prNoIdent.syncRootIdentityLength = 0

	pol28 := cfSyncPolicies{
		structSize: 28,
		hydration:  cfHydrationPolicy{primary: cfHydrationPolicyProgressive},
		population: cfPopulationPolicy{primary: cfPopulationPolicyPartial},
	}
	pol28Full := cfSyncPolicies{
		structSize: 28,
		hydration:  cfHydrationPolicy{primary: cfHydrationPolicyFull},
		population: cfPopulationPolicy{primary: cfPopulationPolicyFull},
	}
	pol32 := cfSyncPolicies32{
		structSize:            uint32(unsafe.Sizeof(cfSyncPolicies32{})),
		hydration:             cfHydrationPolicy{primary: cfHydrationPolicyProgressive},
		population:            cfPopulationPolicy{primary: cfPopulationPolicyPartial},
		placeholderManagement: 0,
	}

	// 追加：贴近微软官方示例的变体（ProviderId 全 0 = 让平台按 ProviderName 生成）。
	prZeroGUID := prNoIdent
	prZeroGUID.providerID = windows.GUID{}
	polAlwaysFull := cfSyncPolicies{
		structSize: 28,
		hydration:  cfHydrationPolicy{primary: cfHydrationPolicyAlwaysFull},
		population: cfPopulationPolicy{primary: 2}, // ALWAYS_FULL population
	}

	type variant struct {
		name   string
		reg    *cfSyncRegistration
		polPtr uintptr
		flags  uint32
	}
	variants := []variant{
		{"28B/progressive/partial/flags0", &pr, uintptr(unsafe.Pointer(&pol28)), 0},
		{"28B/full/full/flags0", &pr, uintptr(unsafe.Pointer(&pol28Full)), 0},
		{"28B/progressive/noIdent/flags0", &prNoIdent, uintptr(unsafe.Pointer(&pol28)), 0},
		{"32B/progressive/partial/flags0", &pr, uintptr(unsafe.Pointer(&pol32)), 0},
		{"32B/full/full/flags0", &pr, uintptr(unsafe.Pointer(&pol32)), 0},
		{"32B/progressive/noIdent/flags0", &prNoIdent, uintptr(unsafe.Pointer(&pol32)), 0},
		{"32B/progressive/flags disable-pop-root", &pr, uintptr(unsafe.Pointer(&pol32)), 0x00000001},
		{"32B/progressive/flags mark-in-sync", &pr, uintptr(unsafe.Pointer(&pol32)), 0x00000002},
		{"MS-sample:noIdent/zeroGUID/full/partial/flags0", &prZeroGUID, uintptr(unsafe.Pointer(&pol28Full)), 0},
		{"MS-sample:noIdent/zeroGUID/alwaysfull/mark-insync", &prZeroGUID, uintptr(unsafe.Pointer(&polAlwaysFull)), 0x00000002},
		{"MS-sample:noIdent/fixedGUID/full/partial/mark-insync", &prNoIdent, uintptr(unsafe.Pointer(&pol28Full)), 0x00000002},
		{"UPDATE:noIdent/fixedGUID/full/partial", &prNoIdent, uintptr(unsafe.Pointer(&pol28Full)), 0x00000020},
		{"UPDATE:withIdent/fixedGUID/progressive/partial", &pr, uintptr(unsafe.Pointer(&pol28)), 0x00000020},
	}

	fmt.Println("========== CfRegisterSyncRoot 参数矩阵诊断 ==========")
	for _, v := range variants {
		r1, _, _ := procRegisterSyncRoot.Call(
			uintptr(unsafe.Pointer(rootUTF16)),
			uintptr(unsafe.Pointer(v.reg)),
			v.polPtr,
			uintptr(v.flags),
		)
		res := "OK"
		if failedHR(r1) {
			res = hrError("hr", r1).Error()
		}
		fmt.Printf("  %-42s -> %s\n", v.name, res)
		if !failedHR(r1) {
			_ = unregisterSyncRoot(rootUTF16)
		}
	}
	fmt.Println("=====================================================")
}

var activeCallbackTable []cfCallbackRegistration // 保活：OS 持有该表指针

func connectSyncRoot(rootUTF16 *uint16) (*cfConnectionKey, error) {
	if fetchCallback == 0 {
		fetchCallback = windows.NewCallback(onFetchData)
	}
	activeCallbackTable = []cfCallbackRegistration{
		{callbackType: cfCallbackTypeFetchData, callback: fetchCallback},
		{callbackType: cfCallbackTypeNone, callback: 0}, // 终止项
	}
	var key *cfConnectionKey
	r1, _, _ := procConnectSyncRoot.Call(
		uintptr(unsafe.Pointer(rootUTF16)),
		uintptr(unsafe.Pointer(&activeCallbackTable[0])),
		0, // CallbackContext
		cfConnectFlagNone,
		uintptr(unsafe.Pointer(&key)),
	)
	if failedHR(r1) {
		return nil, hrError("CfConnectSyncRoot", r1)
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

func unregisterSyncRoot(rootUTF16 *uint16) error {
	r1, _, _ := procUnregisterSyncRoot.Call(uintptr(unsafe.Pointer(rootUTF16)))
	if failedHR(r1) {
		return hrError("CfUnregisterSyncRoot", r1)
	}
	return nil
}

// createPlaceholder 在同步根下建一个 100MB 占位符。
func createPlaceholder(rootUTF16 *uint16, relName string, size int64, supersede bool) error {
	relUTF16, _ := windows.UTF16PtrFromString(relName)
	idBytes := []byte("spike-placeholder-identity-v1")
	flags := uint32(cfPlaceholderCreateFlagMarkInSync)
	if supersede {
		flags |= cfPlaceholderCreateFlagSupersede
	}
	info := cfPlaceholderCreateInfo{
		relativeFileName: relUTF16,
		fileIdentity: cfFileIdentity{
			buffer: unsafe.Pointer(&idBytes[0]),
			length: uint32(len(idBytes)),
		},
		fsMetadata: cfFsMetadata{
			basicInfo: cfFileBasicInfo{
				fileAttributes: cfFileAttrArchive | cfFileAttrNotContentIndexed,
			},
			fileSize: size,
		},
		flags:  flags,
		result: 0,
	}
	var processed uint32
	r1, _, _ := procCreatePlaceholders.Call(
		uintptr(unsafe.Pointer(rootUTF16)),
		uintptr(unsafe.Pointer(&info)),
		1,
		cfCreateFlagNone,
		uintptr(unsafe.Pointer(&processed)),
	)
	if failedHR(r1) {
		return hrError("CfCreatePlaceholders", r1)
	}
	if failedHR(uintptr(info.result)) {
		return hrError("CfCreatePlaceholders(entry)", uintptr(info.result))
	}
	if processed != 1 {
		return fmt.Errorf("CfCreatePlaceholders processed=%d, want 1", processed)
	}
	runtime.KeepAlive(idBytes)
	runtime.KeepAlive(info)
	return nil
}

// dehydratePlaceholder 通过 CfUpdatePlaceholder(DEHYDRATE) 让占位符重新变为未水合。
func dehydratePlaceholder(filePath string) error {
	p, _ := windows.UTF16PtrFromString(filePath)
	// DehydrateTimestamp：用当前时间填一个合法 FILETIME。
	ft := windows.Filetime{}
	now := time.Now().UnixNano()/100 - 116444736000000000 // FILETIME since 1601
	ft.LowDateTime = uint32(now)
	ft.HighDateTime = uint32(uint64(now) >> 32)
	r1, _, _ := procUpdatePlaceholder.Call(
		uintptr(unsafe.Pointer(p)),
		0, // FsMetadata = NULL
		0, // FileIdentity = NULL
		0,
		uintptr(unsafe.Pointer(&ft)),
		cfUpdateFlagDehydrate,
		0, // UpdateHandle = NULL
	)
	if failedHR(r1) {
		return hrError("CfUpdatePlaceholder(dehydrate)", r1)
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
	if err := cldAPI.Load(); err != nil {
		return fmt.Errorf("加载 CldApi.dll 失败: %w", err)
	}
	if rootFlag == "" {
		rootFlag = filepath.Join(os.TempDir(), "cloudsync-spike1")
	}
	rootAbs, err := filepath.Abs(rootFlag)
	if err != nil {
		return err
	}
	rootUTF16, err := windows.UTF16PtrFromString(rootAbs)
	if err != nil {
		return err
	}
	fp := filepath.Join(rootAbs, spikeFile)

	switch strings.ToLower(mode) {
	case "verify":
		return runVerify(rootAbs, rootUTF16, fp)
	case "manual":
		return runManual(rootAbs, rootUTF16, fp)
	case "cleanup":
		return runCleanup(rootAbs, rootUTF16, fp)
	case "diag":
		if err := prepareRoot(rootAbs, rootUTF16); err != nil {
			return err
		}
		diagRegister(rootUTF16)
		return nil
	default:
		return fmt.Errorf("未知模式 %q（可用: verify | manual | cleanup | diag）", mode)
	}
}

// prepareRoot 建目录；若已有同步根注册则先尝试反注册（保证可重复运行）。
func prepareRoot(rootAbs string, rootUTF16 *uint16) error {
	if err := os.MkdirAll(rootAbs, 0o755); err != nil {
		return fmt.Errorf("MkdirAll: %w", err)
	}
	_ = unregisterSyncRoot(rootUTF16) // 幂等：未注册时返回错误可忽略
	return nil
}

func runVerify(rootAbs string, rootUTF16 *uint16, fp string) error {
	rep := &verifyReport{root: rootAbs, filePath: fp}
	if err := prepareRoot(rootAbs, rootUTF16); err != nil {
		return err
	}
	if err := registerSyncRoot(rootUTF16, "spike-verify-v1"); err != nil {
		return err
	}
	fmt.Println("[setup] CfRegisterSyncRoot OK")

	if err := createPlaceholder(rootUTF16, spikeFile, 100*1024*1024, false); err != nil {
		_ = unregisterSyncRoot(rootUTF16)
		return err
	}
	fmt.Println("[setup] CfCreatePlaceholders OK (100MB)")

	key, err := connectSyncRoot(rootUTF16)
	if err != nil {
		_ = unregisterSyncRoot(rootUTF16)
		return err
	}
	fmt.Println("[setup] CfConnectSyncRoot OK")
	defer func() {
		disconnectSyncRoot(key)
		_ = unregisterSyncRoot(rootUTF16)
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
	if err := unregisterSyncRoot(rootUTF16); err != nil {
		rep.add("④", "卸载重装后注册可复用", false, "反注册失败: "+err.Error())
	} else if err := registerSyncRoot(rootUTF16, "spike-verify-v2"); err != nil {
		rep.add("④", "卸载重装后注册可复用", false, "重注册失败: "+err.Error())
	} else {
		key2, err2 := connectSyncRoot(rootUTF16)
		if err2 != nil {
			rep.add("④", "卸载重装后注册可复用", false, "重连失败: "+err2.Error())
		} else {
			// 旧占位符可能因反注册被废弃，用 SUPERSEDE 重建后验证水合链路。
			if err := createPlaceholder(rootUTF16, spikeFile, 100*1024*1024, true); err != nil {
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

func runManual(rootAbs string, rootUTF16 *uint16, fp string) error {
	if err := prepareRoot(rootAbs, rootUTF16); err != nil {
		return err
	}
	if err := registerSyncRoot(rootUTF16, "spike-manual-v1"); err != nil {
		return err
	}
	if err := createPlaceholder(rootUTF16, spikeFile, 100*1024*1024, false); err != nil {
		_ = unregisterSyncRoot(rootUTF16)
		return err
	}
	key, err := connectSyncRoot(rootUTF16)
	if err != nil {
		_ = unregisterSyncRoot(rootUTF16)
		return err
	}
	defer func() {
		disconnectSyncRoot(key)
		_ = unregisterSyncRoot(rootUTF16)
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

func runCleanup(rootAbs string, rootUTF16 *uint16, fp string) error {
	_ = fp
	if err := unregisterSyncRoot(rootUTF16); err != nil {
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
