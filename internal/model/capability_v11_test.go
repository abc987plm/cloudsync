package model

import (
	"testing"
	"time"
)

// throttleCaps 构造限速徽标三态测试的基线能力声明。
func throttleCaps(probeable, tiered bool) Capability {
	return Capability{
		DriveID:                 "t",
		MembershipProbeable:     probeable,
		SpeedTieredByMembership: tiered,
		ExpectedSpeedBps:        12 << 20, // 12MB/s：注意——探针不可用时它必须被无视
	}
}

// TestCapabilityThrottleVerdict 覆盖 §6.2.1 的三态判定表（UAT-24 口径）。
//
// 硬约束 1：MembershipProbeable=false → 恒 Unknown，即使 ExpectedSpeedBps 已给出，
// 也不允许渲染出数值（否则"0 值渲染成 0 KB/s"这类假数据会回来）。
// 硬约束 2：禁止从 ExpectedSpeedBps>0 反推会员身份——本函数签名要求调用方显式传入
// 探测结论 isMember，从类型系统上杜绝"拿量级当身份"的捷径。
func TestCapabilityThrottleVerdict(t *testing.T) {
	cases := []struct {
		name      string
		probeable bool
		tiered    bool
		isMember  bool
		want      ThrottleVerdict
	}{
		{"①探针可用+分级存在+非会员", true, true, false, ThrottleTiered},
		{"②探针可用+分级存在+会员", true, true, true, ThrottleMember},
		{"③探针可用+无分级（非会员侧）", true, false, false, ThrottleNone},
		{"④探针可用+无分级（会员侧）", true, false, true, ThrottleNone},
		{"⑤探针不可用+分级存在", false, true, false, ThrottleUnknown},
		{"⑥探针不可用+分级存在（会员侧也未知）", false, true, true, ThrottleUnknown},
		{"⑦探针不可用+无分级", false, false, false, ThrottleUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			caps := throttleCaps(c.probeable, c.tiered)
			got := caps.ThrottleVerdict(c.isMember)
			if got != c.want {
				t.Fatalf("三态判定错误: got=%s want=%s", got, c.want)
			}
			// 天翼初始值口径（§6.2.1）：探针不可用时，就算给了 12MB/s 的量级，
			// 结论也必须是 Unknown —— 数值不参与判定。
			if !c.probeable && got != ThrottleUnknown {
				t.Fatal("MembershipProbeable=false 时禁止推断，必须恒为 unknown")
			}
		})
	}

	// 三态文案键的固定映射：UI 的 locales/zh-CN.json 必须与这四个值一一对应，
	// 这里把合法值集钉死，防止 UI 侧出现枚举外的第四种态。
	known := map[ThrottleVerdict]bool{
		ThrottleUnknown: true, ThrottleTiered: true,
		ThrottleMember: true, ThrottleNone: true,
	}
	for _, v := range []ThrottleVerdict{
		throttleCaps(true, true).ThrottleVerdict(true),
		throttleCaps(true, true).ThrottleVerdict(false),
		throttleCaps(true, false).ThrottleVerdict(false),
		throttleCaps(false, true).ThrottleVerdict(false),
	} {
		if !known[v] {
			t.Fatalf("结论 %s 不在三态枚举内", v)
		}
	}
}

// TestCapabilitySpaceLookup 覆盖 Spaces 的三个查询访问器（多空间语义第 1 组）。
func TestCapabilitySpaceLookup(t *testing.T) {
	caps := Capability{DriveID: "t", Spaces: []SpaceSpec{
		{ID: "personal", Kind: SpacePersonal, DisplayName: "个人云", PathSegment: "个人云"},
		{ID: "family", Kind: SpaceFamily, DisplayName: "幸福家庭", PathSegment: "家庭云", Readonly: true},
		{ID: "bucket:docs", Kind: SpaceBucket, DisplayName: "docs", PathSegment: "docs"},
	}}

	// PathSegmentOf：命中返回段名；未命中返回空串。
	if got := caps.PathSegmentOf("family"); got != "家庭云" {
		t.Fatalf("PathSegmentOf(family)=%q", got)
	}
	if got := caps.PathSegmentOf("nope"); got != "" {
		t.Fatalf("未命中应返回空串，实际 %q", got)
	}
	if got := caps.PathSegmentOf(""); got != "" {
		t.Fatalf("空 ID 应返回空串，实际 %q", got)
	}

	// SpaceByID：完整声明 + 存在性。
	s, ok := caps.SpaceByID("family")
	if !ok || s.Readonly != true || s.Kind != SpaceFamily {
		t.Fatalf("SpaceByID(family) 错误: %+v ok=%v", s, ok)
	}
	if _, ok := caps.SpaceByID("nope"); ok {
		t.Fatal("未命中 ok 必须为 false")
	}

	// SpaceBySegment：按路径段反查——这是区分"空间根 vs 普通目录"的关键判定。
	s, ok = caps.SpaceBySegment("个人云")
	if !ok || s.ID != "personal" {
		t.Fatalf("SpaceBySegment(个人云) 错误: %+v ok=%v", s, ok)
	}
	// 未声明的段绝不能被当作空间根（单空间驱动第一段是普通目录）。
	if _, ok := caps.SpaceBySegment("普通目录"); ok {
		t.Fatal("未声明的段不得命中")
	}
	if _, ok := caps.SpaceBySegment(""); ok {
		t.Fatal("空段不得命中")
	}

	// 大小写：路径段比较是精确匹配（路径段会经 EscapeSegment，大小写敏感语义）。
	if _, ok := caps.SpaceBySegment("Docs"); ok {
		t.Fatal("路径段大小写敏感，Docs 不得命中 docs")
	}
}

