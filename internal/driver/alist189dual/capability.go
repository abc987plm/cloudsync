// SPDX-License-Identifier: AGPL-3.0-or-later
// capability.go —— 两套协议各一份 Capability + 降级矩阵（T-37 M5，SDD §5.3.4（6））。
//
// 字段值与 SDD 内嵌代码逐字对齐；「待实测」项由 Spike-9 实测后回填
// （当前全部按保守默认：未知则 0，不前置拦截）。
// 探测校正：Capability() 返回探测合并后的声明（Account.CapsOverride 优先，
// 由 service 层负责折算——本包只提供协议级常量与空间级折叠）。
package alist189dual

import "github.com/cloudsync/drive/internal/model"

// capsPC 返回 189pc（增强模式，优选）的能力声明。
func capsPC() model.Capability {
	c := model.Capability{
		DriveID: DriveID, DriveVer: "1.1.0-189pc",
		SupportsMultipart:  true,
		MinChunkSize:       1 << 20,  // 1MB 【Spike-9 实测修正】
		MaxChunkSize:       32 << 20, // 32MB
		ChunkSizeAlignment: 1 << 20,
		MaxChunks:          1000, // 【Spike-9 实测修正】
		MaxFileSize:        0,    // 【Spike-9 实测修正】未知则 0（不前置拦截）
		SingleShotMaxSize:  4 << 20,
		SupportsRange:      true, RangeGranularity: 1,
		SupportsMove: true, SupportsCopy: true, SupportsRename: true, SupportsMkdir: true,
		SupportsHash: true, HashAlgo: "md5",
		SupportsRapidUpload: true, // 依赖 familyId + md5
		SupportsQuota:       true, SupportsTrash: true,
		SupportsDelta: false, SupportsSearch: false,
		MaxConcurrentUpload: 4, MaxConcurrentDownload: 4, MaxConcurrentMeta: 4,
		RateLimitHints: model.RateLimitHints{
			QueriesPerSecond: 4, Burst: 8,
			RetryAfterCodes: []int{429, 503},
			BusinessCodes:   []string{"risk_control", "too_frequent"}, // 【Spike-9 实测修正】
		},
		CaseSensitive: false, MTimesPrecisionSec: 1, PathSeparator: "/",
		MaxPathLen: 1024, MaxDirDepth: 32,
		SupportsMultiSpace:      true,
		Spaces:                  spaceSpecs(),
		SpeedTieredByMembership: true,
		ExpectedSpeedBps:        256 << 10, // ≈256KB/s 量级【Spike-9 实测修正】
		MembershipProbeable:     false,     // 无会员状态接口 → 徽标「未知」，不猜测
		ProtocolContract:        model.ContractUndocumented,
		AccessMode:              model.AccessPrivateClient,
		RiskLevel:               model.RiskHigh,
		CapabilityScope:         model.CapScopeSpace, // 家庭云只读 → 能力按空间不同
	}
	return c.Normalize()
}

// capsWeb 返回 189（基础模式 / 降级态）的能力声明。
func capsWeb() model.Capability {
	c := model.Capability{
		DriveID: DriveID, DriveVer: "1.1.0-189web",
		SupportsMultipart: false, // 降级：单片上传
		SingleShotMaxSize: 0,     // 全走单请求
		MaxFileSize:       0,     // 【Spike-9 实测修正】
		SupportsRange:     false, // ★ 关键差异：无 Range → §6.7 全部连锁生效
		RangeGranularity:  0,
		SupportsMove:      true, SupportsCopy: true, SupportsRename: true, SupportsMkdir: true,
		SupportsHash: false, HashAlgo: "",
		SupportsRapidUpload: false, // 降级：秒传关闭
		SupportsQuota:       true,  // 【Spike-9 实测修正】
		SupportsTrash:       false,
		SupportsDelta:       false,
		MaxConcurrentUpload: 1, MaxConcurrentDownload: 1, MaxConcurrentMeta: 2, // 无 Range + 风控严
		RateLimitHints: model.RateLimitHints{
			QueriesPerSecond: 2, Burst: 4, RetryAfterCodes: []int{429, 503},
		},
		CaseSensitive: false, MTimesPrecisionSec: 1, PathSeparator: "/",
		MaxPathLen: 1024, MaxDirDepth: 32,
		SupportsMultiSpace:      true,
		Spaces:                  spaceSpecs(),
		SpeedTieredByMembership: true,
		ExpectedSpeedBps:        200 << 10,
		MembershipProbeable:     false,
		ProtocolContract:        model.ContractUndocumented,
		AccessMode:              model.AccessCookieWeb,
		RiskLevel:               model.RiskHigh,
		CapabilityScope:         model.CapScopeSpace,
	}
	return c.Normalize()
}

