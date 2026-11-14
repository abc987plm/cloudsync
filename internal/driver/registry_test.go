package driver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// validCaps 返回一份能通过 Validate() 的最小能力声明（矩阵/注册测试共用）。
func validCaps(id string) model.Capability {
	return model.Capability{
		DriveID:           id,
		DriveVer:          "1.0.0",
		SupportsMultipart: false,
		SupportsRange:     true,
		PathSeparator:     "/",
		MaxPathLen:        4096,
		MaxFileSize:       1 << 30,
		SingleShotMaxSize: 1 << 30,
		AccessMode:        model.AccessStandardProtocol,
		ProtocolContract:  model.ContractPublic,
		RiskLevel:         model.RiskLow,
	}.Normalize()
}

// metaOf 构造元信息。
func metaOf(id string, tier Tier, cat Category) Meta {
	return Meta{
		ID: id, Name: id + " 驱动", Version: "1.0.0",
		Tier: tier, Category: cat, RiskLevel: model.RiskLow,
		Provenance: Provenance{Origin: OriginSelf, License: LicenseMIT, Host: HostMain},
	}
}

// TestRegisterDescriptorValidation 注册期必须挡住坏声明（SDD §4.3 决策 1）。
func TestRegisterDescriptorValidation(t *testing.T) {
	cases := []struct {
		name string
		d    Descriptor
	}{
		{"空 ID", Descriptor{Meta: metaOf("", TierCore, CategoryDomesticMain), Caps: validCaps("x")}},
		{"空展示名", Descriptor{Meta: Meta{ID: "a", Tier: TierCore, Category: CategoryDomesticMain}, Caps: validCaps("a")}},
		{"非法分级", Descriptor{Meta: metaOf("a", Tier("bogus"), CategoryDomesticMain), Caps: validCaps("a")}},
		{"非法分类", Descriptor{Meta: metaOf("a", TierCore, Category("bogus")), Caps: validCaps("a")}},
		{"缺 Factory", Descriptor{Meta: metaOf("a", TierCore, CategoryDomesticMain), Caps: validCaps("a")}},
		{"MetadataOnly 带 Factory", Descriptor{
			Meta: metaOf("a", TierCore, CategoryDomesticMain), Caps: validCaps("a"),
			MetadataOnly: true, Factory: func() Driver { return &fakeBase{} },
		}},
		{"能力声明非法", Descriptor{
			Meta: metaOf("a", TierCore, CategoryDomesticMain),
			// MinChunkSize > MaxChunkSize 属结构性矛盾。
			Caps:    model.Capability{DriveID: "a", MinChunkSize: 8 << 20, MaxChunkSize: 1 << 20, PathSeparator: "/"}.Normalize(),
			Factory: func() Driver { return &fakeBase{} },
		}},
		{"能力语义矛盾", Descriptor{
			Meta: metaOf("a", TierCore, CategoryDomesticMain),
			// 声明多空间但只给 1 个空间 = 语义矛盾。
			Caps: model.Capability{
				DriveID: "a", PathSeparator: "/", MaxPathLen: 4096,
				SupportsMultiSpace: true,
				Spaces:             []model.SpaceSpec{{ID: "s1", PathSegment: "s1", Kind: model.SpacePersonal}},
			}.Normalize(),
			Factory: func() Driver { return &fakeBase{} },
		}},
	}
	for _, c := range cases {
		r := NewRegistry()
		if err := r.RegisterDescriptor(c.d); err == nil {
			t.Fatalf("%s: 应被注册期校验拒绝", c.name)
		}
		if r.Count() != 0 {
			t.Fatalf("%s: 注册失败的驱动不应进入注册表", c.name)
		}
	}
}

