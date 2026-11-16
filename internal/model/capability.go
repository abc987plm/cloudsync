package model

import (
	"fmt"
	"strings"
	"time"
)

// SpaceKind 是空间的语义类别（openapi SpaceSpec.kind）。
type SpaceKind string

// 空间类别枚举。
const (
	// SpacePersonal 个人空间。
	SpacePersonal SpaceKind = "personal"
	// SpaceFamily 家庭/群组空间。
	SpaceFamily SpaceKind = "family"
	// SpaceShared 共享空间。
	SpaceShared SpaceKind = "shared"
	// SpaceBucket 对象存储桶。
	SpaceBucket SpaceKind = "bucket"
)

// SpaceState 是空间的运行期状态（openapi AccountSpace.state）。
type SpaceState string

// 空间运行期状态枚举。
const (
	// SpaceStateOK 可用。
	SpaceStateOK SpaceState = "ok"
	// SpaceStateReadonly 只读。
	SpaceStateReadonly SpaceState = "readonly"
	// SpaceStateUnavailable 不可用。
	SpaceStateUnavailable SpaceState = "unavailable"
	// SpaceStateHidden 用户已关闭该根。
	SpaceStateHidden SpaceState = "hidden"
)

// SpaceSpec 描述账号下的一个并列根（SDD 增量 §6.2）。
//
// PathSegment 是虚拟路径第 3 段，**不随展示名（如家庭组名）变化**：
// 展示名可变（用户能改），路径段不可变，否则改名会让所有同步盘绑定与索引失效。
type SpaceSpec struct {
	ID          string    `json:"id"`
	Kind        SpaceKind `json:"kind"`
	DisplayName string    `json:"displayName"`
	PathSegment string    `json:"pathSegment"`
	Readonly    bool      `json:"readonly"`
	QuotaScoped bool      `json:"quotaScoped"`
	RateScoped  bool      `json:"rateScoped"`
	Hidden      bool      `json:"hidden"`
	Optional    bool      `json:"optional"`
}

// SpaceInfo 是 Spaces() 的返回：空间声明 + 运行时状态（openapi AccountSpace）。
type SpaceInfo struct {
	SpaceSpec
	// State 是运行期状态。
	State SpaceState `json:"state"`
	// StateDetail 是状态说明（如"家庭云无权限"）。
	StateDetail string `json:"stateDetail,omitempty"`
	// Quota 是该空间的配额（QuotaScoped=false 时为账号级配额）。
	Quota Quota `json:"quota"`
	// Caps 仅在 CapabilityScope=space 时非空（空间级能力）。
	Caps *Capability `json:"caps,omitempty"`
}

// ContractLevel 是协议契约等级（openapi Capability.protocolContract）。
type ContractLevel uint8

// 协议契约等级枚举。
const (
	// ContractPublic 官方开放平台 + 公开文档 + 版本化。
	ContractPublic ContractLevel = iota
	// ContractCommunityVerified 官方网页协议，社区长期验证但非公开契约。
	ContractCommunityVerified
	// ContractUndocumented 纯逆向 / 私有客户端协议。
	ContractUndocumented
)

// MarshalText 实现 encoding.TextMarshaler，输出 openapi 的字符串值。
func (c ContractLevel) MarshalText() ([]byte, error) {
	return []byte(c.String()), nil
}

// String 返回 openapi 枚举字面量。
func (c ContractLevel) String() string {
	switch c {
	case ContractPublic:
		return "public"
	case ContractCommunityVerified:
		return "community_verified"
	case ContractUndocumented:
		return "undocumented"
	default:
		return "public"
	}
}

// AccessKind 是接入方式类型（openapi Capability.accessMode）。
type AccessKind uint8

// 接入方式枚举。
const (
	// AccessOfficialAPI 官方 API + OAuth2。
	AccessOfficialAPI AccessKind = iota
	// AccessQROAuth 扫码授权（官方或半官方）。
	AccessQROAuth
	// AccessPrivateClient 模拟客户端私有协议。
	AccessPrivateClient
	// AccessCookieWeb Cookie + 签名参数。
	AccessCookieWeb
	// AccessStandardProtocol WebDAV / S3 / SMB / SFTP / FTP 等标准协议。
	AccessStandardProtocol
)

