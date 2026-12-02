//go:build windows && cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// readahead.go —— 顺序读预取窗口（M3 T-22，默认 1MB × 4 块）。
//
// 只合并相邻块的读取；真正的缓存命中/回源由 fsapi.FileHandle.Read 决定。
// 未缓存且回源失败时直接上抛错误，绝不填 0 返回（Explorer 会显示全 0 内容）。
package winfsp

import (
	"context"
	"sync"

	"github.com/cloudsync/drive/internal/fsapi"
)

const (
	defaultReadAheadWindow = int64(1 << 20)
	defaultReadAheadBlocks = 4
)

// readAhead 是每卷共享的块缓存（FUSE 回调可能并发，必须加锁）。
type readAhead struct {
	window int64
	blocks int
	mu     sync.Mutex
	data   map[int64][]byte
	order  []int64
}

// newReadAhead 构造预取器；非法参数回落到默认值。
func newReadAhead(window int64, blocks int) *readAhead {
	if window <= 0 {
		window = defaultReadAheadWindow
	}
	if blocks <= 0 {
		blocks = defaultReadAheadBlocks
	}
	return &readAhead{window: window, blocks: blocks, data: make(map[int64][]byte)}
}

// read 从 off 读 len(dst) 字节；跨块时逐块拷贝。
func (r *readAhead) read(ctx context.Context, h fsapi.FileHandle, off int64, dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	total := 0
	for total < len(dst) {
		pos := off + int64(total)
		block := pos / r.window
		inner := pos - block*r.window
		buf, err := r.block(ctx, h, block)
		if err != nil {
			return total, err
		}
		if inner >= int64(len(buf)) {
			return total, nil // EOF：绝不把未读区域填 0
		}
		n := copy(dst[total:], buf[inner:])
		if n == 0 {
			return total, nil
		}
		total += n
	}
	return total, nil
}

// block 取一个预取块（命中缓存直接返回，未命中读满窗口）。
func (r *readAhead) block(ctx context.Context, h fsapi.FileHandle, index int64) ([]byte, error) {
	r.mu.Lock()
	if buf, ok := r.data[index]; ok {
		r.mu.Unlock()
		return buf, nil
	}
	r.mu.Unlock()

	buf := make([]byte, r.window)
	n, err := h.Read(ctx, index*r.window, buf)
	if err != nil {
		return nil, err
	}
	if n < 0 {
		n = 0
	}
	buf = buf[:n]
	r.mu.Lock()
	r.data[index] = buf
	r.order = append(r.order, index)
	for len(r.order) > r.blocks {
		oldest := r.order[0]
		r.order = r.order[1:]
		delete(r.data, oldest)
	}
	r.mu.Unlock()
	return buf, nil
}