// TestRegisterDuplicate 重复注册必须报错；MustRegister 必须 panic。
func TestRegisterDuplicate(t *testing.T) {
	r := NewRegistry()
	d := Descriptor{
		Meta: metaOf("dup", TierCore, CategoryDomesticMain), Caps: validCaps("dup"),
		Factory: func() Driver { return &fakeBase{} },
	}
	if err := r.RegisterDescriptor(d); err != nil {
		t.Fatalf("首次注册失败: %v", err)
	}
	if err := r.RegisterDescriptor(d); err == nil {
		t.Fatal("重复注册应报错")
	} else if !containsSub([]byte(err.Error()), "重复注册") {
		t.Fatalf("错误信息应说明重复注册: %v", err)
	}
	defer func() {
		if rec := recover(); rec == nil {
			t.Fatal("MustRegister 重复注册应 panic")
		}
	}()
	r.MustRegister(d)
}

// TestRegistryQueries 校验 List/ListByTier/Get/Has/Count 与注册顺序。
func TestRegistryQueries(t *testing.T) {
	r := NewRegistry()
	order := []struct {
		id   string
		tier Tier
	}{
		{"b-core", TierCore}, {"a-core", TierCore}, {"opt", TierOptional}, {"exp", TierExperimental},
	}
	for _, o := range order {
		if err := r.RegisterDescriptor(Descriptor{
			Meta: metaOf(o.id, o.tier, CategoryDomesticMain), Caps: validCaps(o.id),
			Factory: func() Driver { return &fakeBase{} },
		}); err != nil {
			t.Fatalf("注册 %s 失败: %v", o.id, err)
		}
	}
	if r.Count() != len(order) {
		t.Fatalf("Count = %d，期望 %d", r.Count(), len(order))
	}
	// List 保持注册顺序（可断言，不随 map 迭代抖动）。
	metas := r.List()
	for i, o := range order {
		if metas[i].ID != o.id {
			t.Fatalf("List[%d] = %s，期望 %s", i, metas[i].ID, o.id)
		}
	}
	if got := r.ListByTier(TierCore); len(got) != 2 {
		t.Fatalf("core 分级应 2 个，实际 %d", len(got))
	}
	if _, ok := r.Get("opt"); !ok {
		t.Fatal("Get(opt) 应命中")
	}
	if _, ok := r.Get("nope"); ok {
		t.Fatal("Get(nope) 不应命中")
	}
	if !r.Has("exp") || r.Has("nope") {
		t.Fatal("Has 判定错误")
	}
}

// TestRegistryNew 校验实例化的三种失败路径与成功路径。
func TestRegistryNew(t *testing.T) {
	r := NewRegistry()
	// 正常驱动。
	if err := r.RegisterDescriptor(Descriptor{
		Meta: metaOf("ok", TierCore, CategoryDomesticMain), Caps: validCaps("ok"),
		Factory: func() Driver { return &fakeBase{} },
	}); err != nil {
		t.Fatalf("注册 ok 失败: %v", err)
	}
	// 仅元数据桩。
	if err := r.RegisterDescriptor(Descriptor{
		Meta: metaOf("stub", TierOptional, CategoryInternational),
		Caps: validCaps("stub"), MetadataOnly: true,
	}); err != nil {
		t.Fatalf("注册 stub 失败: %v", err)
	}
	// 工厂返回 nil。
	if err := r.RegisterDescriptor(Descriptor{
		Meta: metaOf("nilfactory", TierOptional, CategoryInternational), Caps: validCaps("nilfactory"),
		Factory: func() Driver { return nil },
	}); err != nil {
		t.Fatalf("注册 nilfactory 失败: %v", err)
	}
	// Init 失败的驱动。
	if err := r.RegisterDescriptor(Descriptor{
		Meta: metaOf("badinit", TierOptional, CategoryInternational), Caps: validCaps("badinit"),
		Factory: func() Driver { return &initFailDriver{} },
	}); err != nil {
		t.Fatalf("注册 badinit 失败: %v", err)
	}

	ctx := context.Background()
	if _, err := r.New(ctx, model.AccountConfig{DriveID: "unknown"}); model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("未知驱动应返回 CLOUD_NOT_FOUND，实际 %v", err)
	}
	if _, err := r.New(ctx, model.AccountConfig{DriveID: "stub"}); model.CodeOf(err) != model.CodeDriverUnsupported {
		t.Fatalf("元数据桩应返回 DRIVER_UNSUPPORTED，实际 %v", err)
	}
	if _, err := r.New(ctx, model.AccountConfig{DriveID: "nilfactory"}); model.CodeOf(err) != model.CodeSysInternal {
		t.Fatalf("nil 工厂应返回 SYS_INTERNAL，实际 %v", err)
	}
	if _, err := r.New(ctx, model.AccountConfig{DriveID: "badinit"}); model.CodeOf(err) != model.CodeAuthFailed {
		t.Fatalf("Init 失败应透传 AUTH_INVALID_CREDENTIAL，实际 %v", err)
	}
	d, err := r.New(ctx, model.AccountConfig{DriveID: "ok"})
	if err != nil {
		t.Fatalf("实例化 ok 失败: %v", err)
	}
	if _, wrapped := GuardedMeta(d); !wrapped {
		t.Fatal("New 返回的实例必须已被 Guard 包装")
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	if _, err := r.NewRaw("stub"); model.CodeOf(err) != model.CodeDriverUnsupported {
		t.Fatalf("NewRaw(元数据桩) 应返回 DRIVER_UNSUPPORTED，实际 %v", err)
	}
	if raw, err := r.NewRaw("ok"); err != nil || raw == nil {
		t.Fatalf("NewRaw(ok) 失败: %v", err)
	}
}