// MarshalText 实现 encoding.TextMarshaler。
func (a AccessKind) MarshalText() ([]byte, error) { return []byte(a.String()), nil }

// String 返回 openapi 枚举字面量。
func (a AccessKind) String() string {
	switch a {
	case AccessOfficialAPI:
		return "official_api"
	case AccessQROAuth:
		return "qr_oauth"
	case AccessPrivateClient:
		return "private_client"
	case AccessCookieWeb:
		return "cookie_web"
	case AccessStandardProtocol:
		return "standard_protocol"
	default:
		return "official_api"
	}
}

// RiskLevel 是接入风险等级（openapi Capability.riskLevel）。
type RiskLevel uint8

// 风险等级枚举。
const (
	// RiskLow 低风险（官方公开契约）。
	RiskLow RiskLevel = iota
	// RiskMedium 中风险。
	RiskMedium
	// RiskHigh 高风险，UI 必须展示「受限接入」角标。
	RiskHigh
)

// MarshalText 实现 encoding.TextMarshaler。
func (r RiskLevel) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

// String 返回 openapi 枚举字面量。
func (r RiskLevel) String() string {
	switch r {
	case RiskLow:
		return "low"
	case RiskMedium:
		return "medium"
	case RiskHigh:
		return "high"
	default:
		return "low"
	}
}

// CapScope 是能力粒度（openapi Capability.capabilityScope）。
type CapScope uint8

// 能力粒度枚举。
const (
	// CapScopeAccount 能力在账号内统一。
	CapScopeAccount CapScope = iota
	// CapScopeSpace 能力按空间不同（如家庭云只读）。
	CapScopeSpace
)

// MarshalText 实现 encoding.TextMarshaler。
func (c CapScope) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

// String 返回 openapi 枚举字面量。
func (c CapScope) String() string {
	if c == CapScopeSpace {
		return "space"
	}
	return "account"
}

// ProtocolID 是驱动使用的协议标识（仅驱动自身与账号页可读，业务层禁止按协议分支）。
type ProtocolID string

// 已知协议 ID（天翼云盘的强/弱协议）。单协议驱动返回空串。
const (
	// Proto189PC 天翼 PC 协议（强）。
	Proto189PC ProtocolID = "189pc"
	// Proto189 天翼 Web 协议（弱）。
	Proto189 ProtocolID = "189"
)

// RateLimitHints 是驱动自报的限流建议（SDD §4.3 决策 1）。
type RateLimitHints struct {
	QueriesPerSecond int      `json:"queriesPerSecond"`
	Burst            int      `json:"burst"`
	RetryAfterCodes  []int    `json:"retryAfterCodes"`
	BusinessCodes    []string `json:"businessCodes"`
	DailyQuotaBytes  int64    `json:"dailyQuotaBytes"`
}

