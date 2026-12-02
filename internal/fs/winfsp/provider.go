//go:build windows && cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// provider.go —— fsapi.FsProvider 的 driver/cache/hydrate 背书实现（M3 T-22）。
package winfsp

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/hydrate"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// ProviderOptions 是 FsProvider 的依赖（全部窄接口，便于假实现测试）。
type ProviderOptions struct {
	Base     model.CloudPath
	Driver   driver.Driver
	Cache    *cache.Manager
	Hydrate  *hydrate.Manager
	Store    store.Store
	ReadOnly bool
}

// Provider 实现 fsapi.FsProvider（只在 windows&&cgo 构建）。
type Provider struct {
	opt ProviderOptions
}

// NewProvider 构造 provider；Driver/Cache/Store 必填。
func NewProvider(opt ProviderOptions) (*Provider, error) {
	if opt.Driver == nil || opt.Cache == nil || opt.Store == nil {
		return nil, model.E(model.CodeParamInvalid, "FsProvider 需要 driver / cache / store")
	}
	return &Provider{opt: opt}, nil
}

// resolve 把 FUSE 路径（以 '/' 开头）拼到挂载根的云端相对路径。
func (p *Provider) resolve(fusePath string) model.CloudPath {
	cp := p.opt.Base
	rel := strings.TrimPrefix(strings.ReplaceAll(fusePath, "\\", "/"), "/")
	cp.RelPath = path.Join(cp.RelPath, rel)
	if cp.RelPath == "." {
		cp.RelPath = ""
	}
	return cp
}

// Stat 从驱动读元数据；根目录固定为目录。
func (p *Provider) Stat(ctx context.Context, fusePath string) (*fsapi.Attr, error) {
	if strings.Trim(fusePath, "/\\") == "" {
		return &fsapi.Attr{Name: "/", IsDir: true, SizeKnown: true, Readonly: p.opt.ReadOnly}, nil
	}
	e, err := p.opt.Driver.Stat(ctx, p.resolve(fusePath))
	if err != nil {
		return nil, err
	}
	attr := cloudEntryToAttr(e)
	attr.Readonly = attr.Readonly || p.opt.ReadOnly
	return attr, nil
}

// Readdir 逐页枚举（cursor 由驱动编码）；空目录由 fsapi.NormalizeAttrs 保证 []。
func (p *Provider) Readdir(ctx context.Context, fusePath string) ([]fsapi.Attr, error) {
	res, err := p.opt.Driver.List(ctx, p.resolve(fusePath), model.Page{Limit: model.PageMaxLimit})
	if err != nil {
		return nil, err
	}
	out := make([]fsapi.Attr, 0, len(res.Entries))
	for _, e := range res.Entries {
		a := cloudEntryToAttr(&e)
		a.Readonly = a.Readonly || p.opt.ReadOnly
		out = append(out, *a)
	}
	cursor := res.NextCursor
	for res.HasMore && cursor != "" {
		res, err = p.opt.Driver.List(ctx, p.resolve(fusePath),
			model.Page{Cursor: cursor, Limit: model.PageMaxLimit})
		if err != nil {
			return nil, err
		}
		for _, e := range res.Entries {
			a := cloudEntryToAttr(&e)
			a.Readonly = a.Readonly || p.opt.ReadOnly
			out = append(out, *a)
		}
		cursor = res.NextCursor
	}
	return fsapi.NormalizeAttrs(out), nil
}

// Open 记录 TryOpen 句柄计数，并返回按需回源的 FileHandle。
func (p *Provider) Open(ctx context.Context, fusePath string, _ uint32) (fsapi.FileHandle, error) {
	cp := p.resolve(fusePath)
	e, err := p.opt.Driver.Stat(ctx, cp)
	if err != nil {
		return nil, err
	}
	if e.IsDir {
		return nil, model.E(model.CodeParamInvalid, "目录不能用文件句柄打开: %s", fusePath)
	}
	key := model.CacheKey(cp.Account, e.CloudID, versionOf(e))
	closeFn, err := p.opt.Cache.TryOpen(ctx, key)
	if err != nil {
		return nil, err
	}
	return &providerFileHandle{
		provider: p, path: fusePath, cloud: cp, cloudID: e.CloudID,
		version: versionOf(e), size: e.Size, keyHash: key,
		closeHandle: closeFn,
	}, nil
}

// Mkdir / Unlink / Rmdir / Rename / Chmod 走驱动（只读挂载统一拒绝）。
func (p *Provider) Mkdir(ctx context.Context, fusePath string) error {
	if p.opt.ReadOnly {
		return model.E(model.CodePermReadonly, "只读挂载不允许新建目录")
	}
	cp := p.resolve(fusePath)
	_, err := p.opt.Driver.Mkdir(ctx, cp, path.Base(cp.RelPath))
	return err
}

