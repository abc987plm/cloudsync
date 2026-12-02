//go:build windows && cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// attr_windows.go —— fsapi.Attr → fuse.Stat_t 的唯一转换点（M3 T-22）。
//
// 时间换算也只在这里：Unix 毫秒 → time.Time → cgofuse.Timespec；
// 其它文件禁止再做秒/毫秒换算（§7 共享约定 1）。
package winfsp

import (
	"time"

	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
	"github.com/winfsp/cgofuse/fuse"
)

// attrToStat 把平台中立属性转成 FUSE stat（只读/offline 都映射到 mode）。
func attrToStat(a *fsapi.Attr, st *fuse.Stat_t) {
	if a == nil || st == nil {
		return
	}
	if a.IsDir {
		st.Mode = fuse.S_IFDIR | 0555
	} else {
		st.Mode = fuse.S_IFREG | 0666
		if a.Readonly {
			st.Mode = fuse.S_IFREG | 0444
		}
	}
	if a.SizeKnown && a.Size > 0 {
		st.Size = a.Size
		st.Blocks = (a.Size + 511) / 512
	} else {
		st.Size = 0
		st.Blocks = 0
	}
	st.Nlink = 1
	if a.MtimeMs > 0 {
		t := time.UnixMilli(a.MtimeMs)
		ts := fuse.NewTimespec(t)
		st.Atim, st.Mtim, st.Ctim = ts, ts, ts
	}
	st.Blksize = 4096
}

// cloudEntryToAttr 把驱动返回的 CloudEntry 转成平台中立属性（Mtime 原样毫秒）。
func cloudEntryToAttr(e *model.CloudEntry) *fsapi.Attr {
	if e == nil {
		return &fsapi.Attr{}
	}
	return &fsapi.Attr{
		Name: e.Name, IsDir: e.IsDir, Size: e.Size, SizeKnown: e.SizeKnown,
		MtimeMs: e.Mtime, CloudID: e.CloudID, Readonly: e.IsReadonly,
		Offline: e.Size > 0 && e.SizeKnown,
	}
}
