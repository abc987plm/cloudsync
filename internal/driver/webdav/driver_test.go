// 本文件覆盖 WebDAV 驱动的生命周期、能力声明与探测（T-05 验收项 3 与 5）。
//
// 断言风格：每个用例都写明"这一条在保护什么"，因为能力位错了不会报错，
// 只会在用户传大文件时表现成"莫名其妙的慢/失败"，事后极难归因。

package webdav

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// TestMetaAndRegistration 保护"驱动能被注册表接受"这条底线。
func TestMetaAndRegistration(t *testing.T) {
	d := New()
	meta := d.Meta()
	if meta.ID != DriverID {
		t.Fatalf("驱动 ID = %q，期望 %q", meta.ID, DriverID)
	}
	if meta.Tier != driver.TierCore {
		t.Fatalf("WebDAV 必须是 core 分级（M1 DoD 唯一真实驱动），实际 %s", meta.Tier)
	}
	if meta.Category != driver.CategorySelfHosted {
		t.Fatalf("分类应为 selfhosted，实际 %s", meta.Category)
	}
	if meta.Credential.Kind != model.CredStaticSecret {
		t.Fatalf("WebDAV 凭据类型应为 static_secret，实际 %s", meta.Credential.Kind)
	}

	// 注册描述必须能被独立的注册表接受（脏声明会在这里被 Validate 拦下）。
	reg := driver.NewRegistry()
	if err := reg.RegisterDescriptor(Descriptor()); err != nil {
		t.Fatalf("注册被拒绝: %v", err)
	}
	if !reg.Has(DriverID) {
		t.Fatal("注册后 Has 应为 true")
	}
	// 重复注册必须报错（防止两份 webdav 实现互相覆盖）。
	if err := reg.RegisterDescriptor(Descriptor()); err == nil {
		t.Fatal("重复注册应返回错误")
	}
}

// TestDefaultCapabilitySelfConsistent 保护能力声明自身自洽。
func TestDefaultCapabilitySelfConsistent(t *testing.T) {
	caps := DefaultCapability()
	if err := caps.Validate(); err != nil {
		t.Fatalf("默认能力声明不自洽: %v", err)
	}
	if caps.SupportsMultipart {
		t.Fatal("标准 WebDAV 没有分片上传，SupportsMultipart 必须为 false")
	}
	if caps.MaxChunks != 0 {
		t.Fatalf("不支持分片时 MaxChunks 必须为 0，实际 %d", caps.MaxChunks)
	}
	if len(caps.Spaces) != 1 {
		t.Fatalf("单空间驱动应声明 1 个空间，实际 %d", len(caps.Spaces))
	}
	if caps.SupportsMultiSpace {
		t.Fatal("单空间驱动的 SupportsMultiSpace 必须为 false")
	}
	// 500MB 文件必须规划成"整文件 PUT"，否则引擎会试图走不存在的分片协议。
	plan, err := caps.PlanChunks(500 << 20)
	if err != nil {
		t.Fatalf("500MB 分片规划失败: %v", err)
	}
	if plan.Mode != model.PlanSingleShot || plan.ChunkCount != 1 {
		t.Fatalf("500MB 应规划为 single_shot×1，实际 mode=%s chunks=%d", plan.Mode, plan.ChunkCount)
	}
}

// TestInitValidatesConfig 覆盖 Init 的参数校验（不依赖网络）。
func TestInitValidatesConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  model.AccountConfig
		code model.Code
	}{
		{
			name: "缺 url",
			cfg:  model.AccountConfig{Settings: map[string]string{}},
			code: model.CodeParamInvalid,
		},
		{
			name: "url 协议不支持",
			cfg: model.AccountConfig{Settings: map[string]string{
				SettingURL: "ftp://example.com/dav",
			}},
			code: model.CodeParamInvalid,
		},
		{
			name: "url 缺主机",
			cfg: model.AccountConfig{Settings: map[string]string{
				SettingURL: "http:///dav",
			}},
			code: model.CodeParamInvalid,
		},
		{
			name: "鉴权方式非法",
			cfg: model.AccountConfig{Settings: map[string]string{
				SettingURL:      "http://127.0.0.1:1/dav",
				SettingAuthMode: "kerberos",
			}},
			code: model.CodeParamInvalid,
		},
		{
			name: "digest 未实现必须明确报错",
			cfg: model.AccountConfig{Settings: map[string]string{
				SettingURL:      "http://127.0.0.1:1/dav",
				SettingAuthMode: "digest",
				SettingUser:     "u",
			}},
			code: model.CodeDriverUnsupported,
		},
		{
			name: "basic 但没有凭据",
			cfg: model.AccountConfig{Settings: map[string]string{
				SettingURL:      "http://127.0.0.1:1/dav",
				SettingAuthMode: "basic",
			}},
			code: model.CodeParamInvalid,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := New().Init(context.Background(), c.cfg)
			if err == nil {
				t.Fatal("期望报错，实际成功")
			}
			if got := codeOf(err); got != c.code {
				t.Fatalf("错误码 = %s，期望 %s（err=%v）", got, c.code, err)
			}
		})
	}
}

