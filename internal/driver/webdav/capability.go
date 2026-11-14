// 本文件承载 WebDAV 驱动的能力声明与"降级事实 → 能力修正"的推导。
//
// 为什么能力要能被探测修正：WebDAV 只是协议族，不同服务端差别巨大——
// Apache mod_dav 支持 MOVE/COPY，某些网盘网关只实现了 GET/PUT/PROPFIND；
// Range 更是重灾区（部分实现回 200 + 全量 Body 而不是 206）。
// 这些差异**不能靠配置项**让用户填，必须探测后自动降级，否则用户会在
// 传大文件到一半时收到一个毫无线索的失败。

package webdav

import (
	"github.com/cloudsync/drive/internal/model"
)

// DefaultCapability 返回 WebDAV 驱动的默认能力声明（未经探测的保守值）。
//
// 关键取舍：
//   - **不支持分片**：标准 WebDAV 没有分片上传（RFC 4918 的 PUT 是原子的整文件替换），
//     所以 PlanChunks 永远给出 single_shot，引擎走"整文件 PUT"；
//     这也是「1 个 500MB 文件要一次 PUT 完」的原因，M2 需要用 T-21 的单文件进度兜住。
//   - **MaxFileSize 留 0（未知）**：WebDAV 不报单文件上限，配额走 507 反馈。
//   - **SupportsHash=false**：标准协议只有 ETag，且 ETag 的语义是"内容是否变化"
//     而不是固定算法哈希（Nextcloud 是 mtime+size，Apache 是 inode+mtime+size），
//     拿它当 SHA-256 用会把"同一文件不同服务器"判定成不同内容。
//   - **CaseSensitive=true**：按 RFC，WebDAV 路径大小写敏感（底层文件系统可能不敏感，
//     但协议层不允许我们假设，交给同步引擎的 PARAM_CASE_COLLISION 兜）。
func DefaultCapability() model.Capability {
	return model.Capability{
		DriveID:  DriverID,
		DriveVer: DriverVersion,

		// ---- 上传分片：标准 WebDAV 无此概念 ----
		SupportsMultipart:    false,
		MinChunkSize:         0,
		MaxChunkSize:         0,
		ChunkSizeAlignment:   1,
		MaxChunks:            0,
		MaxFileSize:          0,
		RequireUniformChunks: false,
		SingleShotMaxSize:    0,

		// ---- 下载：默认乐观，Probe 会实测修正 ----
		SupportsRange:    true,
		RangeGranularity: 0,

		// ---- 元数据 ----
		SupportsMove:      true,
		SupportsCopy:      true,
		SupportsRename:    true,
		SupportsMkdir:     true,
		SupportsHash:      false,
		HashAlgo:          "",
		SupportsQuota:     false,
		SupportsTrash:     false,
		SupportsDelta:     false,
		SupportsSearch:    false,
		SupportsThumbnail: false,

		// ---- 并发 ----
		MaxConcurrentUpload:   2,
		MaxConcurrentDownload: 4,
		MaxConcurrentMeta:     4,

		// ---- 语义 ----
		CaseSensitive:      true,
		MaxPathLen:         model.MaxPathBytes,
		PathSeparator:      model.PathSeparator,
		MTimesPrecisionSec: 1,

		// ---- v1.1 ----
		Spaces:             []model.SpaceSpec{DefaultSpace()},
		SupportsMultiSpace: false,
		ProtocolContract:   model.ContractPublic,
		AccessMode:         model.AccessStandardProtocol,
		RiskLevel:          model.RiskLow,
		CapabilityScope:    model.CapScopeAccount,
	}
}

// DefaultSpace 返回 WebDAV 单空间驱动的唯一空间声明。
//
// PathSegment 用 "根目录"：它是虚拟路径的第 3 段，**不随展示名变化**，
// 因此用户改展示名不会让已建立的同步盘绑定失效。
func DefaultSpace() model.SpaceSpec {
	return model.SpaceSpec{
		ID:          SpaceRootID,
		Kind:        model.SpacePersonal,
		DisplayName: "根目录",
		PathSegment: "根目录",
		QuotaScoped: true,
	}
}