// Capability 是驱动对自身约束的完整声明——驱动的"一等公民"（SDD §4.3 决策 1）。
//
// 铁律：上层业务只按本结构分支，**禁止**出现 `if driveID == "baidu"` 这类判断。
// 零值语义 = 不支持/不限制；凡是影响正确性的字段（MaxChunkSize / MaxChunks /
// SingleShotMaxSize）必须显式赋值，由 driver.Registry 在注册时 Validate() 强校验。
type Capability struct {
	DriveID  string `json:"driveId"`
	DriveVer string `json:"driveVer"`

	// ---- 上传分片 ----
	SupportsMultipart    bool  `json:"supportsMultipart"`
	MinChunkSize         int64 `json:"minChunkSize"`
	MaxChunkSize         int64 `json:"maxChunkSize"`
	ChunkSizeAlignment   int64 `json:"chunkSizeAlignment"`
	MaxChunks            int32 `json:"maxChunks"`
	MaxFileSize          int64 `json:"maxFileSize"`
	RequireUniformChunks bool  `json:"requireUniformChunks"`
	SingleShotMaxSize    int64 `json:"singleShotMaxSize"`

	// ---- 下载 ----
	SupportsRange    bool  `json:"supportsRange"`
	RangeGranularity int64 `json:"rangeGranularity"`

	// ---- 元数据能力 ----
	SupportsMove        bool     `json:"supportsMove"`
	SupportsCopy        bool     `json:"supportsCopy"`
	SupportsRename      bool     `json:"supportsRename"`
	SupportsMkdir       bool     `json:"supportsMkdir"`
	SupportsHash        bool     `json:"supportsHash"`
	HashAlgo            string   `json:"hashAlgo"`
	SupportsRapidUpload bool     `json:"supportsRapidUpload"`
	SupportsQuota       bool     `json:"supportsQuota"`
	SupportsTrash       bool     `json:"supportsTrash"`
	SupportsDelta       bool     `json:"supportsDelta"`
	SupportedDeltaKinds []string `json:"supportedDeltaKinds"`
	SupportsSearch      bool     `json:"supportsSearch"`
	SupportsThumbnail   bool     `json:"supportsThumbnail"`

	// ---- 并发与限流 ----
	MaxConcurrentUpload   int            `json:"maxConcurrentUpload"`
	MaxConcurrentDownload int            `json:"maxConcurrentDownload"`
	MaxConcurrentMeta     int            `json:"maxConcurrentMeta"`
	RateLimitHints        RateLimitHints `json:"rateLimitHints"`

	// ---- 语义差异 ----
	CaseSensitive       bool     `json:"caseSensitive"`
	EventualConsistency bool     `json:"eventualConsistency"`
	MaxPathLen          int      `json:"maxPathLen"`
	IllegalNameChars    string   `json:"illegalNameChars"`
	ReservedNames       []string `json:"reservedNames"`
	MTimesPrecisionSec  int      `json:"mTimesPrecisionSec"`
	PathSeparator       string   `json:"pathSeparator"`
	MaxDirDepth         int      `json:"maxDirDepth"`

	// ---- [v1.1] ① 多空间 ----
	Spaces             []SpaceSpec `json:"spaces"`
	SupportsMultiSpace bool        `json:"supportsMultiSpace"`

	// ---- [v1.1] ② 限速与会员相关性 ----
	SpeedTieredByMembership bool  `json:"speedTieredByMembership"`
	ExpectedSpeedBps        int64 `json:"expectedSpeedBps"`
	MembershipProbeable     bool  `json:"membershipProbeable"`

	// ---- [v1.1] ③ 协议契约等级 ----
	ProtocolContract ContractLevel `json:"protocolContract"`
	// ---- [v1.1] ④ 接入方式类型 ----
	AccessMode AccessKind `json:"accessMode"`
	// ---- [v1.1] ⑤ 风险等级 ----
	RiskLevel RiskLevel `json:"riskLevel"`
	// ---- [v1.1] ⑥ 能力粒度 ----
	CapabilityScope CapScope `json:"capabilityScope"`
}

// Normalize 把零值补齐为可用默认值（不修改语义性声明）。
//
// 调用时机：驱动在 Register 之前调用一次，避免各驱动重复写 "Alignment: 1" 这种噪音。
func (c Capability) Normalize() Capability {
	if c.ChunkSizeAlignment <= 0 {
		c.ChunkSizeAlignment = 1
	}
	if c.PathSeparator == "" {
		c.PathSeparator = "/"
	}
	if c.SupportsMultipart && c.MaxConcurrentUpload <= 0 {
		c.MaxConcurrentUpload = 2
	}
	if c.MaxConcurrentDownload <= 0 {
		c.MaxConcurrentDownload = 2
	}
	if c.MaxConcurrentMeta <= 0 {
		c.MaxConcurrentMeta = 2
	}
	if !c.SupportsMultipart {
		// 不支持分片就不该有分片上限，交给 Validate 的 S3 规则保持一致。
		c.MaxChunks = 0
	}
	if c.Spaces == nil {
		c.Spaces = []SpaceSpec{}
	}
	return c
}

// PathSegmentOf 返回指定 spaceID 的路径段；找不到时返回空串。
func (c Capability) PathSegmentOf(spaceID string) string {
	for _, s := range c.Spaces {
		if s.ID == spaceID {
			return s.PathSegment
		}
	}
	return ""
}

// SpaceByID 返回指定空间声明；ok=false 表示不存在。
func (c Capability) SpaceByID(spaceID string) (SpaceSpec, bool) {
	for _, s := range c.Spaces {
		if s.ID == spaceID {
			return s, true
		}
	}
	return SpaceSpec{}, false
}