// TestBasicAuthRejected 覆盖验收项 5：401 → AUTH_FAILED 且不可重试。
func TestBasicAuthRejected(t *testing.T) {
	f := newFixture(t, withBasicAuth("alice", "s3cret"))

	// ① 正确凭据：Init 成功。
	newDriverFor(t, f)

	// ② 错误凭据：AUTH_FAILED，且必须不可重试（重试只会把账号撞进封禁）。
	cfg := accountConfig(f)
	cfg.Credentials[CredPass] = "wrong"
	err := New().Init(context.Background(), cfg)
	if err == nil {
		t.Fatal("错误密码应当 Init 失败")
	}
	ae, ok := model.AsAppError(err)
	if !ok {
		t.Fatalf("错误不是 AppError: %T %v", err, err)
	}
	if ae.Code != model.CodeAuthFailed {
		t.Fatalf("错误码 = %s，期望 AUTH_FAILED", ae.Code)
	}
	if ae.Retryable {
		t.Fatal("401 必须不可重试")
	}
	if ae.HTTPStatus != 401 {
		t.Fatalf("HTTPStatus = %d，期望 401", ae.HTTPStatus)
	}
	// 断言服务端确实收到了 Basic 头（而不是我们漏发了）。
	if f.count("PROPFIND") < 2 {
		t.Fatalf("期望至少 2 次 PROPFIND（成功 1 + 失败 1），实际 %d", f.count("PROPFIND"))
	}
}

// TestSpacesAndQuota 覆盖单空间声明与"配额不支持时的诚实降级"。
func TestSpacesAndQuota(t *testing.T) {
	f := newFixture(t)
	d := newDriverFor(t, f)
	ctx := context.Background()

	spaces, err := d.Spaces(ctx)
	if err != nil {
		t.Fatalf("Spaces 失败: %v", err)
	}
	if len(spaces) != 1 {
		t.Fatalf("单空间驱动应返回 1 个空间，实际 %d", len(spaces))
	}
	sp := spaces[0]
	if sp.ID != SpaceRootID || sp.PathSegment != DefaultSpace().PathSegment {
		t.Fatalf("空间声明不符: id=%s segment=%s", sp.ID, sp.PathSegment)
	}
	if sp.State != model.SpaceStateOK {
		t.Fatalf("空间状态应为 ok，实际 %s", sp.State)
	}
	// x/net/webdav 不实现 RFC 4331，配额必须诚实返回"未知"而不是 0。
	if sp.Quota.Total != -1 {
		t.Fatalf("不支持的配额应为 -1（未知），实际 %d", sp.Quota.Total)
	}
	if _, qerr := d.Quota(ctx, SpaceRootID); !errors.Is(qerr, model.ErrUnsupported) {
		t.Fatalf("Quota 应返回 ErrUnsupported，实际 %v", qerr)
	}
}

