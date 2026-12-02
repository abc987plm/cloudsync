//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// binding_hydrate_windows.go —— CfAPI 水合/pin 追加绑定（M3 T-20b/T-21）。
//
// 纯 windows.NewLazySystemDLL，无 cgo：CGO_ENABLED=0 的 Windows 构建同样可用。
// ABI 说明：CfAPI 全部函数在 r1 返回 HRESULT，Proc.Call 的 GetLastError 不作为判据。
// 真机待验：当前环境 CldApi.dll 探测 E_ACCESSDENIED（spike-1-cfapi-report.md:7），
// 本文件的 syscall 路径只完成工程实现，FR-43-N1 判据需在装 WinFsp 的 Win11 窗口验收。
package cfapi

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 追加函数入口（与 binding_windows.go 共用同一个 cldAPI 对象）。
var (
	procConnectSyncRoot    = cldAPI.NewProc("CfConnectSyncRoot")
	procDisconnectSyncRoot = cldAPI.NewProc("CfDisconnectSyncRoot")
	procExecute            = cldAPI.NewProc("CfExecute")
	procReportProgress     = cldAPI.NewProc("CfReportProviderProgress")
	procGetPlaceholderInfo = cldAPI.NewProc("CfGetPlaceholderInfo")
	procSetPinState        = cldAPI.NewProc("CfSetPinState")
	procRevertPlaceholder  = cldAPI.NewProc("CfRevertPlaceholder")
	procUpdatePlaceholder  = cldAPI.NewProc("CfUpdatePlaceholder")
)

// pin 状态（cldapi.h CF_PIN_STATE）。
const (
	pinStateUnspecified int32 = 0
	pinStatePinned      int32 = 1
	pinStateUnpinned    int32 = 2
	// pinStateExclude/pinStateInclude 为 3/4，本批不使用。
)

const (
	setPinFlagNone      = 0x00000000
	revertFlagNone      = 0x00000000
	placeholderInfoStd  = 1   // CF_PLACEHOLDER_INFO_STANDARD
	placeholderInfoSize = 128 // 足够容纳 CF_PLACEHOLDER_STANDARD_INFO（PinState @32）
)

// cfCallbackRegistration 对应 CF_CALLBACK_REGISTRATION（x64 16 字节）。
// Type 是 CF_CALLBACK_TYPE enum；Callback 是 CF_CALLBACK 函数指针（按值）。
type cfCallbackRegistration struct {
	callbackType uint32
	_            uint32
	callback     uintptr
}

var _ = [1]struct{}{}[unsafe.Sizeof(cfCallbackRegistration{})-16]

// connectSyncRoot 连接同步根（CF_CONNECT_FLAG_NONE）。
func connectSyncRoot(root string, ctx *callbackContext) (uint64, error) {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0, err
	}
	var key uint64
	table := &connectCallbackTable[0]
	r1, _, _ := procConnectSyncRoot.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(table)),
		uintptr(unsafe.Pointer(ctx)),
		0, // CF_CONNECT_FLAG_NONE
		uintptr(unsafe.Pointer(&key)),
	)
	if FailedHR(r1) {
		return 0, HRError("CfConnectSyncRoot", r1)
	}
	// 回调表与 ctx 由 Connection 持有至 Close，不能被 GC 提前回收。
	keepAlive(table)
	keepAlive(ctx)
	return key, nil
}

// disconnectSyncRoot 断开连接。
func disconnectSyncRoot(key uint64) error {
	if key == 0 {
		return nil
	}
	r1, _, _ := procDisconnectSyncRoot.Call(uintptr(key))
	if FailedHR(r1) {
		return HRError("CfDisconnectSyncRoot", r1)
	}
	return nil
}

// reportProgress 上报 CF_OPERATION_TYPE_TRANSFER_DATA 的进度。
func reportProgress(connKey, transferKey uint64, done int64) error {
	r1, _, _ := procReportProgress.Call(
		uintptr(connKey), uintptr(transferKey), uintptr(done))
	if FailedHR(r1) {
		return HRError("CfReportProviderProgress", r1)
	}
	return nil
}

// getPlaceholderPin 读取 CF_PLACEHOLDER_STANDARD_INFO.PinState（偏移 32）。
func getPlaceholderPin(path string) (int32, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	buf := make([]byte, placeholderInfoSize)
	var returned uint32
	r1, _, _ := procGetPlaceholderInfo.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(placeholderInfoStd),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(uint32(len(buf))),
		uintptr(unsafe.Pointer(&returned)),
	)
	if FailedHR(r1) {
		return 0, HRError("CfGetPlaceholderInfo", r1)
	}
	if returned < 36 {
		return 0, HRError("CfGetPlaceholderInfo(short buffer)", 0x80070057)
	}
	return *(*int32)(unsafe.Pointer(uintptr(unsafe.Pointer(&buf[0])) + 32)), nil
}

// setPlaceholderPin 设置 pin 状态（CfSetPinState）。
func setPlaceholderPin(path string, state int32) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	r1, _, _ := procSetPinState.Call(
		uintptr(unsafe.Pointer(p)), uintptr(state), uintptr(setPinFlagNone), 0)
	if FailedHR(r1) {
		return HRError("CfSetPinState", r1)
	}
	return nil
}

// revertPlaceholder 把占位符恢复为"未水合"（CfRevertPlaceholder）。
func revertPlaceholder(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	r1, _, _ := procRevertPlaceholder.Call(
		uintptr(unsafe.Pointer(p)), uintptr(revertFlagNone), 0)
	if FailedHR(r1) {
		return HRError("CfRevertPlaceholder", r1)
	}
	return nil
}

// dehydratePlaceholder 用 CfUpdatePlaceholder(DEHYDRATE) 清空内容并保留占位。
func dehydratePlaceholder(path string, size, mtimeMs int64) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// 脱水只改标志位，不覆盖元数据：传 nil 让系统保留现有 FILE_BASIC_INFO / identity。
	// 真机窗口需验证 size/mtime 是否保持（当前环境无法验证）。
	_ = size
	_ = mtimeMs
	r1, _, _ := procUpdatePlaceholder.Call(
		uintptr(unsafe.Pointer(p)),
		0, // CF_FS_METADATA* nil
		0, // FileIdentity nil
		0, // FileIdentityLength
		0, // FileSize* nil
		uintptr(UpdateFlagDehydrate),
		0, // Context
	)
	if FailedHR(r1) {
		return HRError("CfUpdatePlaceholder(dehydrate)", r1)
	}
	return nil
}

// executeOperation 是 CfExecute 的最小封装（预留给 TRANSFER_DATA 回调）。
func executeOperation(opInfo, opParams unsafe.Pointer) error {
	r1, _, _ := procExecute.Call(uintptr(opInfo), uintptr(opParams))
	if FailedHR(r1) {
		return HRError("CfExecute", r1)
	}
	return nil
}

// keepAlive 防止传入指针在函数返回前被 GC 回收（回调表/上下文在连接期内有效）。
func keepAlive(v any) { runtime.KeepAlive(v) }