// SpaceBySegment 判断虚拟路径的某一段是否为**声明的**空间段。
//
// 用途：区分"/drive/account/<段>"里的 <段> 是空间根还是普通目录。
// 未声明任何空间的驱动（如 mock）第一段就是普通目录，绝不能被当作空间根。
func (c Capability) SpaceBySegment(seg string) (SpaceSpec, bool) {
	if seg == "" {
		return SpaceSpec{}, false
	}
	for _, s := range c.Spaces {
		if s.PathSegment == seg {
			return s, true
		}
	}
	return SpaceSpec{}, false
}

// Validate 校验能力声明的自洽性（两段式：先结构、后语义）。
//
// 结构校验只做 O(字段数) 的比较与位运算，实测 < 5µs/驱动（远低于 0.5ms 门禁，
// 因为它在驱动注册期跑，不能让 80 个驱动的启动预算爆掉）。
// 语义校验会遍历 Spaces（通常 ≤3 个），仍然很轻，但被单独拆出以便
// 1) T-35 的注册期只跑结构校验；2) 单测可以分别断言两段。
func (c Capability) Validate() error {
	if err := c.ValidateStructure(); err != nil {
		return err
	}
	return c.validateSemantic()
}

// ValidateStructure 是结构校验（快速路径，禁止在此分配大对象）。
func (c Capability) ValidateStructure() error {
	// S1：驱动 ID 必填，否则能力矩阵与索引键都会出现空键。
	if strings.TrimSpace(c.DriveID) == "" {
		return capabilityErr(c.DriveID, "DriveID", "不得为空")
	}
	// S2：分片上下界不得倒置。
	if c.MinChunkSize < 0 || c.MaxChunkSize < 0 {
		return capabilityErr(c.DriveID, "MinChunkSize/MaxChunkSize", "不得为负")
	}
	if c.MinChunkSize > 0 && c.MaxChunkSize > 0 && c.MinChunkSize > c.MaxChunkSize {
		return capabilityErr(c.DriveID, "MinChunkSize/MaxChunkSize",
			fmt.Sprintf("MinChunkSize(%d) > MaxChunkSize(%d)", c.MinChunkSize, c.MaxChunkSize))
	}
	// S3：不支持分片却声明了分片数上限 —— 声明自相矛盾。
	if !c.SupportsMultipart && c.MaxChunks != 0 {
		return capabilityErr(c.DriveID, "MaxChunks",
			fmt.Sprintf("SupportsMultipart=false 时 MaxChunks 必须为 0，实际 %d", c.MaxChunks))
	}
	// S4：支持分片却没给下界 —— 规划算法无法判定"末片过小"。
	if c.SupportsMultipart && c.MinChunkSize <= 0 && c.MaxChunks > 0 {
		return capabilityErr(c.DriveID, "MinChunkSize", "声明支持分片且限制分片数时必须给出最小分片")
	}
	// S5：分片对齐必须是 2 的幂（服务端按块对齐）且不超过最大分片。
	if c.ChunkSizeAlignment < 0 {
		return capabilityErr(c.DriveID, "ChunkSizeAlignment", "不得为负")
	}
	if c.ChunkSizeAlignment > 1 {
		if c.ChunkSizeAlignment&(c.ChunkSizeAlignment-1) != 0 {
			return capabilityErr(c.DriveID, "ChunkSizeAlignment",
				fmt.Sprintf("%d 不是 2 的幂", c.ChunkSizeAlignment))
		}
		if c.MaxChunkSize > 0 && c.ChunkSizeAlignment > c.MaxChunkSize {
			return capabilityErr(c.DriveID, "ChunkSizeAlignment",
				fmt.Sprintf("%d 大于 MaxChunkSize(%d)", c.ChunkSizeAlignment, c.MaxChunkSize))
		}
	}
	// S6：最小分片必须能被对齐粒度整除，否则下界不可达（对齐后必然 > MinChunkSize）。
	if c.ChunkSizeAlignment > 1 && c.MinChunkSize > 0 && c.MinChunkSize%c.ChunkSizeAlignment != 0 {
		return capabilityErr(c.DriveID, "MinChunkSize",
			fmt.Sprintf("%d 不能被对齐粒度 %d 整除", c.MinChunkSize, c.ChunkSizeAlignment))
	}
	// S7：单发上限不得为负，也不得超过单文件上限（否则声明了也发不出去）。
	if c.SingleShotMaxSize < 0 {
		return capabilityErr(c.DriveID, "SingleShotMaxSize", "不得为负")
	}
	if c.MaxFileSize > 0 && c.SingleShotMaxSize > c.MaxFileSize {
		return capabilityErr(c.DriveID, "SingleShotMaxSize",
			fmt.Sprintf("%d 大于 MaxFileSize(%d)", c.SingleShotMaxSize, c.MaxFileSize))
	}
	// S8：声明了增量却给不出变更类型、并发/限流出现负值 —— 都会让上层决策退化。
	if c.SupportsDelta && len(c.SupportedDeltaKinds) == 0 {
		return capabilityErr(c.DriveID, "SupportedDeltaKinds", "SupportsDelta=true 时不得为空")
	}
	if c.MaxConcurrentUpload < 0 || c.MaxConcurrentDownload < 0 || c.MaxConcurrentMeta < 0 {
		return capabilityErr(c.DriveID, "MaxConcurrent*", "不得为负")
	}
	h := c.RateLimitHints
	if h.QueriesPerSecond < 0 || h.Burst < 0 || h.DailyQuotaBytes < 0 {
		return capabilityErr(c.DriveID, "RateLimitHints", "不得为负")
	}
	// 第 9 条（P1-11）：声明了单文件上限，就必须证明分片容量够用。
	if c.MaxFileSize > 0 && c.MaxChunks > 0 && c.MaxChunkSize > 0 {
		capacity := int64(c.MaxChunks) * c.MaxChunkSize
		if capacity < c.MaxFileSize {
			return capabilityErr(c.DriveID, "MaxChunks*MaxChunkSize",
				fmt.Sprintf("%d×%d=%d 小于 MaxFileSize(%d) —— 该驱动无法上传超限文件",
					c.MaxChunks, c.MaxChunkSize, capacity, c.MaxFileSize))
		}
	}
	return nil
}