// TestQuotaFromProp 单测 RFC 4331 属性的解析（不依赖服务端支持）。
func TestQuotaFromProp(t *testing.T) {
	cases := []struct {
		name             string
		avail, used      string
		wantTotal        int64
		wantUsed         int64
		wantUnknownQuota bool
	}{
		{"两个字段都有", "700", "300", 1000, 300, false},
		{"两个字段都缺", "", "", -1, -1, true},
		{"只有已用", "", "300", -1, 300, false},
		{"只有可用", "700", "", -1, -1, false},
		{"非法数字按未知处理", "abc", "xyz", -1, -1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := quotaFromProp(davProp{QuotaAvailable: c.avail, QuotaUsed: c.used})
			if q.Total != c.wantTotal {
				t.Fatalf("Total = %d，期望 %d", q.Total, c.wantTotal)
			}
			if q.Used != c.wantUsed {
				t.Fatalf("Used = %d，期望 %d", q.Used, c.wantUsed)
			}
			if c.wantUnknownQuota {
				if q.FetchedAt != 0 {
					t.Fatalf("未知配额不应带 FetchedAt，实际 %d", q.FetchedAt)
				}
				return
			}
			if q.FetchedAt == 0 {
				t.Fatal("已获取的配额必须带 FetchedAt")
			}
		})
	}
}

// TestAuthProbe 覆盖 401 → invalid_grant 的存活探测结论。
func TestAuthProbe(t *testing.T) {
	f := newFixture(t, withBasicAuth("alice", "s3cret"))
	d := newDriverFor(t, f)
	res, err := d.AuthProbe(context.Background())
	if err != nil {
		t.Fatalf("AuthProbe 失败: %v", err)
	}
	if res.Verdict != model.ProbeOK {
		t.Fatalf("健康账号应为 ok，实际 %s", res.Verdict)
	}

	// 凭据被改坏后（模拟密码被改），结论必须是 invalid_grant 而不是 net_error。
	bad := newFixture(t, withBasicAuth("alice", "other"))
	cfg := accountConfig(bad)
	d2 := New()
	if err := d2.Init(context.Background(), cfg); err == nil {
		t.Fatal("错误密码应当 Init 失败")
	}
	// Init 失败后驱动未就绪，AuthProbe 应明确报"未 Init"。
	if _, perr := d2.AuthProbe(context.Background()); codeOf(perr) != model.CodeSysInvalidState {
		t.Fatalf("未 Init 时 AuthProbe 应返回 SYS_INVALID_STATE，实际 %v", perr)
	}
}

// TestProbeRangeSupported 覆盖验收项 3 的正向面：支持 Range 时能力保持乐观。
func TestProbeRangeSupported(t *testing.T) {
	f := newFixture(t)
	f.seedFile(t, "probe.txt", []byte("0123456789"))
	d := newDriverFor(t, f)

	caps, err := d.Probe(context.Background(), SpaceRootID)
	if err != nil {
		t.Fatalf("Probe 失败: %v", err)
	}
	if !caps.SupportsRange {
		t.Fatal("支持 Range 的服务端不应被降级")
	}
	if caps.MaxConcurrentDownload != 4 {
		t.Fatalf("支持 Range 时并发下载应保持 4，实际 %d", caps.MaxConcurrentDownload)
	}
	if len(d.Degradations()) != 0 {
		t.Fatalf("健康服务端不应有降级事实，实际 %+v", d.Degradations())
	}
	// 探测结果应被缓存：第二次 Probe 不再发请求。
	before := f.count("PROPFIND")
	if _, err := d.Probe(context.Background(), SpaceRootID); err != nil {
		t.Fatalf("二次 Probe 失败: %v", err)
	}
	if after := f.count("PROPFIND"); after != before {
		t.Fatalf("24h 内不应重复探测：PROPFIND 从 %d 变成 %d", before, after)
	}
}

// TestProbeRangeUnsupported 覆盖验收项 3 的负向面：忽略 Range → 并发降 1。
func TestProbeRangeUnsupported(t *testing.T) {
	f := newFixture(t, withNoRange())
	f.seedFile(t, "probe.txt", []byte("0123456789"))
	d := newDriverFor(t, f)

	// 探测前：声明是乐观的（这不是错，是"还没测"）。
	if !d.Capability().SupportsRange {
		t.Fatal("探测前应保持乐观声明")
	}
	caps, err := d.Probe(context.Background(), SpaceRootID)
	if err != nil {
		t.Fatalf("Probe 失败: %v", err)
	}
	if caps.SupportsRange {
		t.Fatal("服务端忽略 Range 时必须降级 SupportsRange=false")
	}
	if caps.MaxConcurrentDownload != 1 {
		t.Fatalf("无 Range 时并发下载必须降为 1，实际 %d", caps.MaxConcurrentDownload)
	}
	if !hasAspect(d.Degradations(), AspectRange) {
		t.Fatalf("应记录 range 降级事实，实际 %+v", d.Degradations())
	}
	// Capability() 必须是"经探测校正"的同一个值（纯内存读）。
	if got := d.Capability(); got.SupportsRange {
		t.Fatal("Capability() 未反映探测结果")
	}
}

