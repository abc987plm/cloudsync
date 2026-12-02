//go:build windows && cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// filehandle.go —— FUSE 句柄的最小运行态（M3 T-22）。
package winfsp

import (
	"sync"

	"github.com/cloudsync/drive/internal/fsapi"
)

// openFile 记录 FUSE fh → fsapi.FileHandle 的映射。
type openFile struct {
	path string
	file fsapi.FileHandle

	mu     sync.Mutex
	offset int64
}
