package model

import (
	"errors"
	"testing"
	"time"
)

// validCaps 返回一份合法的能力声明，供各非法组合用例做"只改一处"的对照组。
func validCaps() Capability {
	return Capability{
		DriveID:               "t",
		DriveVer:              "1.0.0",
		SupportsMultipart:     true,
		MinChunkSize:          1 << 20,
		MaxChunkSize:          8 << 20,
		ChunkSizeAlignment:    1,
		MaxChunks:             10000,
		MaxFileSize:           64 << 30,
		SingleShotMaxSize:     4 << 20,
		SupportsRange:         true,
		SupportsMove:          true,
		SupportsCopy:          true,
		SupportsMkdir:         true,
		MaxConcurrentUpload:   2,
		MaxConcurrentDownload: 2,
		MaxConcurrentMeta:     2,
		PathSeparator:         "/",
		AccessMode:            AccessStandardProtocol,
		ProtocolContract:      ContractPublic,
		RiskLevel:             RiskLow,
	}
}

// TestCapabilityValidateStructural 覆盖 SDD 列出的 8 类结构非法组合。
func TestCapabilityValidateStructural(t *testing.T) {
	base := validCaps()
	if err := base.Validate(); err != nil {
		t.Fatalf("对照组应当合法，实际: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(c *Capability)
	}{
		{"S1 DriveID 为空", func(c *Capability) { c.DriveID = "" }},
		{"S2 分片上下界倒置", func(c *Capability) { c.MinChunkSize = 16 << 20 }},
		{"S3 不支持分片却有分片上限", func(c *Capability) { c.SupportsMultipart = false }},
		{"S4 支持分片却无下界", func(c *Capability) { c.MinChunkSize = 0 }},
		{"S5 对齐不是 2 的幂", func(c *Capability) { c.ChunkSizeAlignment = 3000 }},
		{"S6 下界不能被对齐整除", func(c *Capability) {
			c.ChunkSizeAlignment = 4096
			c.MinChunkSize = 1<<20 + 1
		}},
		{"S7 单发上限超过单文件上限", func(c *Capability) { c.SingleShotMaxSize = 128 << 30 }},
		{"S8 声明增量但无变更类型", func(c *Capability) {
			c.SupportsDelta = true
			c.SupportedDeltaKinds = nil
		}},
		{"S8b 并发为负", func(c *Capability) { c.MaxConcurrentMeta = -1 }},
		{"S8c 限流提示为负", func(c *Capability) { c.RateLimitHints.QueriesPerSecond = -5 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			caps := base
			c.mutate(&caps)
			if err := caps.Validate(); err == nil {
				t.Fatalf("%s 应被拒绝，但没有报错", c.name)
			}
		})
	}
}

// TestCapabilityValidateCapacity 对应第 9 条强制规则（P1-11）：
// MaxChunks × MaxChunkSize 必须 ≥ MaxFileSize，否则启动即失败。
func TestCapabilityValidateCapacity(t *testing.T) {
	caps := validCaps()
	// 百度旧口径：4096 × 4MB = 16GB < 20GB —— 必须被拒。
	caps.MaxChunks = 4096
	caps.MaxChunkSize = 4 << 20
	caps.MaxFileSize = 20 << 30
	err := caps.Validate()
	if err == nil {
		t.Fatal("容量不足的组合必须被拒绝（否则 16–20GB 文件静默不可传）")
	}
	if !strings_Contains(err.Error(), "MaxChunks") {
		t.Fatalf("错误信息应指出字段名，实际: %v", err)
	}

	// 修复后：5000 × 8MB = 39GB ≥ 20GB —— 应通过。
	caps.MaxChunks = 5000
	caps.MaxChunkSize = 8 << 20
	caps.SingleShotMaxSize = 4 << 20
	if err := caps.Validate(); err != nil {
		t.Fatalf("5000×8MB 的组合应合法，实际: %v", err)
	}
}

// strings_Contains 是本文件私用的小工具（避免为一个断言引入 strings 依赖）。
func strings_Contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestCapabilityValidateV11 覆盖 v1.1 的 5 组语义校验。
func TestCapabilityValidateV11(t *testing.T) {
	base := validCaps()
	base.Spaces = []SpaceSpec{
		{ID: "personal", PathSegment: "个人云", Kind: SpacePersonal, QuotaScoped: true},
		{ID: "family", PathSegment: "家庭云", Kind: SpaceFamily, QuotaScoped: true, Readonly: true},
	}
	base.SupportsMultiSpace = true
	base.CapabilityScope = CapScopeSpace
	if err := base.Validate(); err != nil {
		t.Fatalf("多空间对照组应合法: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(c *Capability)
	}{
		{"V1 多空间布尔不一致", func(c *Capability) { c.SupportsMultiSpace = false }},
		{"V2 路径段为空", func(c *Capability) { c.Spaces[1].PathSegment = "" }},
		{"V2b 路径段含非法字符", func(c *Capability) { c.Spaces[1].PathSegment = "家庭/云" }},
		{"V3 路径段重复", func(c *Capability) { c.Spaces[1].PathSegment = "个人云" }},
		{"V4 速率为负", func(c *Capability) { c.ExpectedSpeedBps = -1 }},
		{"V5 未公开契约却标低风险", func(c *Capability) {
			c.ProtocolContract = ContractUndocumented
			c.RiskLevel = RiskLow
		}},
		{"V6 账号级粒度但空间有非只读差异", func(c *Capability) {
			c.CapabilityScope = CapScopeAccount
			c.Spaces[1].QuotaScoped = false
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			caps := base
			// 深拷贝 Spaces，避免用例之间互相污染。
			caps.Spaces = append([]SpaceSpec(nil), base.Spaces...)
			c.mutate(&caps)
			if err := caps.Validate(); err == nil {
				t.Fatalf("%s 应被拒绝", c.name)
			}
		})
	}
}

// TestCapabilityNormalize 校验零值补齐。
func TestCapabilityNormalize(t *testing.T) {
	c := Capability{DriveID: "x"}
	n := c.Normalize()
	if n.ChunkSizeAlignment != 1 {
		t.Fatalf("对齐粒度应补为 1，实际 %d", n.ChunkSizeAlignment)
	}
	if n.PathSeparator != "/" {
		t.Fatalf("路径分隔符应补为 /，实际 %q", n.PathSeparator)
	}
	noMulti := Capability{DriveID: "x", SupportsMultipart: false, MaxChunks: 100}.Normalize()
	if noMulti.MaxChunks != 0 {
		t.Fatalf("不支持分片时 MaxChunks 应归零，实际 %d", noMulti.MaxChunks)
	}
	if n.Spaces == nil {
		t.Fatal("Spaces 应补齐为空切片（JSON 输出 [] 而不是 null）")
	}
}

// TestChunkPlanBoundaries 对应 T-02 的 ChunkPlan 边界用例。
func TestChunkPlanBoundaries(t *testing.T) {
	ali := Capability{
		DriveID: "aliyun", SupportsMultipart: true,
		MinChunkSize: 100 << 10, MaxChunkSize: 0, ChunkSizeAlignment: 4 << 10,
		MaxChunks: 10000, SingleShotMaxSize: 100 << 10,
		MaxFileSize: 0, PathSeparator: "/",
	}
	baidu := Capability{
		DriveID: "baidu", SupportsMultipart: true,
		MinChunkSize: 4 << 20, MaxChunkSize: 8 << 20, ChunkSizeAlignment: 1,
		MaxChunks: 5000, SingleShotMaxSize: 4 << 20, MaxFileSize: 20 << 30,
		PathSeparator: "/",
	}

	t.Run("0 字节走单发", func(t *testing.T) {
		cs, n, err := baidu.ChunkPlan(0)
		if err != nil {
			t.Fatalf("0 字节不应报错: %v", err)
		}
		if n != 1 || cs != 0 {
			t.Fatalf("0 字节应为单发（chunk=0,n=1），实际 chunk=%d,n=%d", cs, n)
		}
	})

	t.Run("1 字节走单发", func(t *testing.T) {
		cs, n, err := baidu.ChunkPlan(1)
		if err != nil {
			t.Fatalf("1 字节不应报错: %v", err)
		}
		if n != 1 || cs != 1 {
			t.Fatalf("1 字节应为单发（chunk=1,n=1），实际 chunk=%d,n=%d", cs, n)
		}
	})

	t.Run("恰好一个分片", func(t *testing.T) {
		caps := baidu
		caps.MaxChunks = 1
		caps.MaxFileSize = 8 << 20
		cs, n, err := caps.ChunkPlan(8 << 20)
		if err != nil {
			t.Fatalf("8MB 单分片不应报错: %v", err)
		}
		if n != 1 || cs != 8<<20 {
			t.Fatalf("应恰好 1 片且 chunk=8MB，实际 chunk=%d,n=%d", cs, n)
		}
	})

	t.Run("超容量返回文件过大", func(t *testing.T) {
		caps := baidu
		caps.MaxChunks = 4096
		caps.MaxChunkSize = 4 << 20 // 容量 16GB < 20GB
		_, _, err := caps.ChunkPlan(20 << 30)
		if err == nil {
			t.Fatal("超出分片容量应返回 ErrFileTooLarge")
		}
		if !errors.Is(err, ErrFileTooLarge) {
			t.Fatalf("错误码应为 PARAM_FILE_TOO_LARGE，实际 %v", err)
		}
	})

	t.Run("需要对齐", func(t *testing.T) {
		size := int64(1<<30 + 1)
		cs, n, err := ali.ChunkPlan(size)
		if err != nil {
			t.Fatalf("对齐场景不应报错: %v", err)
		}
		if cs%4096 != 0 {
			t.Fatalf("分片大小 %d 未按 4KB 对齐", cs)
		}
		if int64(n)*cs < size {
			t.Fatalf("分片未覆盖文件: %d×%d < %d", n, cs, size)
		}
		if n > 10000 {
			t.Fatalf("分片数 %d 超过 MaxChunks", n)
		}
	})

	t.Run("未知大小", func(t *testing.T) {
		_, _, err := baidu.ChunkPlan(-1)
		if !errors.Is(err, ErrSizeUnknown) {
			t.Fatalf("size=-1 应返回 ErrSizeUnknown，实际 %v", err)
		}
	})

	t.Run("20GB 百度必须规划成功", func(t *testing.T) {
		size := int64(20 << 30)
		plan, err := baidu.PlanChunks(size)
		if err != nil {
			t.Fatalf("20GB 应能规划成功: %v", err)
		}
		// 三条同时断言（SDD §4.3 必测项）。
		if plan.ChunkCount > baidu.MaxChunks {
			t.Fatalf("分片数 %d 超过 MaxChunks %d", plan.ChunkCount, baidu.MaxChunks)
		}
		if plan.ChunkSize > baidu.MaxChunkSize {
			t.Fatalf("分片大小 %d 超过 MaxChunkSize %d", plan.ChunkSize, baidu.MaxChunkSize)
		}
		if plan.ChunkSize*int64(plan.ChunkCount) < size {
			t.Fatalf("规划未覆盖文件: %d×%d < %d", plan.ChunkSize, plan.ChunkCount, size)
		}
		if plan.LastSize < baidu.MinChunkSize {
			t.Fatalf("末片 %d 小于 MinChunkSize %d（应被 7 步算法反解）", plan.LastSize, baidu.MinChunkSize)
		}
	})
}

// TestChunkPlanCoversAll 对一批尺寸做性质测试：任何 size 的规划结果都必须
// 满足"覆盖完整 + 分片数不超限 + 大小在区间内 + 末片不小于下界"。
func TestChunkPlanCoversAll(t *testing.T) {
	caps := Capability{
		DriveID: "prop", SupportsMultipart: true,
		MinChunkSize: 1 << 20, MaxChunkSize: 8 << 20, ChunkSizeAlignment: 4 << 10,
		MaxChunks: 2000, MaxFileSize: 16 << 30, SingleShotMaxSize: 1 << 20,
		PathSeparator: "/",
	}
	sizes := []int64{
		0, 1, 1 << 20, 1<<20 + 1, 4 << 20, 8 << 20, 8<<20 + 1,
		100 << 20, 1 << 30, 1<<30 + 1, 5 << 30, 15 << 30,
	}
	for _, size := range sizes {
		plan, err := caps.PlanChunks(size)
		if err != nil {
			t.Fatalf("size=%d 规划失败: %v", size, err)
		}
		if plan.ChunkCount <= 0 {
			t.Fatalf("size=%d 分片数非法: %d", size, plan.ChunkCount)
		}
		if !plan.Covers(size) {
			t.Fatalf("size=%d 规划未覆盖: chunk=%d n=%d last=%d",
				size, plan.ChunkSize, plan.ChunkCount, plan.LastSize)
		}
		if caps.MaxChunks > 0 && plan.ChunkCount > caps.MaxChunks {
			t.Fatalf("size=%d 分片数 %d 超限", size, plan.ChunkCount)
		}
		if caps.MaxChunkSize > 0 && plan.ChunkSize > caps.MaxChunkSize {
			t.Fatalf("size=%d 分片大小 %d 超限", size, plan.ChunkSize)
		}
		if plan.ChunkSize < caps.MinChunkSize && plan.ChunkCount > 1 {
			t.Fatalf("size=%d 分片大小 %d 小于下界", size, plan.ChunkSize)
		}
		// 单发模式（整文件一次性上传）不参与对齐约束：chunkSize 等于文件大小本身。
		if plan.ChunkCount > 1 && plan.ChunkSize%caps.ChunkSizeAlignment != 0 {
			t.Fatalf("size=%d 分片大小 %d 未对齐", size, plan.ChunkSize)
		}
		if plan.ChunkCount > 1 && plan.LastSize < caps.MinChunkSize {
			t.Fatalf("size=%d 末片 %d 小于下界 %d", size, plan.LastSize, caps.MinChunkSize)
		}
	}
}

// TestChunkPlanOffsetLength 校验 ChunkPlan 的偏移/长度换算。
func TestChunkPlanOffsetLength(t *testing.T) {
	p := ChunkPlan{ChunkSize: 100, ChunkCount: 3, LastSize: 50, Mode: PlanMultipart}
	if p.OffsetOf(0) != 0 || p.OffsetOf(1) != 100 || p.OffsetOf(2) != 200 {
		t.Fatal("OffsetOf 计算错误")
	}
	if p.LengthOf(0) != 100 || p.LengthOf(2) != 50 {
		t.Fatal("LengthOf 计算错误")
	}
	if p.LengthOf(3) != 0 || p.LengthOf(-1) != 0 {
		t.Fatal("越界应返回 0")
	}
	if !p.Covers(250) {
		t.Fatal("应覆盖 250 字节")
	}
	if p.Covers(251) {
		t.Fatal("不应覆盖 251 字节")
	}
}

// TestAuthProbeResult 校验探测结果的字段语义（RetryAfter 不参与 JSON）。
func TestAuthProbeResult(t *testing.T) {
	r := AuthProbeResult{Verdict: ProbeTempBlocked, RetryAfter: 5 * time.Minute}
	if r.Verdict != "temp_blocked" {
		t.Fatalf("探测结论值错误: %s", r.Verdict)
	}
	if r.RetryAfter != 5*time.Minute {
		t.Fatal("RetryAfter 应保留")
	}
}

// TestChunkPlanReport 把 5 个边界用例的实际规划结果打到测试日志里。
//
// 这不是"为了测试而测试"：ChunkPlan 是 ADR-03 的核心，出错会直接导致
// 上传在最后一片失败（或永远传不完），因此把每次回归的数值留存下来便于比对。
func TestChunkPlanReport(t *testing.T) {
	ali := Capability{
		DriveID: "aliyun", SupportsMultipart: true,
		MinChunkSize: 100 << 10, MaxChunkSize: 0, ChunkSizeAlignment: 4 << 10,
		MaxChunks: 10000, SingleShotMaxSize: 100 << 10, PathSeparator: "/",
	}
	baidu := Capability{
		DriveID: "baidu", SupportsMultipart: true,
		MinChunkSize: 4 << 20, MaxChunkSize: 8 << 20, ChunkSizeAlignment: 1,
		MaxChunks: 5000, SingleShotMaxSize: 4 << 20, MaxFileSize: 20 << 30,
		PathSeparator: "/",
	}
	single := baidu
	single.MaxChunks = 1
	single.MaxFileSize = 8 << 20
	over := baidu
	over.MaxChunks = 4096
	over.MaxChunkSize = 4 << 20

	type row struct {
		name string
		caps Capability
		size int64
	}
	rows := []row{
		{"① 0 字节（单发）", baidu, 0},
		{"② 1 字节（单发）", baidu, 1},
		{"③ 恰好一个分片 8MB", single, 8 << 20},
		{"④ 超容量 20GB", over, 20 << 30},
		{"⑤ 需对齐 1GB+1（阿里 100KB 下界/4KB 对齐）", ali, 1<<30 + 1},
	}
	for _, r := range rows {
		plan, err := r.caps.PlanChunks(r.size)
		if err != nil {
			t.Logf("%-44s size=%-12d -> 拒绝: code=%s msg=%s",
				r.name, r.size, CodeOf(err), err.Error())
			continue
		}
		t.Logf("%-44s size=%-12d -> chunk=%d chunks=%d last=%d mode=%s covers=%v",
			r.name, r.size, plan.ChunkSize, plan.ChunkCount, plan.LastSize,
			plan.Mode, plan.Covers(r.size))
		if !plan.Covers(r.size) {
			t.Fatalf("%s: 规划未覆盖文件", r.name)
		}
	}
}
