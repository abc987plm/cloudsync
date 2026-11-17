// Package driver 定义统一驱动抽象、注册表、panic 隔离与 HTTP 客户端facade。
//
// 分层约束（SDD §2）：driver 只依赖 model。
// 禁止在 driver 包内 import sync / transport / api —— 否则依赖方向反转，架构立即腐化。
//
// 接口版本：本轮直接落地 **v2**（增量设计 §6.1「由于 T-04 尚未开工，直接以 v2 为准」），
// 不保留 v1 兼容层。v2 相对 v1 的差异：Probe 增加 spaceID、Quota 增加 spaceID、
// Delta 增加 budget、新增 Spaces 与 AuthProbe 两个方法。
package driver

import (
	"context"
	"io"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// Tier 是驱动注册分级（增量设计 §5.1）。
type Tier string

// 三级定义。
const (
	// TierCore 核心驱动：默认构建内置，必须有完整单测与契约测试。
	TierCore Tier = "core"
	// TierOptional 可选驱动：默认构建内置，但允许降级。
	TierOptional Tier = "optional"
	// TierExperimental 实验性驱动：默认不内置，需显式构建标签或插件目录加载。
	TierExperimental Tier = "experimental"
)

// IsValid 判断分级是否合法。
func (t Tier) IsValid() bool {
	return t == TierCore || t == TierOptional || t == TierExperimental
}

// Category 是驱动的分类（用于驱动目录页分区）。
type Category string

// 分类枚举（openapi /drivers?category= 的取值）。
const (
	// CategoryDomesticMain 国内主流。
	CategoryDomesticMain Category = "domestic_main"
	// CategoryDomesticOther 国内其他。
	CategoryDomesticOther Category = "domestic_other"
	// CategoryInternational 国际。
	CategoryInternational Category = "international"
	// CategorySelfHosted 自建（WebDAV/S3/SFTP…）。
	CategorySelfHosted Category = "selfhosted"
	// CategoryExperimental 实验性。
	CategoryExperimental Category = "experimental"
)

// IsValid 判断分类是否合法。
func (c Category) IsValid() bool {
	switch c {
	case CategoryDomesticMain, CategoryDomesticOther, CategoryInternational,
		CategorySelfHosted, CategoryExperimental:
		return true
	default:
		return false
	}
}

// Origin 是驱动代码来源（法律判定用）。
type Origin string

// 来源枚举。
const (
	// OriginSelf 自研。
	OriginSelf Origin = "self"
	// OriginThirdParty 派生自第三方。
	OriginThirdParty Origin = "third_party"
)

// License 是驱动代码许可证。
type License string

// 许可证枚举。
const (
	// LicenseProprietary 专有。
	LicenseProprietary License = "proprietary"
	// LicenseMIT MIT。
	LicenseMIT License = "MIT"
	// LicenseApache2 Apache-2.0。
	LicenseApache2 License = "Apache-2.0"
	// LicenseBSD3 BSD-3-Clause。
	LicenseBSD3 License = "BSD-3-Clause"
	// LicenseAGPL3 AGPL-3.0-or-later。
	LicenseAGPL3 License = "AGPL-3.0-or-later"
)

// HostKind 是驱动宿主类型（与 CI 的许可证门禁同源）。
type HostKind string

// 宿主类型枚举。
const (
	// HostMain 主进程内置。
	HostMain HostKind = "main"
	// HostAlistHost 经 alist 适配层内置。
	HostAlistHost HostKind = "alist_host"
	// HostCommunity 社区插件。
	HostCommunity HostKind = "community"
)

// Provenance 是驱动的编译期来源信息（**不进 Capability**，见增量设计 §6.3）。
//
// 为什么不进 Capability：能力可被 Probe 校正并缓存，而许可证是不随探测变化的编译期常量；
// 混在一起会让能力缓存把许可证也一起缓存，且 Validate() 的语义含混。
type Provenance struct {
	Origin         Origin   `json:"origin"`
	License        License  `json:"license"`
	UpstreamURL    string   `json:"upstreamUrl,omitempty"`
	UpstreamCommit string   `json:"upstreamCommit,omitempty"`
	Derived        bool     `json:"derived"`
	CleanRoomDoc   string   `json:"cleanRoomDoc,omitempty"`
	Host           HostKind `json:"host"`
	SourceOffer    string   `json:"sourceOffer,omitempty"`
}

// Meta 是驱动的编译期元信息，由各驱动在 init() 里注册。
type Meta struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	Version   string           `json:"version"`
	AuthKinds []model.AuthKind `json:"authKinds"`
	// IconSVG 是内联 SVG（≤4KB），避免额外静态资源。
	IconSVG  string `json:"iconSvg,omitempty"`
	Homepage string `json:"homepage,omitempty"`
	DocsURL  string `json:"docsUrl,omitempty"`

	Tier       Tier            `json:"tier"`
	Category   Category        `json:"category"`
	SearchKeys []string        `json:"searchKeys,omitempty"`
	RiskLevel  model.RiskLevel `json:"riskLevel"`

	// Credential 声明"这类驱动的凭据怎么续期"（评审 P2-15）。
	Credential model.CredentialPolicy `json:"credential"`

	Provenance Provenance `json:"provenance"`
}

