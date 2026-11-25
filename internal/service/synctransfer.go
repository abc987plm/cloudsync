// SPDX-License-Identifier: AGPL-3.0-or-later
// synctransfer.go —— 同步引擎的传输任务提交器（P0 十轮 Bug 1 修复）。
//
// 背景：同步引擎构造的任务里，云端侧路径是**账号内相对路径**
// （如 "我的文档/readme.txt"），而 TransferTask.SrcPath/DstPath 的契约是
// **完整虚拟路径**（"/driveId/alias/rel"，见 model.ParseCloudPath 与
// transport/upload|download 的校验）。两者语义不同，引擎不感知 alias，
// 因此在 service 层统一补全——引擎单测仍可注入 fake 提交器独立运行。
package service

import (
	"context"
	"strings"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/sync"
)

// taskSubmitter 是同步引擎提交器的窄接口（*transport.Engine 满足）。
type taskSubmitter interface {
	Submit(ctx context.Context, t *model.TransferTask) error
}

// activeKeySource 对应 sync.ActiveKeySource（陈旧活动态自愈的判活能力）。
type activeKeySource interface {
	ActiveFileKeys(ctx context.Context, accountID string) (map[string]bool, error)
}

// syncTransferSubmitter 把同步任务的账号内相对路径补全为完整虚拟路径。
type syncTransferSubmitter struct {
	inner taskSubmitter
	// resolve 返回账号的（driveID, alias）；测试注入假实现。
	resolve func(ctx context.Context, accountID string) (driveID, alias string, err error)
}

// SyncTransfers 返回供同步对账引擎使用的提交器（engine 未装配时返回 nil，
// 引擎按 nil 处理为 dry-run——与既有语义一致）。
func (s *Service) SyncTransfers() sync.TransferSubmitter {
	if s.engine == nil {
		return nil
	}
	return &syncTransferSubmitter{
		inner: s.engine,
		resolve: func(ctx context.Context, accountID string) (string, string, error) {
			acc, err := s.opt.Store.Accounts().Get(ctx, accountID)
			if err != nil {
				return "", "", model.Wrap(model.CodeStoreNotFound, err,
					"同步任务所属账号不存在: %s", accountID)
			}
			return acc.DriveID, acc.Alias, nil
		},
	}
}

// Submit 实现 sync.TransferSubmitter。
//
// 仅改写**同步盘来源**的任务（t.SyncRootID != nil）：手工传输 API 的任务
// 本来就带完整虚拟路径，不能二次加前缀。上传补 DstPath、下载补 SrcPath。
func (p *syncTransferSubmitter) Submit(ctx context.Context, t *model.TransferTask) error {
	if t != nil && t.SyncRootID != nil && t.AccountID != "" {
		driveID, alias, err := p.resolve(ctx, t.AccountID)
		if err != nil {
			return err
		}
		prefix := "/" + driveID + "/" + alias
		switch t.Kind {
		case model.TransferUpload, model.TransferMkdir:
			// mkdir 与 upload 的落点同为云端虚拟路径（P0 十六轮）：对账传入的是
			// 账号内相对路径（"Docs/经典阅读"），必须补 /drive/alias 前缀，
			// 否则 ParseCloudPath 直接报"虚拟路径必须以 / 开头"。
			t.DstPath = prefix + "/" + strings.TrimPrefix(t.DstPath, "/")
		case model.TransferDownload:
			t.SrcPath = prefix + "/" + strings.TrimPrefix(t.SrcPath, "/")
		}
	}
	return p.inner.Submit(ctx, t)
}

// ActiveFileKeys 透传内层引擎的判活能力（P0 十轮：包装器必须转发可选接口，
// 否则 sync.ActiveKeySource 断言失败 → 陈旧 queued 行永远自愈不了）。
func (p *syncTransferSubmitter) ActiveFileKeys(ctx context.Context, accountID string) (map[string]bool, error) {
	if src, ok := p.inner.(activeKeySource); ok {
		return src.ActiveFileKeys(ctx, accountID)
	}
	return nil, nil
}
