//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// probe_windows_test.go —— 真机探测冒烟：本环境（Spike-1 实测）固定判不可用。
package cfapi

import (
	"os"
	"path/filepath"
	"testing"
)

// TestProbeSmoke 真机探测冒烟（不判 Available 真值，只验契约）：
//   - Reason 必须是固定文案之一（决策树/持久化契约）；
//   - 失败时 HResult 必须带 HRESULT 或为 0（DLL 缺失）；
//   - 探测目录用完即删（不留持久注册与临时目录）。
func TestProbeSmoke(t *testing.T) {
	res := Probe()

	switch res.Reason {
	case ReasonAvailable, ReasonDLLMissing, ReasonAccessDenied, ReasonNotSupported,
		ReasonProviderNotRun, ReasonOtherHRESULT, ReasonProbePathFailed:
	default:
		t.Fatalf("Reason 必须是固定文案之一: %q", res.Reason)
	}
	if res.Available && res.HResult != 0 {
		t.Fatalf("成功时 HRESULT 应为 0: 0x%08X", res.HResult)
	}
	if !res.Available && res.Reason == "" {
		t.Fatal("失败时 Reason 不得为空")
	}

	// 本环境（Spike-1 判定，docs/spike-1-cfapi-report.md）驱动进程级拒绝：
	// 若未来系统环境变化判为可用，此断言提示更新基线而非失败即报。
	if !res.Available && res.HResult == HRCloudFileAccessDenied && res.Reason != ReasonAccessDenied {
		t.Fatalf("E_ACCESSDENIED 应映射到固定理由: %+v", res)
	}

	// 探测目录清理：结束后 cfapi-probe 目录不应残留。
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	if _, err := os.Stat(filepath.Join(base, "CloudSyncDrive", ProbeDirName)); err == nil {
		t.Fatal("探测目录未清理（Probe 结束必须 RemoveAll）")
	}
}