// AuthRequest 是启动一次授权会话的请求。
type AuthRequest struct {
	Kind        model.AuthKind    `json:"kind"`
	Alias       string            `json:"alias"`
	Extra       map[string]string `json:"extra,omitempty"`
	AppKey      string            `json:"appKey,omitempty"`
	RedirectURI string            `json:"redirectUri,omitempty"`
}

// AuthSession 是授权会话的当前状态（HTTP 层轮询它）。
type AuthSession struct {
	SessionID  string           `json:"sessionId"`
	QRImagePNG []byte           `json:"-"`
	QRContent  string           `json:"qrContent,omitempty"`
	ExpiresAt  time.Time        `json:"expiresAt"`
	Status     model.AuthStatus `json:"status"`
	// Credentials 在 Status=authorized 时由驱动填入，由上层加密落盘（绝不出现在 API 响应里）。
	Credentials map[string]string `json:"-"`
	// Settings 是驱动需要的非敏感配置（如 WebDAV 的 url/root）。
	Settings map[string]string `json:"-"`
	// Nickname 是云端昵称（授权成功后回填）。
	Nickname string `json:"nickname,omitempty"`
}

// AuthPoller 是会话式授权的单步推进面（HTTP 轮询模型用）。
//
// AuthFlow 负责"启动会话"（生成二维码并返回 pending 会话），本接口负责
// "推进一次"：service 层持有该句柄即可用 GET 轮询模型驱动扫码状态机，
// 不必在服务端阻塞等待（RunQRSession 那种一次性编排适合 CLI/批处理）。
// 驱动不支持会话式授权时不用实现；service 会返回 DRIVER_UNSUPPORTED。
type AuthPoller interface {
	PollAuth(ctx context.Context, sessionID string) (AuthSession, error)
}

// UploadSession 是一次上传的上下文（由传输引擎构造，驱动**不得**改 plan）。
type UploadSession struct {
	// Path 是目标文件路径（含文件名）。
	Path model.CloudPath
	// Size 是文件总字节数。
	Size int64
	// Plan 是引擎按 Capability 算好的分片方案。
	Plan model.Plan
	// Data 是断点续传时的旧会话；首次上传为零值。
	Data model.UploadSessionData
	// Hash 是可选的内容哈希（秒传/完整性校验用）。
	Hash model.HashSet
	// ParentID 是目标目录的云端 ID（部分驱动需要）。
	ParentID string
	// Progress 是已发送字节数的回调（可为 nil），由引擎负责节流。
	//
	// 为什么需要它（T-05 增补）：整文件 PUT 类驱动（WebDAV/SFTP）在驱动内部
	// 才知道"已经写出去多少字节"，引擎在外部只能看到 0 或完成。
	// 没有它，这些驱动的上传进度条永远是 0% → 100%。
	// 对称于 DownloadOptions.Progress，同样**不保证**调用频率，也不保证最后一次
	// 回调等于 Size（失败时就不会）。
	Progress func(sent int64)
}

// DeleteOptions 是删除参数。
type DeleteOptions struct {
	// Trash 为 true 表示优先走回收站（cap.SupportsTrash=false 时忽略）。
	Trash bool `json:"trash"`
	// IfMatchEtag 非空时做条件删除。
	IfMatchEtag string `json:"ifMatchEtag,omitempty"`
}

// DownloadOptions 是下载参数。
type DownloadOptions struct {
	// Range 非 nil 时只下载该区间。
	Range *model.ByteRange
	// ExpectedSize 是期望字节数（用于校验，-1 = 不校验）。
	ExpectedSize int64
	// ExpectedHash 是期望哈希（空 = 不校验）。
	ExpectedHash string
	// Progress 是进度回调（引擎负责 500ms 节流）。
	Progress func(done int64)
}

