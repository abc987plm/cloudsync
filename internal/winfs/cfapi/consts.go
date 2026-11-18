// SPDX-License-Identifier: AGPL-3.0-or-later
// consts.go —— 平台中立常量：已知 HRESULT 与探测判定理由文案。
package cfapi

// 已知 HRESULT（HRESULT_FROM_WIN32(ERROR_CLOUD_FILE_*) / 常见 COM 错误）。
const (
	HRCloudFileAccessDenied       uint32 = 0x80070005 // E_ACCESSDENIED / ERROR_CLOUD_FILE_ACCESS_DENIED
	HRInvalidArg                  uint32 = 0x80070057 // E_INVALIDARG
	HRCloudFileProviderNotRunning uint32 = 0x8007017B // ERROR_CLOUD_FILE_PROVIDER_NOT_RUNNING
	HRCloudFileNotSupported       uint32 = 0x8007017C // ERROR_CLOUD_FILE_NOT_SUPPORTED
	HRCloudFileNotValid           uint32 = 0x8007017D
)

// 探测判定理由文案（固定，UI/诊断包/测试共用）。
const (
	ReasonAvailable       = "CfRegisterSyncRoot 试注册成功"
	ReasonDLLMissing      = "CldApi.dll 加载失败（系统无云文件 API）"
	ReasonAccessDenied    = "驱动进程级拒绝（E_ACCESSDENIED，组策略/环境限制）"
	ReasonNotSupported    = "系统不支持云文件占位（ERROR_CLOUD_FILE_NOT_SUPPORTED）"
	ReasonProviderNotRun  = "云文件驱动未运行（ERROR_CLOUD_FILE_PROVIDER_NOT_RUNNING）"
	ReasonOtherHRESULT    = "注册失败（未分类 HRESULT，保守判定不可用）"
	ReasonNonWindows      = "非 Windows 平台不支持 CfAPI"
	ReasonProbePathFailed = "探测目录创建失败"
)