// TestMatrixSortAndJSON 校验矩阵排序（tier → id）与 JSON 结构。
func TestMatrixSortAndJSON(t *testing.T) {
	r := NewRegistry()
	// 故意乱序注册。
	items := []struct {
		id   string
		tier Tier
	}{
		{"zzz", TierExperimental}, {"min", TierCore}, {"abc", TierCore}, {"opt2", TierOptional},
	}
	for _, it := range items {
		if err := r.RegisterDescriptor(Descriptor{
			Meta: metaOf(it.id, it.tier, CategorySelfHosted), Caps: validCaps(it.id),
			Factory: func() Driver { return &fakeBase{} },
		}); err != nil {
			t.Fatalf("注册 %s 失败: %v", it.id, err)
		}
	}
	rows := r.Matrix()
	want := []string{"abc", "min", "opt2", "zzz"}
	if len(rows) != len(want) {
		t.Fatalf("矩阵行数 %d，期望 %d", len(rows), len(want))
	}
	for i, w := range want {
		if rows[i].ID != w {
			t.Fatalf("矩阵第 %d 行 = %s，期望 %s", i, rows[i].ID, w)
		}
	}
	// 同一 tier 内按 id 升序。
	if rows[0].Tier != TierCore || rows[1].Tier != TierCore {
		t.Fatalf("前两行应为 core，实际 %s/%s", rows[0].Tier, rows[1].Tier)
	}

	raw, err := r.MatrixJSON()
	if err != nil {
		t.Fatalf("MatrixJSON 失败: %v", err)
	}
	var parsed struct {
		Drivers []struct {
			ID   string `json:"id"`
			Caps struct {
				DriveID string `json:"driveId"`
			} `json:"caps"`
		} `json:"drivers"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("矩阵 JSON 无法解析: %v\n%s", err, raw)
	}
	if parsed.Count != 4 || len(parsed.Drivers) != 4 {
		t.Fatalf("count 不一致: %d/%d", parsed.Count, len(parsed.Drivers))
	}
	for _, d := range parsed.Drivers {
		if d.Caps.DriveID != d.ID {
			t.Fatalf("矩阵保留字 caps.driveId 与 id 不一致: %+v", d)
		}
	}
}

// initFailDriver 是 Init 必定失败的驱动（验证 New 的错误透传与资源回收）。
type initFailDriver struct{ fakeBase }

// Init 返回凭证错误。
func (d *initFailDriver) Init(ctx context.Context, cfg model.AccountConfig) error {
	return model.E(model.CodeAuthFailed, "初始化失败（测试用）")
}
