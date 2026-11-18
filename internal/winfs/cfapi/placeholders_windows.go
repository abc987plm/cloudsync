//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// placeholders_windows.go —— CfCreatePlaceholders 批量占位创建（原生路径绑定面）。
package cfapi

import (
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// placeholderBatch 是单次 CfCreatePlaceholders 的批量上限（SDD §4.1：一次 100 条）。
const placeholderBatch = 100

// CreatePlaceholders 批量创建占位符：每批 ≤100 条，逐条检查 entry-level HRESULT。
// 父目录必须已存在（调用方先建目录树）；任一条失败即返回携带相对路径的错误。
func CreatePlaceholders(rootPath string, entries []PlaceholderEntry) error {
	root := NormalizeRootPath(rootPath)
	rootUTF16, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	for start := 0; start < len(entries); start += placeholderBatch {
		end := start + placeholderBatch
		if end > len(entries) {
			end = len(entries)
		}
		batch := entries[start:end]
		infos := make([]cfPlaceholderCreateInfo, len(batch))
		keeps := make([][]byte, len(batch)) // FileIdentity 保活
		processed := uint32(0)
		for i := range batch {
			e := &batch[i]
			rel := strings.ReplaceAll(e.RelPath, "/", "\\")
			relUTF16, err := windows.UTF16PtrFromString(rel)
			if err != nil {
				return err
			}
			identity := e.FileIdentity
			if identity == nil {
				identity = defaultFileIdentity
			}
			keeps[i] = identity
			flags := uint32(PlaceholderCreateMarkInSync)
			if e.Supersede {
				flags |= PlaceholderCreateSupersede
			}
			info := cfPlaceholderCreateInfo{
				relativeFileName: relUTF16,
				fileIdentity: cfFileIdentity{
					buffer: unsafe.Pointer(&identity[0]),
					length: uint32(len(identity)),
				},
				fsMetadata: cfFsMetadata{
					basicInfo: cfFileBasicInfo{
						fileAttributes: FileAttrArchive | FileAttrNotContentIndexed,
					},
					fileSize: e.Size,
				},
				flags:  flags,
				result: 0,
			}
			if e.MtimeMs > 0 {
				ft := filetimeFromUnixMs(e.MtimeMs)
				info.fsMetadata.basicInfo.lastWriteTime = int64(uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime))
			}
			infos[i] = info
		}
		r1, _, _ := procCreatePlaceholders.Call(
			uintptr(unsafe.Pointer(rootUTF16)),
			uintptr(unsafe.Pointer(&infos[0])),
			uintptr(len(infos)),
			CreateFlagNone,
			uintptr(unsafe.Pointer(&processed)),
		)
		if FailedHR(r1) {
			return HRError("CfCreatePlaceholders", r1)
		}
		for i := range infos {
			if FailedHR(uintptr(infos[i].result)) {
				return HRError("CfCreatePlaceholders("+batch[i].RelPath+")", uintptr(infos[i].result))
			}
		}
		if processed != uint32(len(infos)) {
			return errProcessedMismatch{want: uint32(len(infos)), got: processed}
		}
		runtime.KeepAlive(infos)
		runtime.KeepAlive(keeps)
	}
	return nil
}

// errProcessedMismatch 是 processed 计数与入参不符的错误。
type errProcessedMismatch struct {
	want, got uint32
}

func (e errProcessedMismatch) Error() string {
	return "CfCreatePlaceholders: processed 计数不符（want=" +
		strconv.FormatUint(uint64(e.want), 10) + " got=" + strconv.FormatUint(uint64(e.got), 10) + "）"
}

// defaultFileIdentity 是未提供 FileIdentity 时的缺省标识。
var defaultFileIdentity = []byte("cloudsync-placeholder-identity-v1")

// filetimeFromUnixMs 把 Unix 毫秒转 FILETIME。
func filetimeFromUnixMs(ms int64) windows.Filetime {
	ft := (ms + 11644473600000) * 10000 // Unix ms → Windows epoch ×100ns
	return windows.Filetime{LowDateTime: uint32(ft), HighDateTime: uint32(uint64(ft) >> 32)}
}
