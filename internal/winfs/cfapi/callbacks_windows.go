//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// callbacks_windows.go —— CfAPI 回调表与快进快出投递（M3 T-20b）。
//
// 硬约束（SDD §4.1/§7）：回调只做「解析 + 投递」，1ms 内返回；panic 必须 recover；
// 任何 IO 都在 hydration.go 的后台 worker 里做。回调不调用 CfExecute，
// 避免在他线程栈上做重活；进度上报由 FetchHandler 显式调用 ReportProgress。
package cfapi

import (
	"log/slog"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CF_CALLBACK_TYPE 真值（cldapi.h CF_CALLBACK_TYPE）；0 保留给 VALIDATE_DATA。
const (
	callbackTypeValidateData           = 0
	callbackTypeFetchData              = 1
	callbackTypeFetchPlaceholders      = 3
	callbackTypeNotifyFileHandleClosed = 11
)

// callbackInfoHead 是 CF_CALLBACK_INFO 的 x64 前 120 字节（只取本包需要的字段）。
// 不声明完整结构是为了避免 SDK 版本差异导致的整体尺寸漂移；字段偏移按 x64 ABI：
// StructSize@0 / ConnectionKey@8 / CallbackContext@16 / ... / NormalizedPath@104 / TransferKey@112。
type callbackInfoHead struct {
	structSize             uint32
	_                      uint32
	connectionKey          uint64
	callbackContext        unsafe.Pointer
	volumeGuidName         unsafe.Pointer
	volumeDosName          unsafe.Pointer
	volumeSerialNumber     uint32
	_                      uint32
	syncRootFileID         int64
	syncRootIdentity       unsafe.Pointer
	syncRootIdentityLength uint32
	_                      uint32
	fileID                 int64
	fileSize               int64
	fileIdentity           unsafe.Pointer
	fileIdentityLength     uint32
	_                      uint32
	normalizedPath         *uint16
	transferKey            int64
}

var _ = [1]struct{}{}[unsafe.Sizeof(callbackInfoHead{})-120]

// fetchDataParamsHead 对应 CF_CALLBACK_PARAMETERS 的 FETCH_DATA 分支前 24 字节。
type fetchDataParamsHead struct {
	paramSize uint32
	_         uint32
	offset    int64
	length    int64
}

// 函数指针只构造一次；windows.NewCallback 返回的地址在进程生命周期内有效。
var (
	fetchDataCallbackPtr         = windows.NewCallback(fetchDataCallback)
	fetchPlaceholdersCallbackPtr = windows.NewCallback(fetchPlaceholdersCallback)
	fileHandleClosedCallbackPtr  = windows.NewCallback(fileHandleClosedCallback)
	noopCallbackPtr              = windows.NewCallback(noopCallback)
)

// connectCallbackTable 是传给 CfConnectSyncRoot 的 12 项回调表。
// 未实现的回调统一指向 noop，绝不返回"成功但什么都不做"的假语义给已登记的回调类型。
var connectCallbackTable = [12]cfCallbackRegistration{
	{callbackTypeValidateData, 0, noopCallbackPtr},
	{callbackTypeFetchData, 0, fetchDataCallbackPtr},
	{2, 0, noopCallbackPtr}, // CANCEL_FETCH_DATA
	{callbackTypeFetchPlaceholders, 0, fetchPlaceholdersCallbackPtr},
	{4, 0, noopCallbackPtr},  // CANCEL_FETCH_PLACEHOLDERS
	{5, 0, noopCallbackPtr},  // POPULATE_VIRTUALIZATION_INSTANCE
	{6, 0, noopCallbackPtr},  // CANCEL_POPULATE_VIRTUALIZATION_INSTANCE
	{7, 0, noopCallbackPtr},  // NOTIFY_FILE_INFO_CHANGED
	{8, 0, noopCallbackPtr},  // NOTIFY_ALIAS_PLACEHOLDER_CREATED
	{9, 0, noopCallbackPtr},  // NOTIFY_ALIAS_PLACEHOLDER_DELETED
	{10, 0, noopCallbackPtr}, // NOTIFY_NEW_FILE_CREATED
	{callbackTypeNotifyFileHandleClosed, 0, fileHandleClosedCallbackPtr},
}

// fetchDataCallback 解析区间并投递到 worker；队列满时明确记录丢弃（不阻塞回调）。
func fetchDataCallback(info, params unsafe.Pointer) uintptr {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("cfapi.callback_panic", "callback", "FETCH_DATA", "panic", rec)
		}
	}()
	if info == nil || params == nil {
		return 0
	}
	ci := (*callbackInfoHead)(info)
	ctx := (*callbackContext)(ci.callbackContext)
	if ctx == nil || ctx.handler == nil {
		return 0
	}
	cp := (*fetchDataParamsHead)(params)
	fetch := HydrateFetch{
		Root: ctx.root, RelPath: relativePathOf(ci.normalizedPath),
		Offset: cp.offset, Length: cp.length,
		TransferKey: ci.transferKey, ConnKey: ci.connectionKey,
	}
	select {
	case ctx.queue <- fetch:
	default:
		// 队列满 = 系统过载；回调不能等待，记录后由上层限流/重试。
		slog.Warn("cfapi.fetch_queue_full", "path", fetch.RelPath, "offset", fetch.Offset)
	}
	return 0
}

// fetchPlaceholdersCallback / fileHandleClosedCallback 目前只登记不投递：
// 占位创建走 Creator（T-19），句柄关闭无需回源。保留显式函数便于后续扩展，
// 避免把未登记类型伪装成"已实现"。
func fetchPlaceholdersCallback(_, _ unsafe.Pointer) uintptr { return 0 }
func fileHandleClosedCallback(_, _ unsafe.Pointer) uintptr  { return 0 }
func noopCallback(_, _ unsafe.Pointer) uintptr              { return 0 }

// relativePathOf 把 CF_CALLBACK_INFO.NormalizedPath 转成 '/' 分隔的相对路径。
func relativePathOf(p *uint16) string {
	if p == nil {
		return ""
	}
	return strings.ReplaceAll(windows.UTF16PtrToString(p), "\\", "/")
}