// validateSemantic 是语义校验（v1.1 五组 + 跨字段自洽）。
func (c Capability) validateSemantic() error {
	// V1：多空间布尔必须与 Spaces 长度一致，否则 UI 会误判层级。
	if c.SupportsMultiSpace != (len(c.Spaces) > 1) {
		return capabilityErr(c.DriveID, "SupportsMultiSpace",
			fmt.Sprintf("与 len(Spaces)=%d 不一致", len(c.Spaces)))
	}
	// V2：空间 ID / 路径段不得为空，路径段不得含 Windows 非法字符。
	seen := make(map[string]struct{}, len(c.Spaces))
	for _, s := range c.Spaces {
		if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.PathSegment) == "" {
			return capabilityErr(c.DriveID, "Spaces", "ID/PathSegment 不得为空")
		}
		if strings.ContainsAny(s.PathSegment, `/\:*?"<>|`) {
			return capabilityErr(c.DriveID, "Spaces",
				"PathSegment 含非法字符: "+s.PathSegment)
		}
		// V3：路径段在账号内必须唯一，否则虚拟路径不可区分。
		key := strings.ToLower(s.PathSegment)
		if _, dup := seen[key]; dup {
			return capabilityErr(c.DriveID, "Spaces", "PathSegment 重复: "+s.PathSegment)
		}
		seen[key] = struct{}{}
	}
	// V4：速率量级不得为负。
	if c.ExpectedSpeedBps < 0 {
		return capabilityErr(c.DriveID, "ExpectedSpeedBps", "不得为负")
	}
	// V5：未公开契约不得声明低风险（FR-1K 第 4 条的风险角标不能被绕过）。
	if c.ProtocolContract == ContractUndocumented && c.RiskLevel == RiskLow {
		return capabilityErr(c.DriveID, "RiskLevel", "未公开契约驱动不得标为 low")
	}
	// V6：账号级能力粒度下，空间之间只能有 Readonly 差异。
	if c.CapabilityScope == CapScopeAccount && countNonReadonlyDiffs(c.Spaces) > 0 {
		return capabilityErr(c.DriveID, "CapabilityScope",
			"空间存在非只读差异，必须声明 CapScopeSpace")
	}
	return nil
}

