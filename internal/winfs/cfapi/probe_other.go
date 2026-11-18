//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// probe_other.go —— 非 Windows 探测桩：固定不可用。
package cfapi

// Probe 非 Windows 平台固定判不可用（决策树落 L1）。
func Probe() ProbeResult {
	return ProbeResult{Available: false, HResult: 0, Reason: ReasonNonWindows}
}
