// SPDX-License-Identifier: AGPL-3.0-or-later
// drivers.go：T-40 驱动目录 / 能力矩阵 / 合规来源 / 账号空间视图（service 层）。
//
// 设计要点：
//   - 注册表是唯一事实源：目录与矩阵数据全部由 Registry 派生，UI 不硬编码驱动清单；
//   - restrictedBadge / throttleVerdict 由服务端**预计算**进响应：UI 只做渲染，
//     杜绝「UI 侧再造一份判定逻辑」的双实现（验收④）；限速三态必须且只能经
//     model.Capability.ThrottleVerdict 判定，isMember=false（目录页无账号上下文）；
//   - 目录页无账号上下文 → isMember 恒 false，探测位（MembershipProbeable=false）
//     的驱动恒「未知」，连 ExpectedSpeedBps 都不读（model 侧硬约束）。
package service

import (
	"context"
	"sort"
	"strings"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// 目录分页默认值（首屏 ≤50 条：DOM 节点数 = 页大小，可确定性断言）。
const (
	// CatalogDefaultLimit 是目录首屏默认页大小。
	CatalogDefaultLimit = 50
	// CatalogMaxLimit 是单页上限（防一次拉全量击穿首屏预算）。
	CatalogMaxLimit = 200
)

// CatalogDriver 是驱动目录的一行视图（GET /drivers 响应体元素）。
type CatalogDriver struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Version    string           `json:"version"`
	Tier       driver.Tier      `json:"tier"`
	Category   driver.Category  `json:"category"`
	AuthKinds  []model.AuthKind `json:"authKinds"`
	SearchKeys []string         `json:"searchKeys,omitempty"`
	Homepage   string           `json:"homepage,omitempty"`
	RiskLevel  string           `json:"riskLevel"`
	AccessMode string           `json:"accessMode"`
	Contract   string           `json:"protocolContract"`
	License    string           `json:"license"`
	Origin     string           `json:"origin"`
	MultiSpace bool             `json:"multiSpace"`
	// Available=false 表示仅元数据桩（目录里能看到但点不动）。
	Available bool `json:"available"`
	// UnavailableReason 是不可用原因（not_in_this_build = 未进本构建）。
	UnavailableReason string `json:"unavailableReason,omitempty"`
	// InstallHint 是启用指引（候选池驱动非空）。
	InstallHint string `json:"installHint,omitempty"`
	// RestrictedBadge 是「受限接入」角标（服务端预计算：RiskLevel=high → true）。
	RestrictedBadge bool `json:"restrictedBadge"`
	// ThrottleVerdict 是限速徽标三态（服务端预计算，经
	// model.Capability.ThrottleVerdict(false) 唯一判定，UI 直接渲染）。
	ThrottleVerdict model.ThrottleVerdict `json:"throttleVerdict"`
	// Caps 是完整能力声明（能力矩阵对比的数据源）。
	Caps model.Capability `json:"caps"`
}

// CatalogPage 是驱动目录的分页响应。
type CatalogPage struct {
	Drivers []CatalogDriver `json:"drivers"`
	Total   int             `json:"total"`
	Offset  int             `json:"offset"`
	Limit   int             `json:"limit"`
	HasMore bool            `json:"hasMore"`
}

// Registry 返回驱动注册表（能力矩阵直出用；service 不复制注册表数据）。
func (s *Service) Registry() *driver.Registry { return s.reg }

// catalogInstallHint 是候选池驱动统一的使用指引文案。
const catalogInstallHint = "候选驱动尚未接入本构建；启用需通过准入漏斗（§5.2）并随版本发布"