// countNonReadonlyDiffs 统计空间声明中"除 Readonly 之外"的差异项数。
//
// 只有 QuotaScoped / RateScoped 参与判定：它们决定配额与限流桶是否独立，
// 正是账号级粒度（CapabilityScope=account）无法表达的东西。
func countNonReadonlyDiffs(spaces []SpaceSpec) int {
	if len(spaces) < 2 {
		return 0
	}
	base := spaces[0]
	n := 0
	for _, s := range spaces[1:] {
		if s.QuotaScoped != base.QuotaScoped || s.RateScoped != base.RateScoped {
			n++
		}
	}
	return n
}

// capabilityErr 构造带驱动名与字段名的能力声明错误。
func capabilityErr(driveID, field, reason string) *AppError {
	msg := field + ": " + reason
	if driveID != "" {
		msg = driveID + ": " + field + ": " + reason
	}
	return E(CodeSysInvalidState, msg)
}

// ProbeVerdict 是主动探测的结论文举（openapi AuthProbeResult.verdict）。
type ProbeVerdict string

// 探测结论枚举（7 分类，FR-1D）。
const (
	// ProbeOK 存活。
	ProbeOK ProbeVerdict = "ok"
	// ProbeExpired 已过期（需刷新）。
	ProbeExpired ProbeVerdict = "expired"
	// ProbeInvalidGrant 授权被吊销。
	ProbeInvalidGrant ProbeVerdict = "invalid_grant"
	// ProbeCaptchaRequired 需要人工验证。
	ProbeCaptchaRequired ProbeVerdict = "captcha_required"
	// ProbeTempBlocked 短时封禁。
	ProbeTempBlocked ProbeVerdict = "temp_blocked"
	// ProbeProtocolChanged 协议变更。
	ProbeProtocolChanged ProbeVerdict = "protocol_changed"
	// ProbeNetError 网络错误（不改变账号状态）。
	ProbeNetError ProbeVerdict = "net_error"
)

// AuthProbeResult 是 AuthProbe() 的返回值（FR-1D 失效分类）。
type AuthProbeResult struct {
	Verdict    ProbeVerdict  `json:"verdict"`
	ErrorCode  string        `json:"errorCode,omitempty"`
	HTTPStatus int           `json:"httpStatus"`
	BizCode    string        `json:"bizCode,omitempty"`
	LatencyMs  int           `json:"latencyMs"`
	RetryAfter time.Duration `json:"-"`
	Suggest    string        `json:"suggest,omitempty"`
}

// ThrottleVerdict 是限速徽标的三态结论（增量设计 §6.2.1 / UAT-24 口径）。
type ThrottleVerdict string

// 三态枚举。文案载体：locales/zh-CN.json 的 throttle.* 键。
const (
	// ThrottleUnknown 未知：MembershipProbeable=false 时恒为此值，
	// **禁止任何推断词**（疑似/可能/大概…），也禁止从 ExpectedSpeedBps>0 反推会员身份。
	// 该态不计入 UAT-24 一致率，断言为「徽标 == 未知」。
	ThrottleUnknown ThrottleVerdict = "unknown"
	// ThrottleTiered 非会员限速：会员分级存在且探测为非会员。
	ThrottleTiered ThrottleVerdict = "tiered"
	// ThrottleMember 会员：会员分级存在且探测为会员。
	ThrottleMember ThrottleVerdict = "member"
	// ThrottleNone 无会员分级：探测可用但没有会员分级（SpeedTieredByMembership=false）。
	ThrottleNone ThrottleVerdict = "none"
)

// ThrottleVerdict 返回该能力声明下的限速徽标三态（§6.2.1 表的唯一 model 侧事实源）。
//
// 硬约束：
//  1. MembershipProbeable=false 时**短路返回 ThrottleUnknown**，连 ExpectedSpeedBps 都不读
//     （防止 0 值被渲染成 "0 KB/s" 这类假数据）；
//  2. SpeedTieredByMembership=false 且探测可用 → ThrottleNone（不展示限速徽标）；
//  3. SpeedTiered=true 且探测可用 → Tiered/Member 二选一由 membership 实参决定，
//     本函数按 isMember 参数落定（探测结果不进 Capability，调用方传入）。
func (c Capability) ThrottleVerdict(isMember bool) ThrottleVerdict {
	if !c.MembershipProbeable {
		return ThrottleUnknown
	}
	if !c.SpeedTieredByMembership {
		return ThrottleNone
	}
	if isMember {
		return ThrottleMember
	}
	return ThrottleTiered
}