// Degradation 是一条"能力降级事实"。
//
// 为什么不放进 model.Capability：能力结构是 openapi 契约（docs/openapi.yaml），
// 加字段会造成契约漂移；而"为什么降级"是诊断信息，属于驱动侧。
// 上层需要展示时读 Driver.Degradations()，API 层的 degraded 布尔则由能力位推导
// （!cap.SupportsMove ⇒ /files/move 响应 degraded=true，与 openapi 一致）。
type Degradation struct {
	// Aspect 是受影响的维度：move / copy / range。
	Aspect string `json:"aspect"`
	// Reason 是探测到的原因（如 "MOVE 返回 405"）。
	Reason string `json:"reason"`
	// Effect 是对上层的实际影响（如 "改为 COPY+DELETE 模拟，单次操作变两次往返"）。
	Effect string `json:"effect"`
}

// 降级维度常量。
const (
	AspectMove  = "move"
	AspectCopy  = "copy"
	AspectRange = "range"
)

// probeFacts 是探测得到的事实集合（尚未折算成能力位）。
type probeFacts struct {
	// MoveSupported 表示服务端接受 MOVE 方法（默认乐观 true）。
	MoveSupported bool
	// CopySupported 表示服务端接受 COPY 方法（默认乐观 true）。
	CopySupported bool
	// RangeOK 表示服务端对 Range 请求回 206 且带 Content-Range。
	RangeOK bool
	// RangeProbed 为 false 表示"没找到可探测的对象"，RangeOK 不可信。
	RangeProbed bool
}

// deriveCapability 按探测事实修正能力声明，并返回降级清单。
//
// 纯函数：同样的 (base, facts) 永远得到同样的 (caps, degradations)，
// 所以可以在单测里穷举所有组合而不用起服务器。
func deriveCapability(base model.Capability, f probeFacts) (model.Capability, []Degradation) {
	caps := base
	degradations := make([]Degradation, 0, 3)

	// ---- MOVE ----
	if !f.MoveSupported {
		caps.SupportsMove = false
		// 重命名在 WebDAV 里就是"同目录内 MOVE"，MOVE 不通则重命名也不通原生路径。
		caps.SupportsRename = false
		degradations = append(degradations, Degradation{
			Aspect: AspectMove,
			Reason: "服务端不接受 MOVE 方法（405/501）",
			Effect: "移动/重命名改为 COPY+DELETE 模拟，耗时与流量翻倍；API 响应 degraded=true",
		})
	}
	// ---- COPY ----
	if !f.CopySupported {
		caps.SupportsCopy = false
		degradations = append(degradations, Degradation{
			Aspect: AspectCopy,
			Reason: "服务端不接受 COPY 方法（405/501）",
			Effect: "复制改为递归 GET+PUT 模拟，大目录会显著变慢；API 响应 degraded=true",
		})
	}
	// ---- Range ----
	//
	// 只有"实测过且不支持"才降级。没找到探测对象时保持乐观声明，
	// 理由：把"没测"当成"不支持"会让所有只读空账号的下载并发被无谓压到 1。
	if f.RangeProbed && !f.RangeOK {
		caps.SupportsRange = false
		// 无 Range 意味着随机读必须整文件重下（见增量设计 §6.7）：
		// 并发下载必须压到 1，否则 N 个读线程 = N 次全量下载，会直接把账号打爆。
		caps.MaxConcurrentDownload = 1
		degradations = append(degradations, Degradation{
			Aspect: AspectRange,
			Reason: "服务端忽略 Range（回 200 全量 Body 或无 Accept-Ranges）",
			Effect: "断点续传退化为整文件重下；并发下载降为 1；预取与水合降级",
		})
	}
	return caps.Normalize(), degradations
}

// hasAspect 判断降级清单里是否含某维度（测试与 UI 用）。
func hasAspect(list []Degradation, aspect string) bool {
	for _, d := range list {
		if d.Aspect == aspect {
			return true
		}
	}
	return false
}
