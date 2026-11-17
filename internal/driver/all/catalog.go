// SPDX-License-Identifier: AGPL-3.0-or-later
// catalog.go：驱动目录候选池（§5.2 P1-10 口径漏斗的「候选」层）。
//
// 口径闭合（禁止出现「40+」进工程断言；「40+」只允许出现在用户可见文案）：
//
//	93（alist 上游驱动总数）→ 80（候选 = 93 − 13 剔除项）→ 62（过准入）→
//	15（官方支持）→ 4（MVP P0：mock / webdav / 189 / 189pc）
//
// 本文件承载 76 个候选元数据桩（80 = 4 真实 + 76 候选）：
//   - 全部 MetadataOnly：目录里能看到但点不动（Registry.New 拒绝实例化）；
//   - 不 import 任何第三方驱动包，注册只做内存结构构造（≈8ms / ≤80KB 预算不变）；
//   - ID 与真实驱动（mock/webdav/189/189pc）不重名——重名会被
//     Registry.RegisterDescriptor 拒绝（all 包 init 直接 panic）。
//
// 登记偏差（SDD §5.2）：候选池以**数据表**维护而非 gen-imports 管线——
// vendored alist 只保留了 3 个驱动目录（base/189/189pc），生成管线对
// 76 个不进二进制的驱动毫无收益，还引入维护成本。是否进入真实驱动序列
// 由「过准入」漏斗逐个裁定，进入时改为真实注册（如 T-37 对 189 的处理）。
package all

import (
	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/alistadapter"
	"github.com/cloudsync/drive/internal/model"
)

// catalogEntry 是候选池的一行（注册前先经 Descriptor 组装与强校验）。
type catalogEntry struct {
	ID         string
	Name       string
	Category   driver.Category
	Tier       driver.Tier
	Risk       model.RiskLevel
	Auth       model.AuthKind
	Access     model.AccessKind
	Contract   model.ContractLevel
	Credential model.CredentialKind
	SearchKeys []string
	Homepage   string
}

// catalogRiskWeb 是「网页协议 + 签名参数」类候选的默认风险与契约。
func catalogRiskWeb() (model.RiskLevel, model.AccessKind, model.ContractLevel) {
	return model.RiskMedium, model.AccessCookieWeb, model.ContractCommunityVerified
}

// catalogRiskHigh 是「纯逆向 / 模拟客户端」类候选的风险与契约
// （未公开契约不得标 low：model.Capability.Validate 的 V5 同源）。
func catalogRiskHigh() (model.RiskLevel, model.AccessKind, model.ContractLevel) {
	return model.RiskHigh, model.AccessPrivateClient, model.ContractUndocumented
}

// catalogRiskOfficial 是「官方开放平台」类候选的风险与契约。
func catalogRiskOfficial() (model.RiskLevel, model.AccessKind, model.ContractLevel) {
	return model.RiskLow, model.AccessOfficialAPI, model.ContractPublic
}

// catalogRiskStandard 是「标准协议（WebDAV/S3/FTP/SMB…）」类候选的风险与契约。
func catalogRiskStandard() (model.RiskLevel, model.AccessKind, model.ContractLevel) {
	return model.RiskLow, model.AccessStandardProtocol, model.ContractPublic
}