// TestCapabilityEnumStrings 钉死四个 v1.1 枚举的字符串形态（openapi 契约值）。
// 这些值会出现在能力矩阵 JSON 与 UI 文案键里，改名=破坏兼容。
func TestCapabilityEnumStrings(t *testing.T) {
	cases := []struct {
		got  string
		want string
	}{
		{ContractPublic.String(), "public"},
		{ContractCommunityVerified.String(), "community_verified"},
		{ContractUndocumented.String(), "undocumented"},
		{AccessOfficialAPI.String(), "official_api"},
		{AccessQROAuth.String(), "qr_oauth"},
		{AccessPrivateClient.String(), "private_client"},
		{AccessCookieWeb.String(), "cookie_web"},
		{AccessStandardProtocol.String(), "standard_protocol"},
		{RiskLow.String(), "low"},
		{RiskMedium.String(), "medium"},
		{RiskHigh.String(), "high"},
		{CapScopeAccount.String(), "account"},
		{CapScopeSpace.String(), "space"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Fatalf("枚举值漂移: got=%q want=%q", c.got, c.want)
		}
	}

	// MarshalText 必须与 String 一致（JSON 序列化走这条路径）。
	for _, e := range []interface{ String() string }{
		ContractPublic, ContractUndocumented, AccessQROAuth, RiskHigh, CapScopeSpace,
	} {
		m, err := e.(interface {
			MarshalText() ([]byte, error)
		}).MarshalText()
		if err != nil || string(m) != e.String() {
			t.Fatalf("MarshalText 与 String 不一致: %q vs %q (err=%v)", m, e.String(), err)
		}
	}

	// 零值默认：未知枚举值回落到最保守档（public/official_api/low/account）。
	if got := ContractLevel(99).String(); got != "public" {
		t.Fatalf("非法 ContractLevel 应回落 public，实际 %q", got)
	}
	if got := AccessKind(99).String(); got != "official_api" {
		t.Fatalf("非法 AccessKind 应回落 official_api，实际 %q", got)
	}
	if got := RiskLevel(99).String(); got != "low" {
		t.Fatalf("非法 RiskLevel 应回落 low，实际 %q", got)
	}
	if got := CapScope(99).String(); got != "account" {
		t.Fatalf("非法 CapScope 应回落 account，实际 %q", got)
	}
}

// TestCapabilityValidateTwoStage 验证两段式校验的**分段归属**：
// 结构段（ValidateStructure）不依赖 Spaces 语义，语义段（validateV11 五类）只做跨字段自洽。
// 同一个非法组合必须能明确指出坏在哪一段——否则驱动作者修错误时会修错地方。
func TestCapabilityValidateTwoStage(t *testing.T) {
	// 结构非法：语义段合法声明也会被结构段拦下。
	structBad := validCaps()
	structBad.MinChunkSize = 16 << 20 // S2 倒置
	if err := structBad.ValidateStructure(); err == nil {
		t.Fatal("结构段必须拒绝分片上下界倒置")
	}

	// 结构合法但语义非法：结构段放行、完整 Validate 拦下。
	semanticBad := validCaps()
	semanticBad.Spaces = []SpaceSpec{
		{ID: "a", PathSegment: "x"},
		{ID: "b", PathSegment: "x"}, // V3 段重复
	}
	semanticBad.SupportsMultiSpace = true
	if err := semanticBad.ValidateStructure(); err != nil {
		t.Fatalf("结构段不应拦下语义错误: %v", err)
	}
	if err := semanticBad.Validate(); err == nil {
		t.Fatal("完整 Validate 必须拦下路径段重复")
	}

	// V1 布尔一致性属于语义段：结构段对单空间 + 布尔误标放行。
	v1bad := validCaps()
	v1bad.Spaces = nil
	v1bad.SupportsMultiSpace = true
	if err := v1bad.ValidateStructure(); err != nil {
		t.Fatalf("结构段不应拦下多空间布尔误标: %v", err)
	}
	if err := v1bad.Validate(); err == nil {
		t.Fatal("完整 Validate 必须拦下 SupportsMultiSpace 与 len(Spaces) 不一致")
	}

	// 对照组：两段都合法。
	if err := validCaps().Validate(); err != nil {
		t.Fatalf("对照组应两段全过: %v", err)
	}
}