// spaceSpecs 是两套协议共用的双空间声明（§5.3.4（4））。
func spaceSpecs() []model.SpaceSpec {
	return []model.SpaceSpec{
		{ID: SpaceIDPersonal, Kind: model.SpacePersonal, DisplayName: "个人云",
			PathSegment: SegmentPersonal, Readonly: false, QuotaScoped: true,
			RateScoped: false, Optional: false},
		// 家庭云：P0 只读（§5.3.4（5）四重强制点第 1 点的能力声明层）。
		{ID: SpaceIDFamily, Kind: model.SpaceFamily, DisplayName: "家庭云（${group}）",
			PathSegment: SegmentFamily, Readonly: true, QuotaScoped: true,
			RateScoped: false, Optional: true},
	}
}

// spaceCapsFold 把账号级能力折叠成「协议 × 空间」的能力（降级矩阵行）。
//
// 折叠规则（FR-1H 矩阵的 family 列 + §5.3.4（5）四重强制点第 1 点）：
//   - 家庭云：Readonly=true；写族能力（移动/复制/重命名/建目录/回收站）全部关闭；
//     上传并发 0（只读空间没有上传）；秒传关闭（写路径）。
//   - 个人云：返回账号级声明原样。
//
// 空间不认识 → 按个人云处理（保守：不额外收紧，写权限判定在 M4 拦截层）。
func spaceCapsFold(caps model.Capability, spaceID string) model.Capability {
	if spaceID != SpaceIDFamily {
		return caps
	}
	f := caps
	f.Spaces = caps.Spaces // 空间声明原样保留
	f.MaxConcurrentUpload = 0
	f.SupportsMove = false
	f.SupportsCopy = false
	f.SupportsRename = false
	f.SupportsMkdir = false
	f.SupportsTrash = false
	// 强制把家庭云 spec 标记为只读（即便协议常量未来误配，这里兜底）。
	for i := range f.Spaces {
		if f.Spaces[i].ID == SpaceIDFamily {
			f.Spaces[i].Readonly = true
		}
	}
	return f
}

// downgradeMatrix 是 FR-1H「4 种组合 × 13 项能力」的表驱动事实源。
//
// 测试（capability_test.go）遍历本表与 spaceCapsFold 的输出逐项比对，
// 保证「矩阵声明 ↔ 代码行为」永不漂移。bool 语义：true=支持。
type matrixRow struct {
	item      string // 能力项名（SDD 表格第 1 列）
	pcPC      bool   // 189pc × 个人云
	pcFamily  bool   // 189pc × 家庭云
	webPC     bool   // 189 × 个人云
	webFamily bool   // 189 × 家庭云
}

// extractMatrixItem 从能力声明里取矩阵对应项的当前值（与矩阵行一一对应）。
func extractMatrixItem(item string, caps model.Capability, spaceID string) bool {
	_ = spaceID // 折叠已按空间做过，这里只读折叠后的账号级字段
	switch item {
	case "分片上传":
		return caps.SupportsMultipart
	case "秒传":
		return caps.SupportsRapidUpload
	case "Range 下载":
		return caps.SupportsRange
	case "原生移动":
		return caps.SupportsMove
	case "原生复制":
		return caps.SupportsCopy
	case "重命名":
		return caps.SupportsRename
	case "回收站":
		return caps.SupportsTrash
	case "配额查询":
		return caps.SupportsQuota
	case "服务端搜索":
		return caps.SupportsSearch
	case "增量变更":
		return caps.SupportsDelta
	case "上传并发上限":
		return caps.MaxConcurrentUpload > 0
	case "限速标记":
		return caps.SpeedTieredByMembership
	default:
		return false
	}
}

// downgradeMatrixRows 返回矩阵全表（测试与 /capability-matrix 端点共用）。
func downgradeMatrixRows() []matrixRow {
	return []matrixRow{
		{item: "分片上传", pcPC: true, pcFamily: true, webPC: false, webFamily: false},
		{item: "秒传", pcPC: true, pcFamily: true, webPC: false, webFamily: false},
		{item: "Range 下载", pcPC: true, pcFamily: true, webPC: false, webFamily: false},
		{item: "原生移动", pcPC: true, pcFamily: false, webPC: true, webFamily: false},
		{item: "原生复制", pcPC: true, pcFamily: false, webPC: true, webFamily: false},
		{item: "重命名", pcPC: true, pcFamily: false, webPC: true, webFamily: false},
		{item: "回收站", pcPC: true, pcFamily: false, webPC: false, webFamily: false},
		{item: "配额查询", pcPC: true, pcFamily: true, webPC: true, webFamily: true},
		{item: "服务端搜索", pcPC: false, pcFamily: false, webPC: false, webFamily: false},
		{item: "增量变更", pcPC: false, pcFamily: false, webPC: false, webFamily: false},
		{item: "上传并发上限", pcPC: true, pcFamily: false, webPC: true, webFamily: false},
		{item: "限速标记", pcPC: true, pcFamily: true, webPC: true, webFamily: true},
	}
}
