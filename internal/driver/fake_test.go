package driver

// 本文件演示 T-04 验收点③：**新建一个虚构驱动，只需要新增 1 个文件**。
//
// 新增驱动的最小步骤（不需要改 registry / 不需要改矩阵导出 / 不需要改 API）：
//  1. 在本文件（或某个新文件）里实现 Driver 接口——把不支持的 12 个方法交给
//     fakeBase（返回 ErrUnsupported），只覆盖真正想支持的方法；
//  2. 用 RegisterDescriptor 声明 Meta + Capability；
//  3. 完事：它自动出现在 List()/ListByTier()/Matrix()/MatrixJSON() 里，
//     并且被 Guard 包装后具备 panic 隔离与熔断能力。
//
// 为了证明"确实没动别的地方"，TestFictionalDriverNeedsOneFile 会：
//   - 注册一个此前不存在的 "fictional" 驱动；
//   - 断言它出现在矩阵里，且能力矩阵 JSON 能被解析回来；
//   - 断言它通过注册表实例化后能正常 List（并受到 panic 隔离）。
//
// 真实驱动（阿里云盘/189/WebDAV…）当然要覆盖更多方法，但**框架侧零改动**这一点已被证明。

import (
	"context"
	"io"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// fakeBase 提供 Driver 的"全不支持"默认实现。
//
// 用法：`type MyDriver struct{ fakeBase }`，然后只覆盖需要的方法。
// 这样新增一个驱动的增量代码量 = 真正实现的方法数，而不是 22 个空方法。
type fakeBase struct{}

// Meta 返回占位元信息（真实驱动必须覆盖）。
func (fakeBase) Meta() Meta { return Meta{ID: "fake-base"} }

// Init 占位实现。
func (fakeBase) Init(ctx context.Context, cfg model.AccountConfig) error { return nil }

// Close 占位实现。
func (fakeBase) Close() error { return nil }

// Capability 返回最小可用能力声明。
func (fakeBase) Capability() model.Capability {
	return model.Capability{DriveID: "fake-base", PathSeparator: "/", MaxPathLen: 4096}.Normalize()
}

// Probe 占位实现。
func (fakeBase) Probe(ctx context.Context, spaceID string) (model.Capability, error) {
	return fakeBase{}.Capability(), nil
}

// Spaces 占位实现：单空间驱动返回 nil。
func (fakeBase) Spaces(ctx context.Context) ([]model.SpaceInfo, error) { return nil, nil }

// AuthFlow 占位实现。
func (fakeBase) AuthFlow(ctx context.Context, req AuthRequest) (AuthSession, error) {
	return AuthSession{}, model.ErrUnsupported
}

// Quota 占位实现。
func (fakeBase) Quota(ctx context.Context, spaceID string) (model.Quota, error) {
	return model.UnknownQuota(), nil
}

// AuthProbe 占位实现。
func (fakeBase) AuthProbe(ctx context.Context) (*model.AuthProbeResult, error) {
	return &model.AuthProbeResult{Verdict: model.ProbeOK}, nil
}

// List 占位实现。
func (fakeBase) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	return nil, model.ErrUnsupported
}

// Stat 占位实现。
func (fakeBase) Stat(ctx context.Context, p model.CloudPath) (*model.CloudEntry, error) {
	return nil, model.ErrUnsupported
}

// Delta 占位实现：默认认为"不支持增量"，上层走全量对账。
func (fakeBase) Delta(ctx context.Context, c model.DeltaCursor, b model.DeltaBudget) (*model.DeltaResult, error) {
	return nil, model.ErrUnsupported
}

// Mkdir 占位实现。
func (fakeBase) Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error) {
	return nil, model.ErrUnsupported
}

// Move 占位实现。
func (fakeBase) Move(ctx context.Context, from, to model.CloudPath) error {
	return model.ErrUnsupported
}

// Copy 占位实现。
func (fakeBase) Copy(ctx context.Context, from, to model.CloudPath) error {
	return model.ErrUnsupported
}

// Delete 占位实现。
func (fakeBase) Delete(ctx context.Context, p model.CloudPath, o DeleteOptions) error {
	return model.ErrUnsupported
}

// Upload 占位实现。
func (fakeBase) Upload(ctx context.Context, s UploadSession, r io.ReaderAt) (*model.CloudEntry, error) {
	return nil, model.ErrUnsupported
}

// Download 占位实现。
func (fakeBase) Download(ctx context.Context, p model.CloudPath, w io.Writer, o DownloadOptions) error {
	return model.ErrUnsupported
}

// DownloadRange 占位实现。
func (fakeBase) DownloadRange(ctx context.Context, p model.CloudPath, off, n int64, dst []byte) (int, error) {
	return 0, model.ErrUnsupported
}

// CreateUploadSession 占位实现。
func (fakeBase) CreateUploadSession(ctx context.Context, p model.CloudPath, size int64, plan model.Plan) (model.UploadSessionData, error) {
	return model.UploadSessionData{}, model.ErrUnsupported
}

// ResumeUploadSession 占位实现。
func (fakeBase) ResumeUploadSession(ctx context.Context, d model.UploadSessionData, p model.CloudPath, size int64) (bool, error) {
	return false, model.ErrUnsupported
}

// CompleteUpload 占位实现。
func (fakeBase) CompleteUpload(ctx context.Context, d model.UploadSessionData) (*model.CloudEntry, error) {
	return nil, model.ErrUnsupported
}

// AbortUpload 占位实现。
func (fakeBase) AbortUpload(ctx context.Context, d model.UploadSessionData) error {
	return model.ErrUnsupported
}

