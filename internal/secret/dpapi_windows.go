//go:build windows

// dpapi_windows.go：Windows 下的 DPAPI 封装（CryptProtectData/CryptUnprotectData）。
//
// 用 syscall 直调 Crypt32.dll 而不是引第三方包：这个 API 稳定了二十年，
// 封装层只有两个调用点，第三方依赖反而增加供应链风险。

package secret

import (
	"syscall"
	"unsafe"

	"github.com/cloudsync/drive/internal/model"
)

// 数据保护作用域：当前用户（换用户/换机器都解不开）。
const (
	cryptProtectUIForbidden = 0x01 // CRYPTPROTECT_UI_FORBIDDEN
)

// dataBlob 是 C 的 DATASTRUCT 结构（DPAPI 的输入输出）。
type dataBlob struct {
	cbData uint32
	pbData *byte
}

var (
	crypt32       = syscall.NewLazyDLL("crypt32.dll")
	procProtect   = crypt32.NewProc("CryptProtectData")
	procUnprotect = crypt32.NewProc("CryptUnprotectData")
	kernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLocalFree = kernel32.NewProc("LocalFree")
)

// protect 用 DPAPI 加密（作用域=当前用户）。
func protect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	in := blobOf(data)
	var out dataBlob
	r, _, err := procProtect.Call(
		uintptr(unsafe.Pointer(&in)),
		0, // szDataDescr（不需要）
		0, // pOptionalEntropy（不需要：文件路径本身就是熵）
		0, // pvReserved
		0, // pPromptStruct（UI_FORBIDDEN 下恒空）
		uintptr(cryptProtectUIForbidden),
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return nil, model.Wrap(model.CodeSysInternal, err, "DPAPI 加密失败")
	}
	return blobBytes(out), nil
}

// unprotect 用 DPAPI 解密。
func unprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	in := blobOf(data)
	var out dataBlob
	r, _, err := procUnprotect.Call(
		uintptr(unsafe.Pointer(&in)),
		0, 0, 0, 0, // desc / entropy / reserved / prompt
		uintptr(cryptProtectUIForbidden),
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return nil, model.Wrap(model.CodeSysInternal, err, "DPAPI 解密失败（secrets.dat 可能来自其他用户/机器）")
	}
	return blobBytes(out), nil
}

// blobOf 把 Go 切片转成 DATA_BLOB（LocalAlloc 的内存由 DPAPI 释放）。
func blobOf(b []byte) dataBlob {
	var blob dataBlob
	if len(b) > 0 {
		blob.cbData = uint32(len(b))
		blob.pbData = &b[0]
	}
	return blob
}

// blobBytes 把 DPAPI 输出的 blob 拷回 Go 切片并释放原内存。
func blobBytes(blob dataBlob) []byte {
	if blob.cbData == 0 || blob.pbData == nil {
		return nil
	}
	out := make([]byte, blob.cbData)
	copy(out, unsafe.Slice(blob.pbData, blob.cbData))
	procLocalFree.Call(uintptr(unsafe.Pointer(blob.pbData)))
	return out
}

// isPlaintextPlatform 报告当前平台是否为降级（明文）模式。
func isPlaintextPlatform() bool { return false }
