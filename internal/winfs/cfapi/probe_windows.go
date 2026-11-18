//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// probe_windows.go —— CfAPI 能力探测（SDD §4.1 ① 启动探测）。
//
// 判定规则（保守）：
//   - 试注册成功 → available（立即反注册并清理探测目录）；
//   - E_ACCESSDENIED / NOT_SUPPORTED / PROVIDER_NOT_RUNNING / DLL 缺失 → 不可用（明确理由）；
//   - 其他失败 HRESULT → 不可用（保守），但 HRESULT 与理由完整记录供诊断包。
package cfapi

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
)

// 探测判定理由常量的平台中立定义见 consts.go。

// probeGUIDData4 是临时 ProbeId 的固定前缀（可辨识、与生产 ProviderID 无关）。
var probeGUIDData4 = [8]byte{0xC0, 0x7F, 0x11, 0xEB, 0x5A, 0x11, 0x26, 0x00}

// ProbeDirName 是探测目录名（位于 %LOCALAPPDATA%\CloudSyncDrive\ 下）。
const ProbeDirName = "cfapi-probe"

// Probe 执行一次能力探测；探测目录用完即删，不留任何持久注册。
func Probe() ProbeResult {
	dir, err := probeDir()
	if err != nil {
		return ProbeResult{HResult: 0, Reason: ReasonProbePathFailed,
			Detail: err.Error()}
	}
	// 探测目录清理兜底：无论成功失败，结束即删。
	defer func() { _ = os.RemoveAll(dir) }()

	if err := LoadDLL(); err != nil {
		return ProbeResult{HResult: 0, Reason: ReasonDLLMissing, Detail: err.Error()}
	}

	hr := TryRegisterSyncRoot(dir, RegisterOptions{
		ProviderName:    "CloudSync Probe",
		ProviderVersion: "1.0.0",
		Identity:        "cfapi-probe",
		ProviderID:      probeGUIDString(),
	}, RegisterFlagNone)
	if hr == 0 {
		// 成功 → 立即反注册清理（失败不回改判定：注册面已证可用）。
		_ = UnregisterSyncRoot(dir)
		return ProbeResult{Available: true, HResult: 0, Reason: ReasonAvailable}
	}
	return ProbeResult{Available: false, HResult: hr, Reason: reasonFor(hr),
		Detail: fmt.Sprintf("探测目录=%s flags=0", dir)}
}

// reasonFor 把失败 HRESULT 映射为固定判定理由。
func reasonFor(hr uint32) string {
	switch hr {
	case HRCloudFileAccessDenied:
		return ReasonAccessDenied
	case HRCloudFileNotSupported:
		return ReasonNotSupported
	case HRCloudFileProviderNotRunning:
		return ReasonProviderNotRun
	default:
		return ReasonOtherHRESULT
	}
}

// probeDir 解析探测目录（%LOCALAPPDATA%\CloudSyncDrive\cfapi-probe，降级 %TEMP%）。
func probeDir() (string, error) {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "CloudSyncDrive", ProbeDirName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	return dir, nil
}

// probeGUIDString 生成每次探测独立的临时 GUID（Data4 固定前缀 + 随机尾巴）。
func probeGUIDString() string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("{%08X-%04X-%04X-%02X%02X-%02X%02X%02X%02X%02X%02X}",
		0x10EBC07F, 0x11EB, 0x5A26,
		probeGUIDData4[0], probeGUIDData4[1],
		probeGUIDData4[2], probeGUIDData4[3], probeGUIDData4[4],
		rnd[0], rnd[1], rnd[2]^rnd[3])
}
