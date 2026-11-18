//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// binding_windows.go —— CldApi.dll 纯 syscall 绑定核心（SDD §4.1 ⑤ 运行时自适应）。
//
// 绑定从 Spike-1（cmd/spike-cfapi）已校正实现原样提取，回归证据见
// docs/spike-1-cfapi-report.md（8 步排查 + 13 组参数矩阵）。三条已校正的坑：
//  1. CF_SYNC_REGISTRATION 是 72 字节布局（ProviderId 按值在最后，非指针）；
//  2. 枚举真值 PARTIAL=0 / PROGRESSIVE=1 / FULL=2 / ALWAYS_FULL=3（常见旧写法 FULL=0 是错的）；
//  3. CfAPI 函数在 r1 返回 HRESULT，Proc.Call 第三返回值（GetLastError）不可用于判成败。
//
// 连接/回调/执行（CfConnectSyncRoot/CfExecute）属 T-20 水合面，暂留 spike 诊断工具，
// 本包只承载注册/占位创建/探测这组启动面绑定。
package cfapi

import (
	"fmt"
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
	procCreatePlaceholders = cldAPI.NewProc("CfCreatePlaceholders")
)

// LoadDLL 显式加载 CldApi.dll（探测第一步；失败 = 系统无云文件 API）。
func LoadDLL() error { return cldAPI.Load() }

// ---------------------------------------------------------------------------
// 常量（cldapi.h / winerror.h）
// ---------------------------------------------------------------------------

const (
	// CF_REGISTER_FLAGS
	RegisterFlagNone = 0x00000000
	// CF_REGISTER_FLAG_UPDATE（存在旧注册时更新而非拒绝）。
	RegisterFlagUpdate = 0x00000020

	// 水化/填充策略 enum 真值（cldapi.h）：PARTIAL=0 PROGRESSIVE=1 FULL=2 ALWAYS_FULL=3。
	// 旧常见写法 FULL=0/PROGRESSIVE=2 是错的，0=PARTIAL 目前不受支持 → E_INVALIDARG。
	HydrationPolicyPartial     = 0
	HydrationPolicyProgressive = 1
	HydrationPolicyFull        = 2
	HydrationPolicyAlwaysFull  = 3
	HydrationModifierNone      = 0x00000000

	// CF_POPULATION_POLICY_PRIMARY / MODIFIER
	PopulationPolicyPartial     = 0
	PopulationPolicyFull        = 1
	PopulationPolicyAlwaysFull  = 2
	PopulationPolicyNone        = 3
	PopulationModifierNone      = 0x00000000
	InSyncPolicyNone            = 0x00000000
	HardLinkPolicyNone          = 0x00000000
	CreateFlagNone              = 0x00000000
	PlaceholderCreateFlagNone   = 0x00000000
	PlaceholderCreateMarkInSync = 0x00000002
	PlaceholderCreateSupersede  = 0x00000004
	UpdateFlagDehydrate         = 0x00000004
	FileAttrArchive             = 0x00000020
	FileAttrNotContentIndexed   = 0x00002000
)

// 已知 HRESULT 常量的平台中立定义见 consts.go。

// ---------------------------------------------------------------------------
// cldapi.h 结构体（x64 布局，字段顺序与对齐严格照抄 SDK）
// ---------------------------------------------------------------------------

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
	_ = [1]struct{}{}[unsafe.Sizeof(cfPlaceholderCreateInfo{})-88]
)

// ---------------------------------------------------------------------------
// HRESULT 工具
// ---------------------------------------------------------------------------

// FailedHR 判定 r1 是否为失败 HRESULT（CfAPI 约定：r1 即 HRESULT）。
func FailedHR(r1 uintptr) bool { return int32(r1) < 0 }

// HRName 返回已知 HRESULT 的人类可读名；未知返回空串。
func HRName(hr uint32) string {
	switch hr {
	case HRCloudFileAccessDenied:
		return "E_ACCESSDENIED / ERROR_CLOUD_FILE_ACCESS_DENIED"
	case HRInvalidArg:
		return "E_INVALIDARG"
	case HRCloudFileNotSupported:
		return "ERROR_CLOUD_FILE_NOT_SUPPORTED"
	case HRCloudFileProviderNotRunning:
		return "ERROR_CLOUD_FILE_PROVIDER_NOT_RUNNING"
	case HRCloudFileNotValid:
		return "ERROR_CLOUD_FILE_NOT_VALID"
	case 0x8007017E:
		return "ERROR_CLOUD_FILE_PROCESS_TERMINATED"
	case 0x8007017F:
		return "ERROR_CLOUD_FILE_MODIFIED"
	case 0x80070180:
		return "ERROR_CLOUD_FILE_MISCORRUPTED"
	case 0x80070183:
		return "ERROR_CLOUD_FILE_VALIDATION_FAILED"
	default:
		return ""
	}
}

// HRError 把 r1 包装成带 HRESULT 与可读名的 error。
func HRError(op string, r1 uintptr) error {
	hr := uint32(int32(r1))
	if name := HRName(hr); name != "" {
		return fmt.Errorf("%s failed: HRESULT=0x%08X (%s)", op, hr, name)
	}
	return fmt.Errorf("%s failed: HRESULT=0x%08X", op, hr)
}
