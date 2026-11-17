// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载 alist 派生驱动的能力声明与 Probe 校正。
//
// 保守原则（与 webdav/capability 同源）：Capability() 是纯内存读，
// 编译期只能给"最保守"的声明；需要动态的维度（写接口是否实现、
// 分片/配额等）交给 Probe 用**接口断言**实测 —— alist 的写操作是
// 独立可选接口（Mkdir/Move/Copy/Remove/Put…），驱动没实现哪个接口
// 对应能力位就是 false，这比猜一个乐观值安全得多。
package alistadapter

import (
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
)

// DefaultCapability 返回 alist 派生驱动的保守默认能力。
//
// 关键取舍：
//   - SupportsMultipart=false：alist 的 Put 是"流式整文件上传"，
//     分片与否是驱动内部实现细节，上层拿到的是单流接口 → 引擎走 single_shot；
//   - SupportsHash=false：不同盘下发的哈希算法不一，能力位按"可用算法集合"
//     报告会误导引擎的完整性校验（objToEntry 里仍会透传拿到的哈希）；
//   - SupportsQuota=false：最小依赖闭包里没有 op.About；
//   - SupportsDelta=false：上层退化为 SnapshotDelta（T-35 已实现）；
//   - 写能力（move/copy/rename/mkdir）乐观声明，Probe 按接口断言校正。
func DefaultCapability(meta driver.Meta) model.Capability {
	space := model.SpaceSpec{
		ID:          "root",
		Kind:        model.SpacePersonal,
		DisplayName: "根目录",
		PathSegment: "根目录",
		QuotaScoped: true,
	}
	return model.Capability{
		DriveID:  meta.ID,
		DriveVer: meta.Version,

		SupportsMultipart:    false,
		MinChunkSize:         0,
		MaxChunkSize:         0,
		ChunkSizeAlignment:   1,
		MaxChunks:            0,
		MaxFileSize:          0, // 未知
		RequireUniformChunks: false,
		SingleShotMaxSize:    0, // 未知

		SupportsRange:    true, // URL 下载默认支持 Range；实测失败由惰性降级处理
		RangeGranularity: 0,

		SupportsMove:        true,
		SupportsCopy:        true,
		SupportsRename:      true,
		SupportsMkdir:       true,
		SupportsHash:        false,
		HashAlgo:            "",
		SupportsRapidUpload: false,
		SupportsQuota:       false,
		SupportsTrash:       false,
		SupportsDelta:       false,
		SupportsSearch:      false,
		SupportsThumbnail:   false,

		MaxConcurrentUpload:   2,
		MaxConcurrentDownload: 4,
		MaxConcurrentMeta:     4,

		CaseSensitive:       true,
		EventualConsistency: true,
		MaxPathLen:          model.MaxPathBytes,
		PathSeparator:       model.PathSeparator,
		MTimesPrecisionSec:  1,

		// ---- v1.1 ----
		Spaces:             []model.SpaceSpec{space},
		SupportsMultiSpace: false,
		ProtocolContract:   model.ContractCommunityVerified,
		AccessMode:         model.AccessPrivateClient,
		RiskLevel:          model.RiskMedium,
		CapabilityScope:    model.CapScopeAccount,
	}
}

// probeCapability 对 alist 驱动做接口断言探测，校正写能力位。
//
// 纯内存断言 + 一次 root List 的存活确认由调用方（Adapter.Probe）负责；
// 本函数只做能力位推导（纯函数，可单测穷举）。
func probeCapability(base model.Capability, drv alistdriver.Driver) model.Capability {
	caps := base

	_, canMkdir := drv.(alistdriver.Mkdir)
	_, canMkdirR := drv.(alistdriver.MkdirResult)
	_, canMove := drv.(alistdriver.Move)
	_, canMoveR := drv.(alistdriver.MoveResult)
	_, canRename := drv.(alistdriver.Rename)
	_, canRenameR := drv.(alistdriver.RenameResult)
	_, canCopy := drv.(alistdriver.Copy)
	_, canCopyR := drv.(alistdriver.CopyResult)

	// Result 变体（返回 model.Obj）与非 Result 变体等价对待。
	caps.SupportsMkdir = canMkdir || canMkdirR
	// Move 不通则 Rename（同目录 MOVE）也不通 —— 与 webdav 探测语义一致。
	caps.SupportsMove = (canMove || canMoveR) && (canRename || canRenameR)
	caps.SupportsRename = caps.SupportsMove
	caps.SupportsCopy = canCopy || canCopyR
	// Delete 走 Remove 接口；未实现时运行期返回 ErrUnsupported，
	// 上层按 DRIVER_UNSUPPORTED 走回收站外语义，无需能力位。
	return caps.Normalize()
}