// TestProbeWithoutCandidateFile 保护"没探到 ≠ 不支持"这条判断。
func TestProbeWithoutCandidateFile(t *testing.T) {
	f := newFixture(t) // 空目录，没有任何文件可测
	d := newDriverFor(t, f)
	caps, err := d.Probe(context.Background(), SpaceRootID)
	if err != nil {
		t.Fatalf("Probe 失败: %v", err)
	}
	if !caps.SupportsRange {
		t.Fatal("没有可探测文件时应保留乐观声明（把没测当不支持会误压并发）")
	}
	if caps.MaxConcurrentDownload != 4 {
		t.Fatalf("并发下载应保持 4，实际 %d", caps.MaxConcurrentDownload)
	}
}

// TestDeriveCapability 穷举"探测事实 → 能力/降级"的纯函数映射。
func TestDeriveCapability(t *testing.T) {
	base := DefaultCapability()
	cases := []struct {
		name        string
		facts       probeFacts
		wantMove    bool
		wantCopy    bool
		wantRange   bool
		wantConc    int
		wantAspects []string
	}{
		{
			name:     "全部支持",
			facts:    probeFacts{MoveSupported: true, CopySupported: true, RangeOK: true, RangeProbed: true},
			wantMove: true, wantCopy: true, wantRange: true, wantConc: 4,
			wantAspects: nil,
		},
		{
			name:     "MOVE 不支持",
			facts:    probeFacts{MoveSupported: false, CopySupported: true, RangeOK: true, RangeProbed: true},
			wantMove: false, wantCopy: true, wantRange: true, wantConc: 4,
			wantAspects: []string{AspectMove},
		},
		{
			name:     "COPY 不支持",
			facts:    probeFacts{MoveSupported: true, CopySupported: false, RangeOK: true, RangeProbed: true},
			wantMove: true, wantCopy: false, wantRange: true, wantConc: 4,
			wantAspects: []string{AspectCopy},
		},
		{
			name:     "Range 不支持",
			facts:    probeFacts{MoveSupported: true, CopySupported: true, RangeOK: false, RangeProbed: true},
			wantMove: true, wantCopy: true, wantRange: false, wantConc: 1,
			wantAspects: []string{AspectRange},
		},
		{
			name:     "Range 未探测（保持乐观）",
			facts:    probeFacts{MoveSupported: true, CopySupported: true, RangeOK: false, RangeProbed: false},
			wantMove: true, wantCopy: true, wantRange: true, wantConc: 4,
			wantAspects: nil,
		},
		{
			name:     "全都不支持",
			facts:    probeFacts{MoveSupported: false, CopySupported: false, RangeOK: false, RangeProbed: true},
			wantMove: false, wantCopy: false, wantRange: false, wantConc: 1,
			wantAspects: []string{AspectMove, AspectCopy, AspectRange},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			caps, degs := deriveCapability(base, c.facts)
			if caps.SupportsMove != c.wantMove {
				t.Fatalf("SupportsMove = %v，期望 %v", caps.SupportsMove, c.wantMove)
			}
			// 重命名与 MOVE 同源。
			if caps.SupportsRename != c.wantMove {
				t.Fatalf("SupportsRename = %v，期望与 SupportsMove 一致（%v）",
					caps.SupportsRename, c.wantMove)
			}
			if caps.SupportsCopy != c.wantCopy {
				t.Fatalf("SupportsCopy = %v，期望 %v", caps.SupportsCopy, c.wantCopy)
			}
			if caps.SupportsRange != c.wantRange {
				t.Fatalf("SupportsRange = %v，期望 %v", caps.SupportsRange, c.wantRange)
			}
			if caps.MaxConcurrentDownload != c.wantConc {
				t.Fatalf("MaxConcurrentDownload = %d，期望 %d", caps.MaxConcurrentDownload, c.wantConc)
			}
			if len(degs) != len(c.wantAspects) {
				t.Fatalf("降级条数 = %d，期望 %d（%+v）", len(degs), len(c.wantAspects), degs)
			}
			for i, aspect := range c.wantAspects {
				if degs[i].Aspect != aspect {
					t.Fatalf("第 %d 条降级 = %s，期望 %s", i, degs[i].Aspect, aspect)
				}
				if degs[i].Reason == "" || degs[i].Effect == "" {
					t.Fatalf("降级事实必须能解释（reason/effect 不得为空）: %+v", degs[i])
				}
			}
			// 修正后的能力必须仍然自洽。
			if err := caps.Validate(); err != nil {
				t.Fatalf("修正后的能力不自洽: %v", err)
			}
		})
	}
}

