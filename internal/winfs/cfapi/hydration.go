// SPDX-License-Identifier: AGPL-3.0-or-later
// hydration.go —— 原生 CfAPI 水合连接的平台中立编排层（M3 T-20b）。
//
// 回调只做「解析 + 投递」：CfFetchData 回调在 1ms 内返回，真实 IO 在后台
// worker 中由 FetchHandler 完成（生产注入 hydrate.Manager 的区间回源）。
// 能力判断绝不在此文件做：调用方必须依据 PlaceholderController.Effective() 注入。
package cfapi

import (
	"context"
	"log/slog"
	"sync"

	"github.com/cloudsync/drive/internal/logx"
)

// HydrateFetch 是一条 FETCH_DATA 回调解析后的载荷。
type HydrateFetch struct {
	Root        string
	RelPath     string
	Offset      int64
	Length      int64
	TransferKey int64
	ConnKey     uint64
}

// FetchHandler 处理一条水合请求（返回错误由 worker 记日志，回调本身不感知）。
type FetchHandler func(ctx context.Context, fetch HydrateFetch) error

// callbackContext 是回调与 worker 之间的共享上下文（平台中立字段）。
type callbackContext struct {
	root    string
	handler FetchHandler
	queue   chan HydrateFetch
	stop    chan struct{}
	once    sync.Once
}

// Connection 是一条 CfConnectSyncRoot 连接。
type Connection struct {
	Key uint64
	ctx *callbackContext
}

// Close 断开连接并停止 worker（幂等）。
func (c *Connection) Close() error {
	if c == nil || c.ctx == nil {
		return nil
	}
	c.ctx.once.Do(func() { close(c.ctx.stop) })
	return disconnectSyncRoot(c.Key)
}

// ConnectSyncRoot 注册回调表并连接同步根；平台不支持时返回 ErrProviderUnavailable。
func ConnectSyncRoot(root string, handler FetchHandler) (*Connection, error) {
	if root == "" || handler == nil {
		return nil, ErrProviderUnavailable
	}
	ctx := &callbackContext{
		root: root, handler: handler,
		queue: make(chan HydrateFetch, 256), stop: make(chan struct{}),
	}
	key, err := connectSyncRoot(root, ctx)
	if err != nil {
		return nil, err
	}
	go logx.Guard("cfapi_fetch", nil, func() {
		for {
			select {
			case <-ctx.stop:
				return
			case fetch := <-ctx.queue:
				if err := handler(context.Background(), fetch); err != nil {
					slog.Warn("cfapi.fetch_failed",
						"root", fetch.Root, "path", fetch.RelPath,
						"offset", fetch.Offset, "length", fetch.Length, "err", err.Error())
				}
			}
		}
	})
	return &Connection{Key: key, ctx: ctx}, nil
}

// ReportProgress 上报水合进度（需要真实连接时由平台绑定实现）。
func ReportProgress(connKey, transferKey uint64, done int64) error {
	return reportProgress(connKey, transferKey, done)
}
