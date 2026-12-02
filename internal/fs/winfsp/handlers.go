//go:build windows && cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers.go —— cgofuse 回调实现（M3 T-22）。
//
// 每个回调必须把 panic 转成 -EIO：回调运行在 WinFsp 线程上，
// 一个未 recover 的 panic 会挂死整个映射盘（SDD §17.6 / §7 共享约定 6）。
package winfsp

import (
	"context"
	"sync"

	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
	"github.com/winfsp/cgofuse/fuse"
)

// fuseFS 把 fsapi.FsProvider 适配成 cgofuse.FileSystemInterface。
type fuseFS struct {
	fuse.FileSystemBase
	provider fsapi.FsProvider
	readOnly bool
	onInit   func()

	mu      sync.Mutex
	handles map[uint64]*openFile
	nextFH  uint64
	ra      *readAhead
}

// newFuseFS 构造回调集合。
func newFuseFS(p fsapi.FsProvider, readOnly bool, onInit func()) *fuseFS {
	return &fuseFS{
		provider: p, readOnly: readOnly, onInit: onInit,
		handles: make(map[uint64]*openFile), nextFH: 1,
		ra: newReadAhead(defaultReadAheadWindow, defaultReadAheadBlocks),
	}
}

// errc 把 panic 兜成 -EIO，并把业务错误映射成 FUSE 错误码。
func errc(fn func() int) (code int) {
	defer func() {
		if rec := recover(); rec != nil {
			code = -fuse.EIO
		}
	}()
	return fn()
}

// errcFH 是带返回句柄版本的 panic 兜底。
func errcFH(fn func() (int, uint64)) (code int, fh uint64) {
	defer func() {
		if rec := recover(); rec != nil {
			code, fh = -fuse.EIO, ^uint64(0)
		}
	}()
	return fn()
}

// errcStr 是带字符串返回版本的 panic 兜底。
func errcStr(fn func() (int, string)) (code int, s string) {
	defer func() {
		if rec := recover(); rec != nil {
			code, s = -fuse.EIO, ""
		}
	}()
	return fn()
}

// fuseErr 把 model.AppError 映射成 FUSE 错误码（未水合内容必须 NOT_READY）。
func fuseErr(err error) int {
	if err == nil {
		return 0
	}
	switch model.CodeOf(err) {
	case model.CodeCloudNotFound:
		return -fuse.ENOENT
	case model.CodeSysInvalidState:
		return -fuse.ENODATA
	default:
		return -fuse.EIO
	}
}

// roCheck 只读挂载写操作统一拒绝。
func (f *fuseFS) roCheck() int {
	if f.readOnly {
		return -fuse.EACCES
	}
	return 0
}

// Init 在 FUSE 会话创建时通知 Host（Mount 返回成功即依赖这个信号）。
func (f *fuseFS) Init() {
	if f.onInit != nil {
		f.onInit()
	}
}

// Statfs 返回容量摘要（Tenant 配额由上层注入，这里给出保守值）。
func (f *fuseFS) Statfs(_ string, st *fuse.Statfs_t) int {
	return errc(func() int {
		st.Bsize = 4096
		st.Frsize = 4096
		st.Blocks = 1 << 40
		st.Bavail = 1 << 39
		st.Bfree = 1 << 39
		st.Files = 1 << 20
		st.Namemax = 255
		return 0
	})
}

// Getattr 走 FsProvider.Stat（云端元数据 + 缓存状态）。
func (f *fuseFS) Getattr(path string, st *fuse.Stat_t, _ uint64) int {
	return errc(func() int {
		attr, err := f.provider.Stat(context.Background(), path)
		if err != nil {
			return fuseErr(err)
		}
		attrToStat(attr, st)
		return 0
	})
}

// Readdir 必须把空目录表达成空切片（fsapi.NormalizeAttrs 保障）。
func (f *fuseFS) Readdir(path string, fill func(string, *fuse.Stat_t, int64) bool,
	_ int64, _ uint64) int {
	return errc(func() int {
		attrs, err := f.provider.Readdir(context.Background(), path)
		if err != nil {
			return fuseErr(err)
		}
		for _, a := range fsapi.NormalizeAttrs(attrs) {
			var st fuse.Stat_t
			attrToStat(&a, &st)
			if !fill(a.Name, &st, 0) {
				break
			}
		}
		return 0
	})
}

// Open 记录句柄并挂接缓存账目（TryOpen 由 provider.Open 完成）。
func (f *fuseFS) Open(path string, flags int) (int, uint64) {
	return errcFH(func() (int, uint64) {
		h, err := f.provider.Open(context.Background(), path, uint32(flags))
		if err != nil {
			return fuseErr(err), ^uint64(0)
		}
		return 0, f.addHandle(path, h)
	})
}