// catalogPool 是全部 76 个候选（按分类分组，便于审阅；总量 76 由
// TestCatalogPoolCount 钉死，调整本表必须同步更新该断言与口径文档）。
var catalogPool = []catalogEntry{
	// ---- 国内主流（14）----
	web("baidu", "百度网盘", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskHigh,
		model.AuthKindQRCode, model.CredSessionCookie, "百度", "baidu", "网盘",
		"https://pan.baidu.com/"),
	web("quark", "夸克网盘", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskHigh,
		model.AuthKindCookieString, model.CredSessionCookie, "夸克", "quark",
		"https://pan.quark.cn/"),
	web("uc", "UC网盘", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskHigh,
		model.AuthKindCookieString, model.CredSessionCookie, "UC", "uc",
		"https://drive.uc.cn/"),
	official("aliyunpan", "阿里云盘", driver.CategoryDomesticMain, driver.TierOptional,
		model.AuthKindOAuthCode, model.CredRefreshToken, "阿里", "aliyun",
		"https://www.alipan.com/"),
	client("xunlei", "迅雷云盘", driver.CategoryDomesticMain, driver.TierOptional,
		model.AuthKindQRCode, model.CredSessionCookie, "迅雷", "xunlei",
		"https://pan.xunlei.com/"),
	client("yun139", "中国移动云盘", driver.CategoryDomesticMain, driver.TierOptional,
		model.AuthKindCookieString, model.CredSessionCookie, "移动", "139", "和彩云",
		"https://yun.139.com/"),
	client("115pan", "115网盘", driver.CategoryDomesticMain, driver.TierOptional,
		model.AuthKindCookieString, model.CredSessionCookie, "115",
		"https://115.com/"),
	client("weiyun", "腾讯微云", driver.CategoryDomesticMain, driver.TierOptional,
		model.AuthKindCookieString, model.CredSessionCookie, "微云", "腾讯", "weiyun",
		"https://www.weiyun.com/"),
	official("123pan", "123云盘", driver.CategoryDomesticMain, driver.TierOptional,
		model.AuthKindOAuthCode, model.CredRefreshToken, "123", "123pan",
		"https://www.123pan.com/"),
	web("lanzhou", "蓝奏云", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskHigh,
		model.AuthKindCookieString, model.CredSessionCookie, "蓝奏", "lanzou",
		"https://www.lanzou.com/"),
	web("lenovo", "联想云盘", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskWeb,
		model.AuthKindCookieString, model.CredSessionCookie, "联想", "lenovo",
		"https://lefile.cn/"),
	web("ctfile", "城通网盘", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskWeb,
		model.AuthKindCookieString, model.CredSessionCookie, "城通", "ctfile",
		"https://ctfile.com/"),
	web("wps", "WPS云盘", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskHigh,
		model.AuthKindBearerToken, model.CredSessionCookie, "WPS", "金山",
		"https://www.kdocs.cn/"),
	web("wecom", "企业微信云盘", driver.CategoryDomesticMain, driver.TierOptional, catalogRiskHigh,
		model.AuthKindBearerToken, model.CredSessionCookie, "企业微信", "wecom",
		"https://work.weixin.qq.com/"),

	// ---- 国内其他（14）----
	web("baidu_share", "百度网盘分享", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "百度", "分享",
		"https://pan.baidu.com/"),
	web("aliyun_share", "阿里云盘分享", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "阿里", "分享",
		"https://www.alipan.com/"),
	web("123pan_share", "123云盘分享", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "123", "分享",
		"https://www.123pan.com/"),
	web("quark_share", "夸克网盘分享", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "夸克", "分享",
		"https://pan.quark.cn/"),
	web("cowtransfer", "奶牛快传", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "奶牛", "快传",
		"https://cowtransfer.com/"),
	web("lanzouu", "蓝奏优盘", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskHigh,
		model.AuthKindCookieString, model.CredSessionCookie, "蓝奏", "优盘",
		"https://uplanzou.com/"),
	web("ilanzou", "蓝奏云网盘（ilanzou）", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskHigh,
		model.AuthKindCookieString, model.CredSessionCookie, "蓝奏", "ilanzou",
		"https://ilanzou.com/"),
	client("terabox", "Terabox", driver.CategoryDomesticOther, driver.TierExperimental,
		model.AuthKindCookieString, model.CredSessionCookie, "terabox",
		"https://www.terabox.com/"),
	client("pikpak", "PikPak", driver.CategoryDomesticOther, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredSessionCookie, "pikpak",
		"https://mypikpak.com/"),
	web("pikpak_share", "PikPak 分享", driver.CategoryDomesticOther, driver.TierExperimental, catalogRiskHigh,
		model.AuthKindBearerToken, model.CredStaticSecret, "pikpak", "分享",
		"https://mypikpak.com/"),
	client("quark_tv", "夸克网盘 TV 版", driver.CategoryDomesticOther, driver.TierExperimental,
		model.AuthKindQRCode, model.CredSessionCookie, "夸克", "TV",
		"https://pan.quark.cn/"),
	client("uc_tv", "UC网盘 TV 版", driver.CategoryDomesticOther, driver.TierExperimental,
		model.AuthKindQRCode, model.CredSessionCookie, "UC", "TV",
		"https://drive.uc.cn/"),
	client("xunlei_x", "迅雷云盘 X", driver.CategoryDomesticOther, driver.TierExperimental,
		model.AuthKindQRCode, model.CredSessionCookie, "迅雷", "X",
		"https://pan.xunlei.com/"),
	client("baidu_photo", "百度网盘相册", driver.CategoryDomesticOther, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredSessionCookie, "百度", "相册",
		"https://photo.baidu.com/"),

	// ---- 国际（24）----
	official("googledrive", "Google Drive", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "google", "gdrive",
		"https://drive.google.com/"),
	official("googlephoto", "Google Photos", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "google", "photo",
		"https://photos.google.com/"),
	official("onedrive", "OneDrive", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "onedrive", "microsoft",
		"https://onedrive.live.com/"),
	client("onedrive_app", "OneDrive App 协议", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "onedrive", "app",
		"https://onedrive.live.com/"),
	official("sharepoint", "SharePoint", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "sharepoint", "microsoft",
		"https://www.microsoft.com/microsoft-sharepoint"),
	client("onedrive_sharelink", "OneDrive 分享链接", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredStaticSecret, "onedrive", "分享",
		"https://onedrive.live.com/"),
	official("dropbox", "Dropbox", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "dropbox",
		"https://www.dropbox.com/"),
	official("box", "Box", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "box",
		"https://www.box.com/"),
	official("pcloud", "pCloud", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "pcloud",
		"https://www.pcloud.com/"),
	client("mega", "MEGA", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "mega",
		"https://mega.io/"),
	official("yandexdisk", "Yandex.Disk", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "yandex",
		"https://disk.yandex.com/"),
	official("koofr", "Koofr", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredStaticSecret, "koofr",
		"https://koofr.eu/"),
	standard("teracloud", "InfiniCLOUD (TeraCloud)", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "teracloud", "infinicloud",
		"https://infinicloud.com/"),
	web("trainbit", "Trainbit", driver.CategoryInternational, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindCookieString, model.CredSessionCookie, "trainbit",
		"https://trainbit.com/"),
	web("gofile", "Gofile", driver.CategoryInternational, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "gofile",
		"https://gofile.io/"),
	web("pixeldrain", "Pixeldrain", driver.CategoryInternational, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "pixeldrain",
		"https://pixeldrain.com/"),
	client("bunkr", "Bunkr", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindCookieString, model.CredSessionCookie, "bunkr",
		"https://bunkr.is/"),
	client("mediafire", "MediaFire", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindCookieString, model.CredSessionCookie, "mediafire",
		"https://www.mediafire.com/"),
	client("4shared", "4shared", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "4shared",
		"https://www.4shared.com/"),
	client("sendspace", "Sendspace", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindCookieString, model.CredSessionCookie, "sendspace",
		"https://www.sendspace.com/"),
	official("zohoworkdrive", "Zoho WorkDrive", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "zoho", "workdrive",
		"https://www.zoho.com/workdrive/"),
	client("ferry", "Ferry", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredSessionCookie, "ferry",
		"https://ferry.cc/"),
	web("mediatrack", "Mediatrack", driver.CategoryInternational, driver.TierExperimental, catalogRiskWeb,
		model.AuthKindBearerToken, model.CredStaticSecret, "mediatrack",
		"https://mediatrack.com/"),
	client("ipfs", "IPFS", driver.CategoryInternational, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "ipfs",
		"https://ipfs.tech/"),

	// ---- 自建 / 标准协议（14）----
	standard("sftp", "SFTP", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "sftp", "ssh",
		""),
	standard("ftp", "FTP", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "ftp",
		""),
	standard("s3", "S3 兼容对象存储", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "s3", "minio", "对象存储",
		""),
	standard("smb", "SMB", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "smb", "samba",
		""),
	standard("nfs", "NFS", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "nfs",
		""),
	standard("hdfs", "HDFS", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "hdfs",
		""),
	standard("minio", "MinIO", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "minio",
		"https://min.io/"),
	standard("jianguoyun", "坚果云 WebDAV", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "坚果云", "jianguoyun",
		"https://www.jianguoyun.com/"),
	standard("seafile", "Seafile", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBearerToken, model.CredStaticSecret, "seafile",
		"https://www.seafile.com/"),
	standard("nextcloud", "Nextcloud", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "nextcloud",
		"https://nextcloud.com/"),
	standard("owncloud", "ownCloud", driver.CategorySelfHosted, driver.TierOptional,
		model.AuthKindBasicAuth, model.CredStaticSecret, "owncloud",
		"https://owncloud.com/"),
	standard("alias", "Alias 聚合", driver.CategorySelfHosted, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "alias", "聚合",
		""),
	standard("crypt", "Crypt 加密", driver.CategorySelfHosted, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "crypt", "加密",
		""),
	standard("url_request", "URL 请求", driver.CategorySelfHosted, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredStaticSecret, "url", "请求",
		""),

	// ---- 实验性（10）----
	client("bilibili", "哔哩哔哩收藏", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindCookieString, model.CredSessionCookie, "bilibili", "b站",
		"https://www.bilibili.com/"),
	client("febbox", "FebBox", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredSessionCookie, "febbox",
		"https://www.febbox.com/"),
	client("fbshare", "FebBox 分享", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredStaticSecret, "febbox", "分享",
		"https://www.febbox.com/"),
	official("quark_open", "夸克开放平台", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "夸克", "开放平台",
		"https://open.quark.cn/"),
	client("lark", "飞书云文档", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "飞书", "lark",
		"https://www.larksuite.com/"),
	client("dingtalk", "钉钉云盘", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindOAuthCode, model.CredRefreshToken, "钉钉", "dingtalk",
		"https://www.dingtalk.com/"),
	client("huggingface", "Hugging Face 仓库", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredStaticSecret, "huggingface",
		"https://huggingface.co/"),
	standard("alist_v2", "AList v2 兼容", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindBearerToken, model.CredStaticSecret, "alist", "v2",
		""),
	standard("virtual", "Virtual 虚拟挂载", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "virtual", "虚拟",
		""),
	standard("url_tree", "URL 树", driver.CategoryExperimental, driver.TierExperimental,
		model.AuthKindBasicAuth, model.CredStaticSecret, "url", "树",
		""),
}

