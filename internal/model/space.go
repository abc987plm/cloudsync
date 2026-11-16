package model

import "time"

// 本文件是 T-35 驱动矩阵扩展的三张新表的行模型：
// account_spaces（空间元数据）、auth_probes（探测历史）、driver_sources（驱动来源与许可证）。
//
// 为什么行模型放 model 而不是 store：store 只依赖 model（SDD §2 分层约束），
// 接口签名里的行类型必须定义在依赖方向的下游。
// 凭证模型 CredentialKind 与 CredentialPolicy 见 account.go（既有定义，此处不重复）。

// AuthProbeTrigger 是一次探测的触发来源（auth_probes.trigger 列）。
type AuthProbeTrigger string

// 触发来源枚举。
const (
	// ProbeTriggerSchedule 定时探测（默认 15min，风控后拉长到 60min）。
	ProbeTriggerSchedule AuthProbeTrigger = "schedule"
	// ProbeTriggerUser 用户手动触发。
	ProbeTriggerUser AuthProbeTrigger = "user"
	// ProbeTriggerAfterReauth 重新授权后的确认探测。
	ProbeTriggerAfterReauth AuthProbeTrigger = "after_reauth"
	// ProbeTriggerStartup 启动期探测。
	ProbeTriggerStartup AuthProbeTrigger = "startup"
	// ProbeTriggerCapabilityInvalid 能力失效触发的复检。
	ProbeTriggerCapabilityInvalid AuthProbeTrigger = "capability_invalid"
)

// IsValid 判断触发来源是否合法。
func (t AuthProbeTrigger) IsValid() bool {
	switch t {
	case ProbeTriggerSchedule, ProbeTriggerUser, ProbeTriggerAfterReauth,
		ProbeTriggerStartup, ProbeTriggerCapabilityInvalid:
		return true
	default:
		return false
	}
}

// DriverOrigin 是驱动代码来源（driver_sources.origin 列）。
type DriverOrigin string

// 来源枚举。
const (
	// DriverOriginSelf 自研 clean-room。
	DriverOriginSelf DriverOrigin = "self"
	// DriverOriginThirdParty 派生自第三方（如 alist 移植）。
	DriverOriginThirdParty DriverOrigin = "third_party"
)

// IsValid 判断来源是否合法。
func (o DriverOrigin) IsValid() bool {
	return o == DriverOriginSelf || o == DriverOriginThirdParty
}

// AccountSpace 是 account_spaces 表的一行：账号下一个并列根的元数据。
//
// 这是多空间路径模型的唯一事实来源：虚拟路径第 3 段（PathSegment）不随展示名
// 变化——家庭组名用户可改（DisplayName），路径段永不可变，否则改名会让所有
// 同步盘绑定与索引失效（增量设计 §6.4）。
type AccountSpace struct {
	AccountID   string    `json:"accountId"`
	SpaceID     string    `json:"spaceId"` // root|personal|family|family2|bucket:xxx
	Kind        SpaceKind `json:"kind"`
	DisplayName string    `json:"displayName"`
	PathSegment string    `json:"pathSegment"`
	// ParentCloudID 是空间根在云端的 ID（禁止靠 List 推导）；空串 = 未知。
	ParentCloudID string `json:"parentCloudId,omitempty"`
	Readonly      bool   `json:"readonly"`
	Hidden        bool   `json:"hidden"`
	QuotaScoped   bool   `json:"quotaScoped"`
	RateScoped    bool   `json:"rateScoped"`
	// Quota 独立于账号级配额；QuotaScoped=false 时与账号配额一致。
	QuotaTotal     int64 `json:"quotaTotal"`
	QuotaUsed      int64 `json:"quotaUsed"`
	QuotaFetchedAt int64 `json:"quotaFetchedAt"`
	// CapsJSON 是空间级能力快照（CapabilityScope=space 时非空），原样存取不解析。
	CapsJSON     string     `json:"capsJson,omitempty"`
	CapsProbedAt int64      `json:"capsProbedAt"`
	State        SpaceState `json:"state"`
	StateDetail  string     `json:"stateDetail,omitempty"`
	LastSeenAt   int64      `json:"lastSeenAt"`
	CreatedAt    int64      `json:"createdAt"`
	UpdatedAt    int64      `json:"updatedAt"`
}

// AuthProbeRecord 是 auth_probes 表的一行：一次凭证存活探测的完整记录。
//
// 探测结论只存 verdict 与错误面，**绝不含凭证内容**（FR-17 脱敏边界不变）。
type AuthProbeRecord struct {
	// ID 由实现按自增主键回填（Append 后可读）。
	ID        int64            `json:"id"`
	AccountID string           `json:"accountId"`
	At        int64            `json:"at"`
	Trigger   AuthProbeTrigger `json:"trigger"`
	OK        bool             `json:"ok"`
	// Verdict 是探测结论（ProbeVerdict 的字符串形态：ok/expired/invalid_grant/
	// captcha_required/temp_blocked/protocol_changed/net_error）；空串 = 未分类。
	Verdict    string `json:"verdict"`
	HTTPStatus int    `json:"httpStatus"`
	BizCode    string `json:"bizCode,omitempty"`
	LatencyMs  int    `json:"latencyMs"`
	ErrorCode  string `json:"errorCode,omitempty"`
}

// ProbeRecordOf 把一次探测结果转成落库记录（verdict 取 openapi 字符串形态）。
func ProbeRecordOf(accountID string, at int64, trigger AuthProbeTrigger, r *AuthProbeResult) AuthProbeRecord {
	rec := AuthProbeRecord{AccountID: accountID, At: at, Trigger: trigger}
	if r == nil {
		rec.OK = false
		rec.Verdict = string(ProbeNetError)
		return rec
	}
	rec.OK = r.Verdict == ProbeOK
	rec.Verdict = string(r.Verdict)
	rec.HTTPStatus = r.HTTPStatus
	rec.BizCode = r.BizCode
	rec.LatencyMs = r.LatencyMs
	rec.ErrorCode = r.ErrorCode
	return rec
}

// ProbeRetention 是探测历史的保留窗口（对齐 sync_actions 30 天口径的轻量版：7 天）。
const ProbeRetention = 7 * 24 * time.Hour

// DriverSource 是 driver_sources 表的一行：驱动来源与许可证（CI 与"关于"页双读）。
//
// 许可证一律 SPDX 标识；整仓 AGPL 后自研驱动同样标 AGPL-3.0-or-later
// （评审 P1-07：标 proprietary 会让"关于"页与 grep 门禁自相矛盾）。
type DriverSource struct {
	DriveID        string       `json:"driveId"`
	Origin         DriverOrigin `json:"origin"`
	License        string       `json:"license"`
	Derived        bool         `json:"derived"`
	Tier           string       `json:"tier"` // core|optional|experimental
	Host           string       `json:"host"` // main|alist_host|community
	UpstreamURL    string       `json:"upstreamUrl,omitempty"`
	UpstreamCommit string       `json:"upstreamCommit,omitempty"`
	// SourceOffer 是 AGPL 源码获取地址（合规流水线 R-C5 的数据源）。
	SourceOffer     string `json:"sourceOffer,omitempty"`
	SourceSHA256    string `json:"sourceSha256,omitempty"`
	CleanroomRecord string `json:"cleanroomRecord,omitempty"`
	AdmissionReport string `json:"admissionReport,omitempty"`
	AdmissionPassed bool   `json:"admissionPassed"`
	InstalledAt     int64  `json:"installedAt"`
	UpdatedAt       int64  `json:"updatedAt"`
}