// Create 新建并打开（只读挂载拒绝）。
func (f *fuseFS) Create(path string, flags int, mode uint32) (int, uint64) {
	return errcFH(func() (int, uint64) {
		if code := f.roCheck(); code != 0 {
			return code, ^uint64(0)
		}
		h, err := f.provider.Open(context.Background(), path, uint32(flags))
		if err != nil {
			return fuseErr(err), ^uint64(0)
		}
		return 0, f.addHandle(path, h)
	})
}

// Read 经 readahead 窗口读取；未缓存且回源失败返回 -ENODATA，绝不返回全 0。
func (f *fuseFS) Read(_ string, buff []byte, ofst int64, fh uint64) int {
	return errc(func() int {
		h := f.findHandle(fh)
		if h == nil {
			return -fuse.EBADF
		}
		n, err := f.ra.read(context.Background(), h.file, ofst, buff)
		if err != nil {
			return fuseErr(err)
		}
		return n
	})
}

// Write 写路径（只读挂载拒绝）。
func (f *fuseFS) Write(_ string, buff []byte, ofst int64, fh uint64) int {
	return errc(func() int {
		if code := f.roCheck(); code != 0 {
			return code
		}
		h := f.findHandle(fh)
		if h == nil {
			return -fuse.EBADF
		}
		n, err := h.file.Write(context.Background(), ofst, buff)
		if err != nil {
			return fuseErr(err)
		}
		return n
	})
}

// Flush 冲刷单个句柄。
func (f *fuseFS) Flush(_ string, fh uint64) int {
	return errc(func() int {
		h := f.findHandle(fh)
		if h == nil {
			return -fuse.EBADF
		}
		if err := h.file.Flush(context.Background()); err != nil {
			return fuseErr(err)
		}
		return 0
	})
}

// Release 关闭句柄并保证 TryOpen 计数配对（24h 句柄增长门禁）。
func (f *fuseFS) Release(_ string, fh uint64) int {
	return errc(func() int {
		h := f.takeHandle(fh)
		if h == nil {
			return -fuse.EBADF
		}
		if err := h.file.Close(); err != nil {
			return fuseErr(err)
		}
		return 0
	})
}

// Mkdir / Unlink / Rmdir / Rename / Chmod / Utimens 全部经 FsProvider。
func (f *fuseFS) Mkdir(path string, _ uint32) int {
	return errc(func() int {
		if code := f.roCheck(); code != 0 {
			return code
		}
		return fuseErr(f.provider.Mkdir(context.Background(), path))
	})
}

func (f *fuseFS) Unlink(path string) int {
	return errc(func() int {
		if code := f.roCheck(); code != 0 {
			return code
		}
		return fuseErr(f.provider.Unlink(context.Background(), path))
	})
}

func (f *fuseFS) Rmdir(path string) int {
	return errc(func() int {
		if code := f.roCheck(); code != 0 {
			return code
		}
		return fuseErr(f.provider.Rmdir(context.Background(), path))
	})
}

func (f *fuseFS) Rename(oldpath, newpath string) int {
	return errc(func() int {
		if code := f.roCheck(); code != 0 {
			return code
		}
		return fuseErr(f.provider.Rename(context.Background(), oldpath, newpath))
	})
}

func (f *fuseFS) Chmod(path string, mode uint32) int {
	return errc(func() int {
		if code := f.roCheck(); code != 0 {
			return code
		}
		return fuseErr(f.provider.Chmod(context.Background(), path, mode&0200 == 0))
	})
}

// Utimens 不覆盖云端 mtime（元数据以云端为准），返回成功避免 Explorer 反复写。
func (f *fuseFS) Utimens(_ string, _ []fuse.Timespec) int { return 0 }

// Opendir / Releasedir 目录句柄只做计数，不持有文件句柄。
func (f *fuseFS) Opendir(_ string) (int, uint64) { return 0, 0 }
func (f *fuseFS) Releasedir(_ string, _ uint64) int { return 0 }

// Truncate / Fsync / Fsyncdir 保持默认 -ENOSYS（由 FileSystemBase 提供）。

// addHandle / findHandle / takeHandle 管理 FUSE 句柄表。
func (f *fuseFS) addHandle(path string, file fsapi.FileHandle) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	fh := f.nextFH
	f.nextFH++
	f.handles[fh] = &openFile{path: path, file: file}
	return fh
}

func (f *fuseFS) findHandle(fh uint64) *openFile {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handles[fh]
}

func (f *fuseFS) takeHandle(fh uint64) *openFile {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := f.handles[fh]
	delete(f.handles, fh)
	return h
}