// catalogContract 钉住候选池各分类的数量（TestCatalogPoolCount 断言同源）。
const catalogCount = 76

// web / client / official / standard 是表项的四个构造 shorthand，
// 让每行的接入方式一眼可辨（风险等级不许从 ID 推断，必须显式给）。
func web(id, name string, cat driver.Category, tier driver.Tier,
	rwa func() (model.RiskLevel, model.AccessKind, model.ContractLevel),
	auth model.AuthKind, cred model.CredentialKind, searchKeys ...string) catalogEntry {
	risk, access, contract := rwa()
	return catalogEntry{ID: id, Name: name, Category: cat, Tier: tier,
		Risk: risk, Auth: auth, Access: access, Contract: contract,
		Credential: cred, SearchKeys: searchKeys, Homepage: ""}
}

func client(id, name string, cat driver.Category, tier driver.Tier,
	auth model.AuthKind, cred model.CredentialKind, searchKeys ...string) catalogEntry {
	risk, access, contract := catalogRiskHigh()
	return catalogEntry{ID: id, Name: name, Category: cat, Tier: tier,
		Risk: risk, Auth: auth, Access: access, Contract: contract,
		Credential: cred, SearchKeys: searchKeys, Homepage: ""}
}

func official(id, name string, cat driver.Category, tier driver.Tier,
	auth model.AuthKind, cred model.CredentialKind, searchKeys ...string) catalogEntry {
	risk, access, contract := catalogRiskOfficial()
	return catalogEntry{ID: id, Name: name, Category: cat, Tier: tier,
		Risk: risk, Auth: auth, Access: access, Contract: contract,
		Credential: cred, SearchKeys: searchKeys, Homepage: ""}
}

