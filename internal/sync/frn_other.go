//go:build !windows

// frn_other.go —— 非 Windows：无 NTFS FRN 概念（USN 管线在非 Windows 本就不可用）。
package sync

// frnOfPath 非 Windows 恒 0（WatchManager 据此降级到周期对账）。
func frnOfPath(string) uint64 { return 0 }