// TestCapabilityValidateStructureLatency 验收②的硬门禁：结构校验单次 < 0.5ms。
// 它在驱动注册期对每个驱动跑一次，80 个驱动的启动预算要求单次必须微秒级。
func TestCapabilityValidateStructureLatency(t *testing.T) {
	caps := validCaps()
	// 挂上多空间让最坏路径生效（Spaces 遍历在语义段，但结构段也要吃满字段数）。
	caps.Spaces = []SpaceSpec{
		{ID: "personal", PathSegment: "个人云"},
		{ID: "family", PathSegment: "家庭云"},
	}
	caps.SupportsMultiSpace = true

	const iterations = 10000
	start := time.Now()
	for i := 0; i < iterations; i++ {
		if err := caps.ValidateStructure(); err != nil {
			t.Fatalf("对照声明应合法: %v", err)
		}
	}
	perCall := time.Since(start) / iterations
	if perCall >= 500*time.Microsecond {
		t.Fatalf("结构校验单次 %v 超过 0.5ms 门禁", perCall)
	}
	t.Logf("ValidateStructure 单次耗时: %v（门禁 0.5ms，实测余量 %.0f 倍）",
		perCall, float64(500*time.Microsecond)/float64(perCall))
}

// BenchmarkCapabilityValidateStructure 结构校验基准（验收②贴数字用）。
func BenchmarkCapabilityValidateStructure(b *testing.B) {
	caps := validCaps()
	caps.Spaces = []SpaceSpec{
		{ID: "personal", PathSegment: "个人云"},
		{ID: "family", PathSegment: "家庭云"},
	}
	caps.SupportsMultiSpace = true
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := caps.ValidateStructure(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCapabilityValidate 完整两段校验基准（对照结构段的差额即语义段成本）。
func BenchmarkCapabilityValidate(b *testing.B) {
	caps := validCaps()
	caps.Spaces = []SpaceSpec{
		{ID: "personal", PathSegment: "个人云"},
		{ID: "family", PathSegment: "家庭云", Readonly: true},
	}
	caps.SupportsMultiSpace = true
	caps.CapabilityScope = CapScopeSpace
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := caps.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}

// TestCapabilityV11RemainingRules 补齐 TestCapabilityValidateV11 之外的边界：
// 单空间（len=1）不算多空间、SpeedTiered 与 ExpectedSpeedBps 组合的三种合法形态。
func TestCapabilityV11RemainingRules(t *testing.T) {
	// len(Spaces)==1 时 SupportsMultiSpace 必须为 false（V1 的下边界）。
	one := validCaps()
	one.Spaces = []SpaceSpec{{ID: "root", PathSegment: "root"}}
	one.SupportsMultiSpace = false
	if err := one.Validate(); err != nil {
		t.Fatalf("单空间对照组应合法: %v", err)
	}
	one.SupportsMultiSpace = true
	if err := one.Validate(); err == nil {
		t.Fatal("单空间标 SupportsMultiSpace=true 必须被拒")
	}

	// 限速三组合（§6.2.1）：全部合法——量级未知不是错误，判定交给三态徽标。
	combo := validCaps()
	combo.SpeedTieredByMembership = true
	combo.ExpectedSpeedBps = 0 // 声明受限但给不出量级 = 允许（=未知）
	if err := combo.Validate(); err != nil {
		t.Fatalf("受限但无量级应合法: %v", err)
	}
	combo.MembershipProbeable = true
	if err := combo.Validate(); err != nil {
		t.Fatalf("探针可用+无量级应合法: %v", err)
	}
	combo.ExpectedSpeedBps = -1 // 只有负值非法
	if err := combo.Validate(); err == nil {
		t.Fatal("ExpectedSpeedBps 为负必须被拒")
	}

	// 社区验证契约 + 中风险：合法（只有 Undocumented+Low 组合非法）。
	mid := validCaps()
	mid.ProtocolContract = ContractCommunityVerified
	mid.RiskLevel = RiskMedium
	if err := mid.Validate(); err != nil {
		t.Fatalf("社区验证+中风险应合法: %v", err)
	}
}