// DriverCatalog 返回驱动目录（过滤 + 分页）。
//
// 过滤：q 命中 ID / 展示名 / SearchKeys（ASCII 不区分大小写子串）；
// category 非空时必须为合法分类。排序沿用 Registry.Matrix 的 tier → id 稳定序。
func (s *Service) DriverCatalog(ctx context.Context, q, category string, offset, limit int) (*CatalogPage, error) {
	if category != "" && !driver.Category(category).IsValid() {
		return nil, model.E(model.CodeParamInvalid, "非法分类: %s", category)
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = CatalogDefaultLimit
	}
	if limit > CatalogMaxLimit {
		limit = CatalogMaxLimit
	}
	all := s.catalogDrivers(ctx)
	needle := ""
	if q != "" {
		needle = strings.ToLower(model.LowerASCII(q))
	}
	filtered := make([]CatalogDriver, 0, len(all))
	for i := range all {
		d := &all[i]
		if category != "" && string(d.Category) != category {
			continue
		}
		if needle != "" && !catalogHit(d, needle) {
			continue
		}
		filtered = append(filtered, *d)
	}
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return &CatalogPage{
		Drivers: filtered[offset:end],
		Total:   total,
		Offset:  offset,
		Limit:   limit,
		HasMore: end < total,
	}, nil
}

// catalogHit 判断目录行是否命中检索词（ID / 展示名 / SearchKeys 任一子串）。
func catalogHit(d *CatalogDriver, needle string) bool {
	if strings.Contains(model.LowerASCII(d.ID), needle) ||
		strings.Contains(model.LowerASCII(d.Name), needle) {
		return true
	}
	for _, k := range d.SearchKeys {
		if strings.Contains(model.LowerASCII(k), needle) {
			return true
		}
	}
	return false
}

// catalogDrivers 由注册表派生目录视图（预计算角标与限速三态）。
func (s *Service) catalogDrivers(ctx context.Context) []CatalogDriver {
	rows := s.reg.Matrix()
	out := make([]CatalogDriver, 0, len(rows))
	for _, row := range rows {
		available := !row.MetadataOnly
		authKinds := []model.AuthKind(nil)
		homepage := ""
		searchKeys := []string(nil)
		if d, ok := s.reg.Get(row.ID); ok {
			authKinds = d.Meta.AuthKinds
			homepage = d.Meta.Homepage
			searchKeys = d.Meta.SearchKeys
		}
		v := CatalogDriver{
			ID:         row.ID,
			Name:       row.Name,
			Version:    row.Version,
			Tier:       row.Tier,
			Category:   row.Category,
			AuthKinds:  authKinds,
			SearchKeys: searchKeys,
			Homepage:   homepage,
			RiskLevel:  row.RiskLevel,
			AccessMode: row.AccessMode,
			Contract:   row.Contract,
			License:    row.License,
			Origin:     row.Origin,
			MultiSpace: row.MultiSpace,
			Available:  available,
			// 受限接入角标：RiskLevel=high → 100% 展示（验收③的唯一判定源）。
			RestrictedBadge: row.RiskLevel == model.RiskHigh.String(),
			// 限速三态：唯一事实源 model.ThrottleVerdict；目录页无账号
			// 上下文，isMember 恒 false（探测位驱动短路返回 unknown）。
			ThrottleVerdict: row.Caps.ThrottleVerdict(false),
			Caps:            row.Caps,
		}
		if !available {
			v.UnavailableReason = "not_in_this_build"
			v.InstallHint = catalogInstallHint
		}
		out = append(out, v)
	}
	return out
}

// metaSearchKeys / metaHomepage / capsAuthKinds 已并入 catalogDrivers
// （s.reg 直接回读 Meta，不再走独立 helper）。

// ---- 合规来源（关于页三处源码入口的唯一数据端点） ----

// ComplianceSource 是 GET /compliance/source 的一行：注册表 Provenance 与
// driver_sources 表的双读合并（表行为准，注册表补目录可见性）。
type ComplianceSource struct {
	DriveID        string `json:"driveId"`
	Name           string `json:"name"`
	Origin         string `json:"origin"`
	License        string `json:"license"`
	Derived        bool   `json:"derived"`
	Tier           string `json:"tier"`
	Host           string `json:"host"`
	UpstreamURL    string `json:"upstreamUrl,omitempty"`
	UpstreamCommit string `json:"upstreamCommit,omitempty"`
	// SourceOffer 是 AGPL 源码获取地址（关于页源码入口的链接目标）。
	SourceOffer     string `json:"sourceOffer,omitempty"`
	SourceSHA256    string `json:"sourceSha256,omitempty"`
	CleanroomRecord string `json:"cleanroomRecord,omitempty"`
	AdmissionReport string `json:"admissionReport,omitempty"`
	AdmissionPassed bool   `json:"admissionPassed"`
	// Installed = 注册表内可见（真实驱动或元数据桩）。
	Installed    bool `json:"installed"`
	MetadataOnly bool `json:"metadataOnly"`
}