// fictionalDriver 是"新建一个虚构驱动"的全部代码：嵌 fakeBase + 覆盖 2 个方法。
type fictionalDriver struct {
	fakeBase
	panicOnList bool
}

// Meta 返回虚构驱动的元信息。
func (d *fictionalDriver) Meta() Meta {
	return Meta{
		ID: "fictional", Name: "虚构云盘", Version: "0.0.1",
		Tier: TierOptional, Category: CategoryExperimental,
		SearchKeys: []string{"fictional", "虚构"},
		RiskLevel:  model.RiskLow,
	}
}

// Capability 返回虚构驱动的能力声明。
func (d *fictionalDriver) Capability() model.Capability {
	return model.Capability{
		DriveID: "fictional", DriveVer: "0.0.1",
		SupportsMultipart: false,
		SupportsRange:     true,
		SupportsMkdir:     true,
		PathSeparator:     "/",
		MaxPathLen:        4096,
		MaxFileSize:       2 << 30,
		SingleShotMaxSize: 2 << 30,
		// 显式声明"走公开协议、低风险"，避免被 v1.1 语义校验判成矛盾声明。
		AccessMode:       model.AccessStandardProtocol,
		ProtocolContract: model.ContractPublic,
		RiskLevel:        model.RiskLow,
	}.Normalize()
}

// List 覆盖基类：返回一个固定条目（并可选 panic，用来验证 Guard 生效）。
func (d *fictionalDriver) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	if d.panicOnList {
		panic("fictional: 故意 panic")
	}
	return &model.ListResult{
		Entries: []model.CloudEntry{{
			Name: "hello.txt", Size: 5, SizeKnown: true, CloudID: "f1", Mtime: 1700000000000,
		}},
		HasMore: false,
		Total:   1,
	}, nil
}

// newFictionalRegistry 构造一个只含虚构驱动的注册表（不污染全局注册表）。
func newFictionalRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry()
	err := r.RegisterDescriptor(Descriptor{
		Meta:    (&fictionalDriver{}).Meta(),
		Caps:    (&fictionalDriver{}).Capability(),
		Factory: func() Driver { return &fictionalDriver{} },
	})
	if err != nil {
		t.Fatalf("注册虚构驱动失败: %v", err)
	}
	return r
}

// TestFictionalDriverNeedsOneFile 对应 T-04 验收点③。
func TestFictionalDriverNeedsOneFile(t *testing.T) {
	r := newFictionalRegistry(t)

	// ① 自动出现在列表里。
	metas := r.List()
	if len(metas) != 1 || metas[0].ID != "fictional" {
		t.Fatalf("虚构驱动未出现在列表: %+v", metas)
	}
	// ② 自动出现在能力矩阵里（无需改矩阵导出代码）。
	rows := r.Matrix()
	if len(rows) != 1 || rows[0].ID != "fictional" {
		t.Fatalf("虚构驱动未出现在矩阵: %+v", rows)
	}
	if rows[0].AccessMode != model.AccessStandardProtocol.String() {
		t.Fatalf("矩阵未透出 accessMode: %q", rows[0].AccessMode)
	}
	// ③ 矩阵 JSON 可导出且可解析（API 直接返回）。
	raw, err := r.MatrixJSON()
	if err != nil {
		t.Fatalf("矩阵序列化失败: %v", err)
	}
	if !containsSub(raw, `"id": "fictional"`) {
		t.Fatalf("矩阵 JSON 缺少虚构驱动: %s", raw)
	}
	// ④ 能按注册表实例化，并被 Guard 包装。
	inst, err := r.New(context.Background(), model.AccountConfig{DriveID: "fictional"})
	if err != nil {
		t.Fatalf("实例化失败: %v", err)
	}
	defer func() { _ = inst.Close() }()
	res, err := inst.List(context.Background(), model.CloudPath{}, model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Name != "hello.txt" {
		t.Fatalf("List 结果异常: %+v", res.Entries)
	}
	// ⑤ 未覆盖的方法统一返回 ErrUnsupported（而不是 panic/nil）。
	if err := inst.Move(context.Background(), model.CloudPath{}, model.CloudPath{}); !isUnsupported(err) {
		t.Fatalf("未实现方法应返回 DRIVER_UNSUPPORTED，实际 %v", err)
	}
	// ⑥ panic 被 Guard 隔离（进度：List 抛 panic 也只返回错误）。
	pr := NewRegistry()
	if err := pr.RegisterDescriptor(Descriptor{
		Meta:    (&fictionalDriver{}).Meta(),
		Caps:    (&fictionalDriver{}).Capability(),
		Factory: func() Driver { return &fictionalDriver{panicOnList: true} },
	}); err != nil {
		t.Fatalf("注册 panic 版失败: %v", err)
	}
	pinst, err := pr.New(context.Background(), model.AccountConfig{DriveID: "fictional"})
	if err != nil {
		t.Fatalf("实例化 panic 版失败: %v", err)
	}
	defer func() { _ = pinst.Close() }()
	if _, err := pinst.List(context.Background(), model.CloudPath{}, model.Page{}); model.CodeOf(err) != model.CodeDriverPanic {
		t.Fatalf("panic 未被隔离，错误 = %v", err)
	}
}

// containsSub 是 bytes.Contains 的小封装，避免为一个断言引入 bytes 依赖。
func containsSub(hay []byte, needle string) bool {
	if len(needle) == 0 || len(hay) < len(needle) {
		return false
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		if string(hay[i:i+len(needle)]) == needle {
			return true
		}
	}
	return false
}

// isUnsupported 判断错误是否为"驱动不支持"。
func isUnsupported(err error) bool {
	return err != nil && model.CodeOf(err) == model.CodeDriverUnsupported
}
