//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// register_windows.go —— CfRegisterSyncRoot / CfUnregisterSyncRoot 封装。
package cfapi

import (
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// RegisterOptions 的平台中立定义见 provider.go；本文件消费它并转成 ABI 结构。

// withDefaults 补齐零值默认。
func (o RegisterOptions) withDefaults() RegisterOptions {
	if o.ProviderName == "" {
		o.ProviderName = "CloudSync Drive"
	}
	if o.ProviderVersion == "" {
		o.ProviderVersion = "1.0.0"
	}
	if o.HydrationPrimary > HydrationPolicyAlwaysFull {
		o.HydrationPrimary = HydrationPolicyProgressive
	}
	if o.PopulationPrimary > PopulationPolicyNone {
		o.PopulationPrimary = PopulationPolicyPartial
	}
	return o
}

// parseGUID 把字符串形态 GUID 转 windows.GUID；空串返回全零。
// windows.GUIDFromString 底层是 CLSIDFromString，要求花括号包裹形态 ——
// 这里对无括号输入自动补齐（config.providerId 存的是裸 GUID）。
func parseGUID(s string) (windows.GUID, error) {
	if s == "" {
		return windows.GUID{}, nil
	}
	if !strings.HasPrefix(s, "{") {
		s = "{" + strings.TrimSuffix(s, "}") + "}"
	}
	return windows.GUIDFromString(s)
}

// RegisterSyncRoot 注册同步根（默认策略：progressive hydration + partial population）。
func RegisterSyncRoot(rootPath string, o RegisterOptions) error {
	o = o.withDefaults()
	reg, pol, err := buildRegistration(o)
	if err != nil {
		return err
	}
	rootUTF16, err := windows.UTF16PtrFromString(rootPath)
	if err != nil {
		return err
	}
	r1, _, _ := procRegisterSyncRoot.Call(
		uintptr(unsafe.Pointer(rootUTF16)),
		uintptr(unsafe.Pointer(&reg)),
		uintptr(unsafe.Pointer(&pol)),
		RegisterFlagNone,
	)
	if FailedHR(r1) {
		return HRError("CfRegisterSyncRoot", r1)
	}
	runtime.KeepAlive(reg)
	runtime.KeepAlive(pol)
	return nil
}

// TryRegisterSyncRoot 是 RegisterSyncRoot 的原始形态：返回 HRESULT 而非 error，
// 供诊断参数矩阵（spike --mode diag）逐变体打印判读。
func TryRegisterSyncRoot(rootPath string, o RegisterOptions, flags uint32) uint32 {
	o = o.withDefaults()
	reg, pol, err := buildRegistration(o)
	if err != nil {
		return uint32(HRInvalidArg)
	}
	rootUTF16, perr := windows.UTF16PtrFromString(rootPath)
	if perr != nil {
		return uint32(HRInvalidArg)
	}
	r1, _, _ := procRegisterSyncRoot.Call(
		uintptr(unsafe.Pointer(rootUTF16)),
		uintptr(unsafe.Pointer(&reg)),
		uintptr(unsafe.Pointer(&pol)),
		uintptr(flags),
	)
	runtime.KeepAlive(reg)
	runtime.KeepAlive(pol)
	return uint32(int32(r1))
}

// buildRegistration 把值类型参数编译成 ABI 结构（保持 UTF16 指针在本函数内存活，
// 由调用方 runtime.KeepAlive 结构体兜底）。
func buildRegistration(o RegisterOptions) (cfSyncRegistration, cfSyncPolicies, error) {
	guid, err := parseGUID(o.ProviderID)
	if err != nil {
		return cfSyncRegistration{}, cfSyncPolicies{}, err
	}
	providerName, err := windows.UTF16PtrFromString(o.ProviderName)
	if err != nil {
		return cfSyncRegistration{}, cfSyncPolicies{}, err
	}
	providerVer, err := windows.UTF16PtrFromString(o.ProviderVersion)
	if err != nil {
		return cfSyncRegistration{}, cfSyncPolicies{}, err
	}
	var identPtr unsafe.Pointer
	var identLen uint32
	if o.Identity != "" {
		identUTF16, err := windows.UTF16PtrFromString(o.Identity)
		if err != nil {
			return cfSyncRegistration{}, cfSyncPolicies{}, err
		}
		identPtr = unsafe.Pointer(identUTF16)
		// SyncRootIdentityLength 单位是**字节**：UTF-16 字符串需 len*2。
		identLen = uint32(len(o.Identity) * 2)
	}
	reg := cfSyncRegistration{
		structSize:             uint32(unsafe.Sizeof(cfSyncRegistration{})),
		providerName:           providerName,
		providerVersion:        providerVer,
		syncRootIdentity:       identPtr,
		syncRootIdentityLength: identLen,
		fileIdentity:           nil,
		fileIdentityLength:     0,
		providerID:             guid,
	}
	pol := cfSyncPolicies{
		structSize: uint32(unsafe.Sizeof(cfSyncPolicies{})),
		hydration:  cfHydrationPolicy{primary: o.HydrationPrimary, modifier: HydrationModifierNone},
		population: cfPopulationPolicy{primary: o.PopulationPrimary, modifier: PopulationModifierNone},
		inSync:     InSyncPolicyNone,
		hardLink:   HardLinkPolicyNone,
	}
	return reg, pol, nil
}

// UnregisterSyncRoot 反注册同步根（未注册时返回带 HRESULT 的 error，调用方可忽略）。
func UnregisterSyncRoot(rootPath string) error {
	rootUTF16, err := windows.UTF16PtrFromString(rootPath)
	if err != nil {
		return err
	}
	r1, _, _ := procUnregisterSyncRoot.Call(uintptr(unsafe.Pointer(rootUTF16)))
	if FailedHR(r1) {
		return HRError("CfUnregisterSyncRoot", r1)
	}
	return nil
}

// NormalizeRootPath 统一同步根路径形态（正斜杠 → 反斜杠、去尾分隔符），
// CfAPI 对路径形态敏感（注册与占位创建必须同形态）。
func NormalizeRootPath(p string) string {
	p = strings.ReplaceAll(p, "/", "\\")
	return strings.TrimRight(p, "\\")
}
