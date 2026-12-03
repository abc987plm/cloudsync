//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// host.go —— cgofuse 宿主封装（M3 T-22）。
//
// 只在 windows && cgo 构建；CGO_ENABLED=0 下本文件被排除，默认 cloudsync.exe
// 不引入 cgofuse。Mount 是阻塞调用，因此放到 goroutine，Wait() 等结果；
// Unmount 带 ctx 预算，卡死时由 mount.Manager 上抛 SYS_UNMOUNT_STUCK。
package winfsp

import (
	"context"
	"sync"

	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/model"
	"github.com/winfsp/cgofuse/fuse"
)

// HostOptions 是宿主构造参数（与 mount.fsHostOptions 一一对应）。
type HostOptions struct {
	DriveLetter  string
	VolumeLabel  string
	CacheRoot    string
	AccountID    string
	CloudRelPath string
	ReadOnly     bool
	Threads      int
	Provider     fsapi.FsProvider
}

// Host 是一条已配置但未必已挂载的 WinFsp 宿主。
type Host struct {
	opt         HostOptions
	host        *fuse.FileSystemHost
	fs          *fuseFS
	done        chan struct{}
	started     chan struct{}
	startedOnce sync.Once
	err         error
}

// hostRegistry 按盘符登记已挂载宿主，供 Unmount(ctx, letter) 全局反查。
var hostRegistry = struct {
	mu    sync.Mutex
	hosts map[string]*Host
}{hosts: make(map[string]*Host)}

func registerHost(h *Host) {
	hostRegistry.mu.Lock()
	hostRegistry.hosts[h.DriveLetter()] = h
	hostRegistry.mu.Unlock()
}

func unregisterHost(letter string) {
	hostRegistry.mu.Lock()
	delete(hostRegistry.hosts, letter)
	hostRegistry.mu.Unlock()
}

// NewHost 构造宿主；Provider 与盘符必填。
func NewHost(opt HostOptions) (*Host, error) {
	if len(opt.DriveLetter) != 1 || (opt.DriveLetter[0] < 'A' || opt.DriveLetter[0] > 'Z') {
		return nil, model.E(model.CodeParamInvalid, "非法盘符: %q", opt.DriveLetter)
	}
	if opt.Provider == nil {
		return nil, model.E(model.CodeSysInvalidState, "WinFsp 宿主缺少 fsapi.FsProvider")
	}
	threads := opt.Threads
	if threads <= 0 {
		threads = 12
	}
	h := &Host{opt: opt, done: make(chan struct{}), started: make(chan struct{})}
	fs := newFuseFS(opt.Provider, opt.ReadOnly, func() {
		h.startedOnce.Do(func() { close(h.started) })
	})
	h.fs = fs
	h.host = fuse.NewFileSystemHost(fs)
	h.host.SetCapCaseInsensitive(true)
	h.host.SetCapReaddirPlus(true)
	return h, nil
}

// DriveLetter 返回盘符（大写字母，不带冒号）。
func (h *Host) DriveLetter() string { return h.opt.DriveLetter }

// Mount 在后台启动 FUSE 循环；ctx 取消只表示调用方放弃等待，不卸载已启动的卷。
func (h *Host) Mount(ctx context.Context) error {
	// cgofuse 的挂载点必须写成 "Y:"，不能带尾反斜杠——传 "Y:\" 会被 WinFsp 判
	// "invalid mount point" 而直接拒绝创建卷（第二十四轮实测）。
	mountpoint := h.DriveLetter() + ":"
	opts := []string{"-o", "uid=-1,gid=-1"}
	if h.opt.VolumeLabel != "" {
		opts = append(opts, "-o", "VolumeLabel="+h.opt.VolumeLabel)
	}
	go func() {
		defer close(h.done)
		if !h.host.Mount(mountpoint, opts) {
			h.err = model.E(model.CodeSysInvalidState, "WinFsp 挂载失败: %s", mountpoint)
		}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.done:
		return h.err
	}
}

// Unmount 请求 FUSE 卸载；预算由 ctx 控制（由 mount.Manager 传入 5s/1.5s）。
func (h *Host) Unmount(ctx context.Context) error {
	done := make(chan bool, 1)
	go func() { done <- h.host.Unmount() }()
	select {
	case ok := <-done:
		if !ok {
			return model.E(model.CodeSysInvalidState, "WinFsp 卸载返回失败: %s", h.DriveLetter())
		}
		return nil
	case <-ctx.Done():
		return model.E(model.CodeSysUnmountStuck, "WinFsp 卸载超时: %s", h.DriveLetter())
	}
}

// Wait 等待 FUSE 循环结束（正常卸载或异常退出）。
func (h *Host) Wait() error {
	<-h.done
	return h.err
}
