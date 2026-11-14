package model

import "time"

// LowerASCII 只对 ASCII 字母做小写化（SDD §6.3）。
//
// 为什么不用 strings.ToLower：它会对非 ASCII 字符做 Unicode 折叠（如 'K' 开尔文符号 → 'k'），
// 使"云端两个不同文件名"在索引里变成同一 key，违反 nodes(parent_id, name_lower) 的唯一性语义。
func LowerASCII(s string) string {
	buf := []byte(s)
	changed := false
	for i := 0; i < len(buf); i++ {
		if buf[i] >= 'A' && buf[i] <= 'Z' {
			buf[i] += 'a' - 'A'
			changed = true
		}
	}
	if !changed {
		return s
	}
	return string(buf)
}

// NaturalKey 计算自然排序键（SDD §7.3：写入时算，查询期只 ORDER BY）。
//
// 规则：数字串用 0x02 前缀 + 定长十进制编码，保证 "img2" < "img10"；
// 其余字符原样保留。真正的排序由 SQLite 的 BINARY 排序完成（已够用且索引友好）。
//
// 为什么不用 collate.Numeric：它会引入 x/text 依赖，且项目当前只需
// "数字按数值序"这一条语义；自写实现可单测、零依赖、且不同 Go 版本结果稳定。
func NaturalKey(s string) string {
	if s == "" {
		return ""
	}
	var b = make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); {
		ch := s[i]
		if ch >= '0' && ch <= '9' {
			j := i
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			digits := s[i:j]
			// 去掉前导零（保留最后一位，避免 "0" 变成空串）。
			trimmed := digits
			for len(trimmed) > 1 && trimmed[0] == '0' {
				trimmed = trimmed[1:]
			}
			// 0x02 前缀 + 3 位十进制长度 + 数字，长度前缀保证短的在前、长的在后。
			b = append(b, 0x02)
			n := len(trimmed)
			if n > 999 {
				// 超长数字串退化为原文，避免定长编码溢出（实际文件名不会出现）。
				b = append(b, digits...)
				i = j
				continue
			}
			b = append(b, byte('0'+n/100), byte('0'+(n/10)%10), byte('0'+n%10))
			b = append(b, trimmed...)
			i = j
			continue
		}
		b = append(b, ch)
		i++
	}
	return string(b)
}

// AuthKind 是驱动支持的授权方式（openapi 与 SDD §5.1）。
type AuthKind string

// 授权方式枚举。
const (
	// AuthKindQRCode 扫码授权。
	AuthKindQRCode AuthKind = "QRCode"
	// AuthKindOAuthCode OAuth 授权码回调。
	AuthKindOAuthCode AuthKind = "OAuthCode"
	// AuthKindBasicAuth 用户名密码。
	AuthKindBasicAuth AuthKind = "BasicAuth"
	// AuthKindBearerToken 直接粘贴 token。
	AuthKindBearerToken AuthKind = "BearerToken"
	// AuthKindCookieString 粘贴 Cookie 串。
	AuthKindCookieString AuthKind = "CookieString"
)

// AuthStatus 是授权会话的状态（openapi AuthSession.status）。
type AuthStatus string

// 授权会话状态枚举。
const (
	// AuthPending 等待用户操作。
	AuthPending AuthStatus = "pending"
	// AuthScanned 已扫码未确认。
	AuthScanned AuthStatus = "scanned"
	// AuthAuthorized 已授权。
	AuthAuthorized AuthStatus = "authorized"
	// AuthDenied 用户拒绝。
	AuthDenied AuthStatus = "denied"
	// AuthExpired 会话过期。
	AuthExpired AuthStatus = "expired"
	// AuthFailed 失败。
	AuthFailed AuthStatus = "failed"
)

// AccountStatus 是账号状态八态（openapi Account.status / SRS §3.1，三处同源）。
type AccountStatus string

// 账号状态八态。
//
// 注意第四项是 `need_reauth`（不是 reauth_required）——与 openapi 逐字一致，
// 1.2.0 的命名差异已在评审 P2-04 收敛。
const (
	// AccountNormal 正常。
	AccountNormal AccountStatus = "normal"
	// AccountRestricted 受限（429 且有 Retry-After，退避后可恢复）。
	AccountRestricted AccountStatus = "restricted"
	// AccountNeedReauth 需要重新授权（401 / invalid_grant）。
	AccountNeedReauth AccountStatus = "need_reauth"
	// AccountDisabled 用户主动停用。
	AccountDisabled AccountStatus = "disabled"
	// AccountNetworkError 网络错误（云盘侧不可达）。
	AccountNetworkError AccountStatus = "network_error"
	// AccountCaptchaRequired 需要人工验证（验证码/滑块）。
	AccountCaptchaRequired AccountStatus = "captcha_required"
	// AccountTempBlocked 短时封禁。
	AccountTempBlocked AccountStatus = "temp_blocked"
	// AccountProtocolChanged 云端协议变更，驱动需更新。
	AccountProtocolChanged AccountStatus = "protocol_changed"
)

// AllAccountStatuses 返回全部 8 个账号状态（单测与前端枚举校验使用）。
func AllAccountStatuses() []AccountStatus {
	return []AccountStatus{
		AccountNormal, AccountRestricted, AccountNeedReauth, AccountDisabled,
		AccountNetworkError, AccountCaptchaRequired, AccountTempBlocked, AccountProtocolChanged,
	}
}

// IsValid 判断是否为合法账号状态。
func (s AccountStatus) IsValid() bool {
	for _, v := range AllAccountStatuses() {
		if v == s {
			return true
		}
	}
	return false
}