func (p *Provider) Unlink(ctx context.Context, fusePath string) error {
	if p.opt.ReadOnly {
		return model.E(model.CodePermReadonly, "只读挂载不允许删除文件")
	}
	return p.opt.Driver.Delete(ctx, p.resolve(fusePath), driver.DeleteOptions{})
}

func (p *Provider) Rmdir(ctx context.Context, fusePath string) error {
	return p.Unlink(ctx, fusePath)
}

func (p *Provider) Rename(ctx context.Context, from, to string) error {
	if p.opt.ReadOnly {
		return model.E(model.CodePermReadonly, "只读挂载不允许重命名")
	}
	return p.opt.Driver.Move(ctx, p.resolve(from), p.resolve(to))
}

func (p *Provider) Chmod(ctx context.Context, fusePath string, readonly bool) error {
	if p.opt.ReadOnly || readonly {
		return model.E(model.CodePermReadonly, "只读态由挂载配置统一控制")
	}
	return nil
}

// versionOf 构造缓存版本键（mtime 已是 Unix 毫秒）。
func versionOf(e *model.CloudEntry) string {
	return fmt.Sprintf("%d:%d", e.Mtime, e.Size)
}

// providerFileHandle 是按需水合的文件句柄。
type providerFileHandle struct {
	provider    *Provider
	path        string
	cloud       model.CloudPath
	cloudID     string
	version     string
	size        int64
	keyHash     string
	closeHandle func(context.Context) error

	mu       sync.Mutex
	file     *os.File
	closed   bool
	closeOnce sync.Once
}

// Read 命中缓存直接读；未命中走 hydrate 单飞，失败则上抛（不返回全 0）。
func (h *providerFileHandle) Read(ctx context.Context, off int64, dst []byte) (int, error) {
	f, err := h.ensureFile(ctx)
	if err != nil {
		return 0, err
	}
	buf := make([]byte, len(dst))
	n, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return 0, model.Wrap(model.CodeStoreIO, err, "读取缓存内容失败: %s", h.path)
	}
	copy(dst, buf[:n])
	return n, nil
}

// Write 仅在可写挂载下允许；内容写缓存 .data（上传由同步引擎另行传播）。
func (h *providerFileHandle) Write(ctx context.Context, off int64, src []byte) (int, error) {
	if h.provider.opt.ReadOnly {
		return 0, model.E(model.CodePermReadonly, "只读挂载不允许写入")
	}
	f, err := h.ensureFile(ctx)
	if err != nil {
		return 0, err
	}
	n, err := f.WriteAt(src, off)
	if err != nil {
		return 0, model.Wrap(model.CodeStoreIO, err, "写入缓存内容失败: %s", h.path)
	}
	return n, nil
}

// Flush 冲刷文件句柄。
func (h *providerFileHandle) Flush(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.file == nil {
		return nil
	}
	return h.file.Sync()
}

// Close 关闭文件并配对 TryOpen 计数（幂等）。
func (h *providerFileHandle) Close() error {
	var err error
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		if h.file != nil {
			err = h.file.Close()
		}
		h.mu.Unlock()
		if h.closeHandle != nil {
			if e := h.closeHandle(context.Background()); e != nil && err == nil {
				err = e
			}
		}
	})
	return err
}

// ensureFile 确保本地 .data 存在（必要时回源）。
func (h *providerFileHandle) ensureFile(ctx context.Context) (*os.File, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, model.E(model.CodeSysInvalidState, "文件句柄已关闭: %s", h.path)
	}
	if h.file != nil {
		h.mu.Unlock()
		return h.file, nil
	}
	h.mu.Unlock()

	cachePath := h.provider.opt.Cache.Layout().DataPath(h.keyHash)
	entry, err := h.provider.opt.Store.CacheEntries().Get(ctx, h.keyHash)
	if err != nil || !entry.State.HasContent() {
		if h.provider.opt.Hydrate == nil {
			return nil, model.E(model.CodeSysInvalidState, "回源管理器未装配，无法读取未缓存文件")
		}
		req := hydrate.HydrateRequest{
			Path: h.path, AccountID: h.cloud.Account, CloudID: h.cloudID,
			Version: h.version, Size: h.size, Critical: true, CloudPath: h.cloud,
		}
		task, hErr := h.provider.opt.Hydrate.Hydrate(ctx, req)
		if hErr != nil {
			return nil, hErr
		}
		if hErr := task.Wait(ctx); hErr != nil {
			return nil, hErr
		}
	}
	if err := os.MkdirAll(path.Dir(cachePath), 0o750); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "创建缓存目录失败")
	}
	f, err := os.OpenFile(cachePath, os.O_RDWR, 0o600)
	if err != nil && os.IsNotExist(err) {
		f, err = os.OpenFile(cachePath, os.O_CREATE|os.O_RDWR, 0o600)
	}
	if err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "打开缓存内容失败: %s", h.path)
	}
	h.mu.Lock()
	h.file = f
	h.mu.Unlock()
	return f, nil
}

// 编译期断言：Provider 满足平台中立数据面。
var _ fsapi.FsProvider = (*Provider)(nil)