func standard(id, name string, cat driver.Category, tier driver.Tier,
	auth model.AuthKind, cred model.CredentialKind, searchKeys ...string) catalogEntry {
	risk, access, contract := catalogRiskStandard()
	return catalogEntry{ID: id, Name: name, Category: cat, Tier: tier,
		Risk: risk, Auth: auth, Access: access, Contract: contract,
		Credential: cred, SearchKeys: searchKeys, Homepage: ""}
}

// membershipTiered 是「会员分级限速且可探测」的候选子集（现实约束：
// 这些盘的非会员下载速率显著低于会员；探测位开放意味着 UI 徽标可以
// 给出 tiered/none 结论而不是 unknown）。其余候选 MembershipProbeable=false，
// ThrottleVerdict 短路返回 unknown（model 侧硬约束，禁止从速率反推会员）。
var membershipTiered = map[string]bool{
	"baidu": true, "quark": true, "xunlei": true, "115pan": true, "yun139": true,
}

// expectedSpeedBpsCandidate 是会员分级候选的保守预期速率声明
// （非会员基线量级；实测值由 Probe 校正，此处只为 UI 排序提供量级）。
const expectedSpeedBpsCandidate = int64(4 << 20) // 4 MB/s 量级

// CatalogCount 返回候选池规模（§5.2 口径漏斗的「候选」层数量）。
func CatalogCount() int { return catalogCount }