// ComplianceSourceView 是 GET /compliance/source 的响应体。
type ComplianceSourceView struct {
	Sources []ComplianceSource `json:"sources"`
	Count   int                `json:"count"`
}

// ComplianceSources 合并注册表 Matrix（Provenance）与 store DriverSource 行。
//
// 合并规则：以驱动 ID 为键，表行存在则覆盖来源字段（表是 CI 写入的运行时
// 事实），注册表行补 Name/Tier/Host/MetadataOnly；仅在注册表的驱动始终输出
// （元数据桩也必须给源码入口——AGPL 义务不因"未接入"而豁免）。
func (s *Service) ComplianceSources(ctx context.Context) (*ComplianceSourceView, error) {
	view := &ComplianceSourceView{Sources: []ComplianceSource{}}

	byID := map[string]*model.DriverSource{}
	rows, err := s.opt.Store.DriverSources().List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		byID[rows[i].DriveID] = &rows[i]
	}

	for _, row := range s.reg.Matrix() {
		out := ComplianceSource{
			DriveID:      row.ID,
			Name:         row.Name,
			Origin:       row.Origin,
			License:      row.License,
			Derived:      row.Origin == string(model.DriverOriginThirdParty),
			Tier:         string(row.Tier),
			Installed:    true,
			MetadataOnly: row.MetadataOnly,
		}
		if d, ok := s.reg.Get(row.ID); ok {
			out.Host = string(d.Meta.Provenance.Host)
			out.UpstreamURL = d.Meta.Provenance.UpstreamURL
			out.UpstreamCommit = d.Meta.Provenance.UpstreamCommit
			out.SourceOffer = d.Meta.Provenance.SourceOffer
		}
		if src, ok := byID[row.ID]; ok {
			out.Origin = string(src.Origin)
			out.License = src.License
			out.Derived = src.Derived
			out.Tier = src.Tier
			out.Host = src.Host
			out.UpstreamURL = src.UpstreamURL
			out.UpstreamCommit = src.UpstreamCommit
			out.SourceOffer = src.SourceOffer
			out.SourceSHA256 = src.SourceSHA256
			out.CleanroomRecord = src.CleanroomRecord
			out.AdmissionReport = src.AdmissionReport
			out.AdmissionPassed = src.AdmissionPassed
		}
		// 兜底：注册表/表都未给 SourceOffer 时给本仓地址（AGPL 第 13 条的
		// 最低义务：本仓即完整对应源码）。
		if out.SourceOffer == "" {
			out.SourceOffer = "https://github.com/cloudsync/drive"
		}
		view.Sources = append(view.Sources, out)
	}

	// 表里存在但注册表不可见的行（如已卸载驱动的来源记录）也输出
	// （Installed=false），保证来源台账完整。
	for id, src := range byID {
		if s.reg.Has(id) {
			continue
		}
		view.Sources = append(view.Sources, ComplianceSource{
			DriveID:         src.DriveID,
			Origin:          string(src.Origin),
			License:         src.License,
			Derived:         src.Derived,
			Tier:            src.Tier,
			Host:            src.Host,
			UpstreamURL:     src.UpstreamURL,
			UpstreamCommit:  src.UpstreamCommit,
			SourceOffer:     src.SourceOffer,
			SourceSHA256:    src.SourceSHA256,
			CleanroomRecord: src.CleanroomRecord,
			AdmissionReport: src.AdmissionReport,
			AdmissionPassed: src.AdmissionPassed,
		})
	}
	sort.SliceStable(view.Sources, func(i, j int) bool {
		return view.Sources[i].DriveID < view.Sources[j].DriveID
	})
	view.Count = len(view.Sources)
	return view, nil
}