// Driver 是驱动实例：一个账号一个实例（stateful）。
//
// 所有方法必须：① 尊重 ctx 的 deadline/cancel；② 把底层错误映射为 *model.AppError；
// ③ 不缓存跨调用状态（除 token，见 httpclient.TokenSource）。
type Driver interface {
	// ---- 生命周期 ----
	Meta() Meta
	// Init 绑定账号配置与凭证；实现必须校验凭证可用性（一次轻量请求）。
	Init(ctx context.Context, cfg model.AccountConfig) error
	// Close 释放连接池与后台刷新协程。
	Close() error

	// ---- 能力 ----
	// Capability 返回"经探测校正后"的能力声明。纯内存读，禁止 IO。
	Capability() model.Capability
	// Probe 运行时探测能力。spaceID == "" 表示账号级探测（单空间驱动）。
	// 首次调用后 24h 内不再重复探测（缓存策略见增量设计 §6.5）。
	Probe(ctx context.Context, spaceID string) (model.Capability, error)

	// ---- 多空间 ----
	// Spaces 枚举账号下的并列根。单空间驱动返回 1 个元素（ID="root"）。
	Spaces(ctx context.Context) ([]model.SpaceInfo, error)

	// ---- 账号 ----
	// AuthFlow 启动一个授权会话。返回值交给 HTTP 层轮询。
	AuthFlow(ctx context.Context, req AuthRequest) (AuthSession, error)
	// Quota 返回配额；不支持时返回 model.ErrUnsupported。
	Quota(ctx context.Context, spaceID string) (model.Quota, error)
	// AuthProbe 做一次凭证存活探测（SessionCookie 型驱动实现，RefreshToken 型返回 ErrUnsupported）。
	AuthProbe(ctx context.Context) (*model.AuthProbeResult, error)

	// ---- 元数据 ----
	// List 列目录。分页用 Cursor（各驱动内部编码）。
	List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error)
	// Stat 取单个条目元数据。目录必须返回 IsDir=true。
	Stat(ctx context.Context, p model.CloudPath) (*model.CloudEntry, error)
	// Delta 增量拉取；不支持时返回 model.ErrUnsupported，上层退化为周期扫描。
	Delta(ctx context.Context, cursor model.DeltaCursor, budget model.DeltaBudget) (*model.DeltaResult, error)

	// ---- 写操作 ----
	// Mkdir 建目录。
	Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error)
	// Move 移动/重命名。cap.SupportsMove=false 时允许返回 ErrUnsupported，上层退化为 Copy+Delete。
	Move(ctx context.Context, from, to model.CloudPath) error
	// Copy 复制。
	Copy(ctx context.Context, from, to model.CloudPath) error
	// Delete 删除。
	Delete(ctx context.Context, p model.CloudPath, opts DeleteOptions) error

	// ---- 传输 ----
	// Upload 执行一次"整文件"上传（驱动内部按 sess.Plan 分片）。
	Upload(ctx context.Context, sess UploadSession, r io.ReaderAt) (*model.CloudEntry, error)
	// Download 执行整文件下载到 w。
	Download(ctx context.Context, p model.CloudPath, w io.Writer, opts DownloadOptions) error
	// DownloadRange 区间下载（cap.SupportsRange 为真时实现）。
	DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (int, error)

	// ---- 上传会话（分片）----
	CreateUploadSession(ctx context.Context, p model.CloudPath, size int64, plan model.Plan) (model.UploadSessionData, error)
	ResumeUploadSession(ctx context.Context, d model.UploadSessionData, p model.CloudPath, size int64) (bool, error)
	CompleteUpload(ctx context.Context, d model.UploadSessionData) (*model.CloudEntry, error)
	AbortUpload(ctx context.Context, d model.UploadSessionData) error
}

// PutParter 由支持分片的驱动额外实现（能力断言：cap.SupportsMultipart）。
type PutParter interface {
	PutPart(ctx context.Context, d model.UploadSessionData, partNo int32, offset int64, data []byte) (etag string, err error)
}

// RapidUploader 秒传（FR-67）。
type RapidUploader interface {
	TryRapidUpload(ctx context.Context, p model.CloudPath, size int64, hashes model.HashSet) (bool, *model.CloudEntry, error)
}

// DirectLinker 返回可直链（预览/分享用）。
type DirectLinker interface {
	DirectLink(ctx context.Context, p model.CloudPath, ttl time.Duration) (string, time.Time, error)
}

// ProtocolSwitcher 由「同账号多协议」驱动实现（天翼 189/189pc）。
//
// 上层业务模块**禁止**读协议类型（FR-1H 验收第 2 条），只有驱动宿主与账号页可用。
type ProtocolSwitcher interface {
	CurrentProtocol() model.ProtocolID
	TryUpgradeProtocol(ctx context.Context) (bool, error)
	LockProtocol(lock bool)
}

// DeltaKind 是增量变更类型（openapi Capability.supportedDeltaKinds）。
type DeltaKind string

// 增量变更类型枚举。
const (
	DeltaCreate DeltaKind = "create"
	DeltaModify DeltaKind = "modify"
	DeltaDelete DeltaKind = "delete"
	DeltaRename DeltaKind = "rename"
)

// DefaultTimeout 是单次元数据调用的统一超时（SDD §17.3：30s）。
const DefaultTimeout = 30 * time.Second