// BlocksSync 判断该状态下同步是否必须停止（协议变更 / 停用）。
func (s AccountStatus) BlocksSync() bool {
	return s == AccountDisabled || s == AccountProtocolChanged
}

// CredentialKind 是"账号实例"的凭据类型（openapi Account.credKind）。
type CredentialKind string

// 凭据类型枚举。
const (
	// CredRefreshToken 有 refresh 语义（阿里/百度/OneDrive）。
	CredRefreshToken CredentialKind = "refresh_token"
	// CredStaticSecret 长期静态凭据（WebDAV/S3/SFTP）。
	CredStaticSecret CredentialKind = "static_secret"
	// CredSessionCookie 无 refresh 语义，走主动探测 + 重新授权（天翼/微云）。
	CredSessionCookie CredentialKind = "session_cookie"
)

// CredentialPolicy 声明"这类驱动的凭据怎么续期"（SDD §5.1，评审 P2-15）。
type CredentialPolicy struct {
	// Kind 是该驱动最常用的凭据类型（仅默认值，账号可覆盖）。
	Kind CredentialKind `json:"kind"`
	// RefreshLeadSec 是提前多少秒刷新；0 = 用默认 300s；百度须显式声明 86400。
	RefreshLeadSec int64 `json:"refreshLeadSec"`
	// RequiresProbe 为 true 表示无 refresh 语义，靠主动探测判存活。
	RequiresProbe bool `json:"requiresProbe"`
}

// DefaultCredentialRefreshLead 是未声明时的默认提前刷新时长。
const DefaultCredentialRefreshLead = 300 * time.Second

// Lead 返回实际使用的提前刷新时长。
func (p CredentialPolicy) Lead() time.Duration {
	if p.RefreshLeadSec <= 0 {
		return DefaultCredentialRefreshLead
	}
	return time.Duration(p.RefreshLeadSec) * time.Second
}

// ProxyMode 是三态代理模式（openapi Account.proxyMode）。
type ProxyMode string

// 代理模式枚举。
const (
	// ProxySystem 使用系统代理（默认）。
	ProxySystem ProxyMode = "system"
	// ProxyCustom 使用自定义代理（http/https/socks5）。
	ProxyCustom ProxyMode = "custom"
	// ProxyDirect 强制直连（绕过系统代理）。
	ProxyDirect ProxyMode = "direct"
)

// IsValid 判断代理模式是否合法。
func (m ProxyMode) IsValid() bool {
	return m == ProxySystem || m == ProxyCustom || m == ProxyDirect
}

// Account 是 accounts 表的行结构 + API 视图。
//
// 凭证本体**不在此结构**：它们在 secrets.dat（DPAPI 加密），这里只有 secret_ref。
type Account struct {
	ID              string        `json:"id"`
	DriveID         string        `json:"driveId"`
	Alias           string        `json:"alias"`
	AliasLower      string        `json:"-"`
	Nickname        string        `json:"nickname"`
	AvatarURL       string        `json:"avatarUrl"`
	Status          AccountStatus `json:"status"`
	StatusDetail    string        `json:"statusDetail"`
	SecretRef       string        `json:"-"`
	TokenExpiresAt  int64         `json:"tokenExpiresAt"`
	CapsOverride    *Capability   `json:"caps,omitempty"`
	CapsProbedAt    int64         `json:"lastProbeAt"`
	CertFingerprint string        `json:"-"`
	ProxyMode       ProxyMode     `json:"-"`
	ProxyURL        string        `json:"-"`
	QuotaTotal      int64         `json:"-"`
	QuotaUsed       int64         `json:"-"`
	QuotaFetchedAt  int64         `json:"-"`
	Concurrency     int           `json:"-"`
	Readonly        bool          `json:"readonly"`
	SortOrder       int           `json:"-"`
	CreatedAt       int64         `json:"createdAt"`
	UpdatedAt       int64         `json:"updatedAt"`
}

// Quota 是配额快照（openapi Quota）。未知配额用 -1 表示。
type Quota struct {
	Total     int64 `json:"total"`
	Used      int64 `json:"used"`
	Free      int64 `json:"free"`
	FetchedAt int64 `json:"fetchedAt"`
}

// UnknownQuota 返回"全未知"的配额快照。
func UnknownQuota() Quota {
	return Quota{Total: -1, Used: -1, Free: -1}
}

// AccountConfig 是驱动实例的初始化配置（由 store + config 装配后传入）。
//
// 放在 model 而不是 driver：它同时被 store（读库）与 driver（消费）引用，
// 放 driver 会让 store 反向依赖 driver，违反分层。
type AccountConfig struct {
	AccountID string `json:"accountId"`
	DriveID   string `json:"driveId"`
	Alias     string `json:"alias"`
	// Settings 是驱动的非敏感配置（WebDAV 的 url/user/root 等）。
	Settings map[string]string `json:"settings,omitempty"`
	// Credentials 是从 secrets.dat 解出的凭证（只在内存中流转，禁止落库/落日志）。
	Credentials map[string]string `json:"-"`
	ProxyMode   ProxyMode         `json:"proxyMode"`
	ProxyURL    string            `json:"proxyUrl,omitempty"`
	// CertFingerprint 是用户已信任的 WebDAV 自签名证书指纹。
	CertFingerprint string `json:"certFingerprint,omitempty"`
	// CapsOverride 是上次探测结果的快照（nil = 用驱动的默认能力）。
	CapsOverride *Capability `json:"capsOverride,omitempty"`
	// Spaces 是账号下已知的空间声明（来自 account_spaces 表）。
	Spaces []SpaceSpec `json:"spaces,omitempty"`
	// Readonly 表示账号级只读（防误删）。
	Readonly bool `json:"readonly"`
}