// ---- 账号空间视图（多空间账号页，UAT-22 UI 面） ----

// AccountSpaceView 是 GET /accounts/{id}/spaces 的一行。
type AccountSpaceView struct {
	model.AccountSpace
	// MountMode 是强制点③的 mount 只读判定（readonly → "ro"）。
	MountMode string `json:"mountMode"`
	// UploadAllowed 指示该空间允许的上传方向（bidir/up_only 可用）。
	UploadAllowed bool `json:"uploadAllowed"`
}

// AccountSpacesView 是 GET /accounts/{id}/spaces 的响应体。
type AccountSpacesView struct {
	AccountID string             `json:"accountId"`
	Spaces    []AccountSpaceView `json:"spaces"`
	// Source 标注数据来源（store = 缓存命中；driver = 实时探测回填）。
	Source string `json:"source"`
}

// AccountSpaces 返回账号下的并列根列表（store 优先，driver.Spaces() 回填）。
//
// store 命中：直接返回缓存行（Spaces 持久化的唯一读路径）；
// store 未命中：实时探测驱动 Spaces()，结果尽力回填 store（探测量预算
// 之外的网络失败不影响响应，降级为空列表由上层展示"无法获取"）。
func (s *Service) AccountSpaces(ctx context.Context, accountID string) (*AccountSpacesView, error) {
	if _, err := s.opt.Store.Accounts().Get(ctx, accountID); err != nil {
		return nil, err
	}
	// store 读取失败按"无缓存"处理（读路径不因存储抖动报错）。
	rows, err := s.opt.Store.Spaces().List(ctx, accountID)
	if err != nil || len(rows) == 0 {
		rows = nil
	}
	if len(rows) > 0 {
		return spacesView(accountID, rows, "store"), nil
	}
	d, derr := s.Driver(ctx, accountID)
	if derr != nil {
		return nil, derr
	}
	infos, serr := d.Spaces(ctx)
	if serr != nil {
		return nil, serr
	}
	now := nowMillis()
	upserted := make([]model.AccountSpace, 0, len(infos))
	for _, in := range infos {
		state := in.State
		if state == "" {
			state = model.SpaceStateOK
			if in.Readonly {
				state = model.SpaceStateReadonly
			}
		}
		row := model.AccountSpace{
			AccountID:   accountID,
			SpaceID:     in.ID,
			Kind:        in.Kind,
			DisplayName: in.DisplayName,
			PathSegment: in.PathSegment,
			Readonly:    in.Readonly,
			Hidden:      in.Hidden,
			QuotaScoped: in.QuotaScoped,
			RateScoped:  in.RateScoped,
			QuotaTotal:  in.Quota.Total,
			QuotaUsed:   in.Quota.Used,
			State:       state,
			StateDetail: in.StateDetail,
			LastSeenAt:  now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		// 尽力回填（Spaces 持久化接线点）：失败只影响下次缓存命中。
		if uerr := s.opt.Store.Spaces().Upsert(ctx, &row); uerr != nil {
			// 回填失败仍返回实时数据（source 标 driver）。
		}
		upserted = append(upserted, row)
	}
	return spacesView(accountID, upserted, "driver"), nil
}

// spacesView 组装空间视图（含 mount 只读判定）。
func spacesView(accountID string, rows []model.AccountSpace, source string) *AccountSpacesView {
	out := &AccountSpacesView{AccountID: accountID, Spaces: make([]AccountSpaceView, 0, len(rows)), Source: source}
	for _, row := range rows {
		out.Spaces = append(out.Spaces, AccountSpaceView{
			AccountSpace:  row,
			MountMode:     mountModeOf(row.Readonly),
			UploadAllowed: !row.Readonly,
		})
	}
	return out
}

// mountModeOf 是强制点③的唯一判定（readonly → "ro"，否则 "rw"）。
func mountModeOf(readonly bool) string {
	if readonly {
		return "ro"
	}
	return "rw"
}

// MountModeForSpace 返回空间挂载模式（强制点③：mount ro）。
//
// 判定顺序：store 行 → driver.Spaces() 实时 → 空间未知时报错。
func (s *Service) MountModeForSpace(ctx context.Context, accountID, spaceID string) (string, error) {
	row, err := s.spaceRow(ctx, accountID, spaceID)
	if err != nil {
		return "", err
	}
	return mountModeOf(row.Readonly), nil
}

// ValidateDirectionForSpace 校验同步方向与空间只读态的相容性
// （强制点④：只读空间拒绝 bidir / up_only，down_only 放行）。
//
// 返回 PARAM_FAMILY_RO（openapi 既有错误码；家庭云是只读空间的代表性
// 场景，语义上覆盖一切 readonly 空间）。
func (s *Service) ValidateDirectionForSpace(ctx context.Context, accountID, spaceID string, dir model.Direction) error {
	if !dir.IsValid() {
		return model.E(model.CodeParamInvalid, "非法同步方向: %s", dir)
	}
	row, err := s.spaceRow(ctx, accountID, spaceID)
	if err != nil {
		return err
	}
	if row.Readonly && dir.AllowsUpload() {
		return model.E(model.CodeParamFamilyRO,
			"空间 %s（%s）为只读空间，禁止双向/仅上传方向: %s",
			row.SpaceID, row.DisplayName, dir)
	}
	return nil
}

// ValidateDirectionForCloudPath 从云端路径解析空间后做方向校验
// （同步盘绑定的入口：cloudPath 首段为空间 PathSegment；单空间驱动
// 或首段未命中时落到第一个可用空间——单空间驱动的 root 恒可写）。
func (s *Service) ValidateDirectionForCloudPath(ctx context.Context, accountID, cloudRel string, dir model.Direction) error {
	if !dir.IsValid() {
		return model.E(model.CodeParamInvalid, "非法同步方向: %s", dir)
	}
	spaces, err := s.AccountSpaces(ctx, accountID)
	if err != nil {
		return err
	}
	if len(spaces.Spaces) == 0 {
		return nil // 空间面未知（探测失败等）：不做只读拦截，写路径 GuardWrite 兜底
	}
	seg := ""
	if cloudRel != "" {
		seg = strings.SplitN(cloudRel, "/", 2)[0]
	}
	for _, sp := range spaces.Spaces {
		if sp.PathSegment == seg || sp.SpaceID == seg {
			return s.ValidateDirectionForSpace(ctx, accountID, sp.SpaceID, dir)
		}
	}
	// 首段未命中任何空间段：单空间驱动（root 即账号根）直接按第一个空间判；
	// 多空间驱动未命中时交给驱动层路径解析（写路径 GuardWrite 兜底）。
	if len(spaces.Spaces) == 1 {
		return s.ValidateDirectionForSpace(ctx, accountID, spaces.Spaces[0].SpaceID, dir)
	}
	return nil
}

// spaceRow 解析空间行：store 优先，未命中时 driver.Spaces() 实时查找。
func (s *Service) spaceRow(ctx context.Context, accountID, spaceID string) (*model.AccountSpace, error) {
	row, err := s.opt.Store.Spaces().Get(ctx, accountID, spaceID)
	if err == nil {
		return row, nil
	}
	d, derr := s.Driver(ctx, accountID)
	if derr != nil {
		return nil, derr
	}
	infos, serr := d.Spaces(ctx)
	if serr != nil {
		return nil, serr
	}
	for _, in := range infos {
		if in.ID == spaceID {
			return &model.AccountSpace{
				AccountID:   accountID,
				SpaceID:     in.ID,
				Kind:        in.Kind,
				DisplayName: in.DisplayName,
				PathSegment: in.PathSegment,
				Readonly:    in.Readonly,
				Hidden:      in.Hidden,
				QuotaScoped: in.QuotaScoped,
				RateScoped:  in.RateScoped,
			}, nil
		}
	}
	return nil, model.E(model.CodeCloudNotFound, "空间不存在: %s/%s", accountID, spaceID)
}
