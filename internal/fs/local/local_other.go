//go:build !windows

// local_other.go：非 Windows 平台无 FRN 概念（NTFS 专属），恒 0。
package local

// frnOf 非 Windows 存根（FRN 是 NTFS FileReferenceNumber）。
func frnOf(absPath string) uint64 { return 0 }