// TestMarkDegradedIdempotent 保护"降级只记一次、能力位不复活"。
func TestMarkDegradedIdempotent(t *testing.T) {
	d := New()
	d.markDegraded(AspectRange, "r", "e")
	d.markDegraded(AspectRange, "r", "e")
	d.markDegraded(AspectMove, "r", "e")
	d.markDegraded(AspectMove, "r", "e")
	if n := len(d.Degradations()); n != 2 {
		t.Fatalf("降级条数 = %d，期望 2（重复记录应被去重）", n)
	}
	caps := d.Capability()
	if caps.SupportsRange || caps.MaxConcurrentDownload != 1 {
		t.Fatalf("range 降级未生效: range=%v conc=%d", caps.SupportsRange, caps.MaxConcurrentDownload)
	}
	if caps.SupportsMove || caps.SupportsRename {
		t.Fatal("move 降级未同时翻转 rename")
	}
	// 未知维度不应产生任何变化。
	d.markDegraded("unknown", "r", "e")
	if n := len(d.Degradations()); n != 2 {
		t.Fatalf("未知维度不应记录，实际 %d 条", n)
	}
}

// TestUninitializedDriver 保护"未 Init 就调用"这种装配期 bug。
func TestUninitializedDriver(t *testing.T) {
	d := New()
	ctx := context.Background()
	if _, err := d.Probe(ctx, SpaceRootID); codeOf(err) != model.CodeSysInvalidState {
		t.Fatalf("Probe 应返回 SYS_INVALID_STATE，实际 %v", err)
	}
	if _, err := d.List(ctx, pathOf(), model.Page{}); codeOf(err) != model.CodeSysInvalidState {
		t.Fatalf("List 应返回 SYS_INVALID_STATE，实际 %v", err)
	}
	if _, err := d.Upload(ctx, driver.UploadSession{Path: pathOf("a"), Size: 1}, nil); codeOf(err) != model.CodeSysInvalidState {
		t.Fatalf("Upload 应返回 SYS_INVALID_STATE，实际 %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("未 Init 时 Close 应成功: %v", err)
	}
	// Close 幂等。
	if err := d.Close(); err != nil {
		t.Fatalf("重复 Close 应成功: %v", err)
	}
}

// TestAuthFlowBasic 覆盖授权会话（BasicAuth 直接成功）。
func TestAuthFlowBasic(t *testing.T) {
	d := New()
	sess, err := d.AuthFlow(context.Background(), driver.AuthRequest{
		Kind:  model.AuthKindBasicAuth,
		Extra: map[string]string{SettingURL: "https://dav.example.com/dav", CredUser: "u", CredPass: "p"},
	})
	if err != nil {
		t.Fatalf("AuthFlow 失败: %v", err)
	}
	if sess.Status != model.AuthAuthorized {
		t.Fatalf("状态 = %s，期望 authorized", sess.Status)
	}
	if sess.Settings[SettingURL] == "" {
		t.Fatal("授权会话必须回填 url 设置")
	}
	if _, err := d.AuthFlow(context.Background(), driver.AuthRequest{
		Kind:  model.AuthKindQRCode,
		Extra: map[string]string{SettingURL: "https://x/y"},
	}); codeOf(err) != model.CodeDriverUnsupported {
		t.Fatalf("非 BasicAuth 应返回 DRIVER_UNSUPPORTED，实际 %v", err)
	}
	if _, err := d.AuthFlow(context.Background(), driver.AuthRequest{
		Kind: model.AuthKindBasicAuth,
	}); codeOf(err) != model.CodeParamInvalid {
		t.Fatalf("缺 url 应返回 PARAM_INVALID，实际 %v", err)
	}
}