// catalogDescriptor 把候选池行组装成元数据桩 Descriptor。
//
// Caps 用 alistadapter.DefaultCapability 作保守模板（网页协议类的保守声明：
// 流式整传 / 无哈希 / 无配额 / 探测校正），再按接入方式覆盖协议契约三件套。
func catalogDescriptor(e catalogEntry) driver.Descriptor {
	meta := driver.Meta{
		ID:         e.ID,
		Name:       e.Name,
		Version:    "0.0.0-candidate", // 候选池未接入，版本语义为"未定"
		AuthKinds:  []model.AuthKind{e.Auth},
		SearchKeys: e.SearchKeys,
		Homepage:   e.Homepage,
		Tier:       e.Tier,
		Category:   e.Category,
		RiskLevel:  e.Risk,
		Credential: model.CredentialPolicy{
			Kind:          e.Credential,
			RequiresProbe: e.Credential == model.CredSessionCookie,
		},
		Provenance: driver.Provenance{
			Origin:         driver.OriginThirdParty,
			License:        driver.LicenseAGPL3,
			UpstreamURL:    alistadapter.AlistedUpstreamURL,
			UpstreamCommit: alistadapter.AlistedUpstreamTag,
			Derived:        true,
			Host:           driver.HostCommunity,
			SourceOffer:    alistadapter.AlistedSourceOfferURL,
		},
	}
	caps := alistadapter.DefaultCapability(meta)
	caps.DriveID = e.ID
	caps.AccessMode = e.Access
	caps.ProtocolContract = e.Contract
	caps.RiskLevel = e.Risk
	if membershipTiered[e.ID] {
		caps.SpeedTieredByMembership = true
		caps.MembershipProbeable = true
		caps.ExpectedSpeedBps = expectedSpeedBpsCandidate
	}
	return driver.Descriptor{
		Meta:         meta,
		Caps:         caps.Normalize(),
		MetadataOnly: true,
	}
}

// RegisterCatalog 把候选池注册进注册表（all 包 init 调用；独立函数以便
// 单测使用独立注册表）。
//
// 幂等保护：重复调用时跳过已存在的 ID（候选池在 all.init 注册，测试又可能
// 用 NewRegistry 全量注册，这里按注册表是否已有该 ID 判定，重名冲突仍报错）。
func RegisterCatalog(r *driver.Registry) error {
	for _, e := range catalogPool {
		if r.Has(e.ID) {
			continue
		}
		if err := r.RegisterDescriptor(catalogDescriptor(e)); err != nil {
			return err
		}
	}
	return nil
}
