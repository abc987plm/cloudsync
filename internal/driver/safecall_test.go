package driver

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// panicDriver 是一个"必定 panic"的假驱动，用来验证 SafeCall/Guard 的隔离效果。
// 只实现 Driver 接口必需的方法，其余方法返回 nil（编译期由接口约束保证）。
type panicDriver struct {
	mu       sync.Mutex
	panics   int
	delay    time.Duration
	panicOn  string
	recoverd bool
}

func (p *panicDriver) maybePanic(op string) {
	p.mu.Lock()
	p.panics++
	p.mu.Unlock()
	if p.panicOn != "delta" && op == "delta" && p.panicOn == "" {
		// 默认只让 Delta panic，其余方法正常返回。
	}
	if p.panicOn == op || (p.panicOn == "" && op == "delta") {
		panic("boom: " + op)
	}
}

func (p *panicDriver) Meta() Meta {
	return Meta{ID: "panic", Name: "panic driver", Version: "1.0.0",
		Tier: TierOptional, Category: CategoryExperimental}
}

func (p *panicDriver) Init(ctx context.Context, cfg model.AccountConfig) error { return nil }
func (p *panicDriver) Close() error                                            { return nil }

func (p *panicDriver) Capability() model.Capability {
	return model.Capability{DriveID: "panic", PathSeparator: "/"}.Normalize()
}

func (p *panicDriver) Probe(ctx context.Context, spaceID string) (model.Capability, error) {
	p.maybePanic("probe")
	return p.Capability(), nil
}

func (p *panicDriver) Spaces(ctx context.Context) ([]model.SpaceInfo, error) {
	p.maybePanic("spaces")
	return nil, nil
}

func (p *panicDriver) AuthFlow(ctx context.Context, req AuthRequest) (AuthSession, error) {
	p.maybePanic("authflow")
	return AuthSession{}, nil
}

func (p *panicDriver) Quota(ctx context.Context, spaceID string) (model.Quota, error) {
	p.maybePanic("quota")
	return model.UnknownQuota(), nil
}

func (p *panicDriver) AuthProbe(ctx context.Context) (*model.AuthProbeResult, error) {
	p.maybePanic("authprobe")
	return &model.AuthProbeResult{Verdict: model.ProbeOK}, nil
}

func (p *panicDriver) List(ctx context.Context, dir model.CloudPath, page model.Page) (*model.ListResult, error) {
	p.maybePanic("list")
	return &model.ListResult{}, nil
}

func (p *panicDriver) Stat(ctx context.Context, cp model.CloudPath) (*model.CloudEntry, error) {
	p.maybePanic("stat")
	return &model.CloudEntry{}, nil
}

func (p *panicDriver) Delta(ctx context.Context, c model.DeltaCursor, b model.DeltaBudget) (*model.DeltaResult, error) {
	p.maybePanic("delta")
	return &model.DeltaResult{}, nil
}

func (p *panicDriver) Mkdir(ctx context.Context, dir model.CloudPath, name string) (*model.CloudEntry, error) {
	p.maybePanic("mkdir")
	return &model.CloudEntry{}, nil
}

func (p *panicDriver) Move(ctx context.Context, from, to model.CloudPath) error {
	p.maybePanic("move")
	return nil
}

func (p *panicDriver) Copy(ctx context.Context, from, to model.CloudPath) error {
	p.maybePanic("copy")
	return nil
}

func (p *panicDriver) Delete(ctx context.Context, cp model.CloudPath, o DeleteOptions) error {
	p.maybePanic("delete")
	return nil
}

func (p *panicDriver) Upload(ctx context.Context, s UploadSession, r io.ReaderAt) (*model.CloudEntry, error) {
	p.maybePanic("upload")
	return &model.CloudEntry{}, nil
}

func (p *panicDriver) Download(ctx context.Context, cp model.CloudPath, w io.Writer, o DownloadOptions) error {
	p.maybePanic("download")
	return nil
}

func (p *panicDriver) DownloadRange(ctx context.Context, cp model.CloudPath, off, n int64, dst []byte) (int, error) {
	p.maybePanic("downloadrange")
	return 0, nil
}

func (p *panicDriver) CreateUploadSession(ctx context.Context, cp model.CloudPath, size int64, plan model.Plan) (model.UploadSessionData, error) {
	p.maybePanic("createuploadsession")
	return model.UploadSessionData{}, nil
}

func (p *panicDriver) ResumeUploadSession(ctx context.Context, d model.UploadSessionData, cp model.CloudPath, size int64) (bool, error) {
	p.maybePanic("resumeuploadsession")
	return false, nil
}

func (p *panicDriver) CompleteUpload(ctx context.Context, d model.UploadSessionData) (*model.CloudEntry, error) {
	p.maybePanic("completeupload")
	return &model.CloudEntry{}, nil
}

func (p *panicDriver) AbortUpload(ctx context.Context, d model.UploadSessionData) error {
	p.maybePanic("abortupload")
	return nil
}

// TestSafeCallRecoversPanic 对应 T-04 验收点①：panic 必须转成 DRIVER_PANIC 而不是带走进程。
func TestSafeCallRecoversPanic(t *testing.T) {
	err := SafeCall(func() error { panic("空指针模拟") })
	if err == nil {
		t.Fatal("panic 应转成错误")
	}
	if got := model.CodeOf(err); got != model.CodeDriverPanic {
		t.Fatalf("错误码 = %s，期望 %s", got, model.CodeDriverPanic)
	}
	var ae *model.AppError
	if !errors.As(err, &ae) {
		t.Fatalf("应能 As 成 *AppError，实际 %T", err)
	}
	if ae.Cause == nil || !strings.Contains(ae.Cause.Error(), "panic") {
		t.Fatalf("Cause 应包含 panic 栈，实际 %v", ae.Cause)
	}
}

// TestSafeCallPassesError 正常返回时 SafeCall 不得改写错误。
func TestSafeCallPassesError(t *testing.T) {
	want := model.E(model.CodeCloudNotFound, "没找到")
	if got := SafeCall(func() error { return want }); !errors.Is(got, want) {
		t.Fatalf("SafeCall 改写了错误: %v", got)
	}
	if err := SafeCall(func() error { return nil }); err != nil {
		t.Fatalf("nil 错误被改写: %v", err)
	}
}

// TestSafeCallCtxTimeout 超时必须生效，且已有 deadline 时不被默认值覆盖。
func TestSafeCallCtxTimeout(t *testing.T) {
	start := time.Now()
	err := SafeCallCtx(context.Background(), 30*time.Millisecond, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
			return nil
		}
	})
	if err == nil {
		t.Fatal("超时应返回错误")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("超时未生效，耗时 %s", d)
	}

	// 自带 500ms deadline 时，即使传入 30ms 也不该提前取消。
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start = time.Now()
	_ = SafeCallCtx(ctx, 30*time.Millisecond, func(c context.Context) error {
		time.Sleep(60 * time.Millisecond)
		return nil
	})
	if d := time.Since(start); d < 55*time.Millisecond {
		t.Fatalf("调用方 deadline 被覆盖，只用了 %s", d)
	}
}

// TestGuardConvertsPanic Per-method panic 都必须被 Guard 拦住，且指标计数正确。
func TestGuardConvertsPanic(t *testing.T) {
	inner := &panicDriver{}
	stats := NewStats()
	g := Guard(inner, GuardOptions{Stats: stats})

	if _, err := g.Delta(context.Background(), model.DeltaCursor{}, model.DeltaBudget{}); err == nil {
		t.Fatal("Delta panic 应转成错误")
	} else if model.CodeOf(err) != model.CodeDriverPanic {
		t.Fatalf("错误码 = %s", model.CodeOf(err))
	}
	if _, err := g.List(context.Background(), model.CloudPath{}, model.Page{}); err != nil {
		t.Fatalf("List 不应失败: %v", err)
	}
	var found bool
	for _, s := range stats.Snapshot() {
		if s.Op == "Delta" {
			found = true
			if s.Calls != 1 || s.Panics != 1 || s.Errors != 1 {
				t.Fatalf("Delta 指标异常: %+v", s)
			}
		}
	}
	if !found {
		t.Fatal("指标里缺少 Delta 记录")
	}
}

// TestGuardBreakerDisables 对应 T-04 验收点②：连续 3 次 panic 后熔断 30 分钟。
func TestGuardBreakerDisables(t *testing.T) {
	inner := &panicDriver{panicOn: "move"}
	br := NewBreaker()
	g := Guard(inner, GuardOptions{Breaker: br})

	for i := 0; i < panicDisableThreshold; i++ {
		err := g.Move(context.Background(), model.CloudPath{}, model.CloudPath{})
		if model.CodeOf(err) != model.CodeDriverPanic {
			t.Fatalf("第 %d 次调用错误码 = %s", i+1, model.CodeOf(err))
		}
	}
	streak, until := br.State()
	if streak != 0 || until.IsZero() {
		t.Fatalf("熔断未生效: streak=%d until=%v", streak, until)
	}
	// 熔断后连"正常方法"也应被拒绝，且驱动方法不会被调用。
	before := inner.panics
	err := g.Move(context.Background(), model.CloudPath{}, model.CloudPath{})
	if model.CodeOf(err) != model.CodeDriverPanicDisabled {
		t.Fatalf("熔断后错误码 = %s，期望 %s", model.CodeOf(err), model.CodeDriverPanicDisabled)
	}
	if inner.panics != before {
		t.Fatal("熔断后不应再调用驱动内部方法")
	}
	// Meta 与 Capability 必须旁路熔断，否则连 UI 都拿不到驱动身份。
	if g.Meta().ID != "panic" {
		t.Fatal("Meta 应旁路熔断")
	}
	if g.Capability().DriveID != "panic" {
		t.Fatal("Capability 应旁路熔断")
	}
	// 手动复位后恢复。
	br.Reset()
	if err := br.Allow(); err != nil {
		t.Fatalf("Reset 后应放行: %v", err)
	}
}

// TestBreakerExpiry 用可注入时钟验证熔断到期自动放行。
func TestBreakerExpiry(t *testing.T) {
	br := NewBreaker()
	now := time.Now()
	br.now = func() time.Time { return now }
	for i := 0; i < panicDisableThreshold; i++ {
		br.Record(true)
	}
	if err := br.Allow(); model.CodeOf(err) != model.CodeDriverPanicDisabled {
		t.Fatalf("应处于熔断: %v", err)
	}
	now = now.Add(panicDisableDuration + time.Second)
	if err := br.Allow(); err != nil {
		t.Fatalf("熔断到期后应放行: %v", err)
	}
	// 成功调用会清零连击。
	br.Record(true)
	br.Record(true)
	br.Record(false)
	streak, _ := br.State()
	if streak != 0 {
		t.Fatalf("成功调用应清零连击，实际 %d", streak)
	}
}

// TestStatsHistogram 校验 P50/P95/Max 的直方图计算。
func TestStatsHistogram(t *testing.T) {
	s := NewStats()
	for i := 1; i <= 100; i++ {
		s.observe("List", time.Duration(i)*time.Millisecond, nil, false)
	}
	snap := s.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("应有 1 条记录，实际 %d", len(snap))
	}
	o := snap[0]
	if o.Op != "List" || o.Calls != 100 || o.Errors != 0 {
		t.Fatalf("基础计数异常: %+v", o)
	}
	if o.P50Ms < 49 || o.P50Ms > 52 {
		t.Fatalf("P50 = %.2f，期望 ~50", o.P50Ms)
	}
	if o.P95Ms < 94 || o.P95Ms > 97 {
		t.Fatalf("P95 = %.2f，期望 ~95", o.P95Ms)
	}
	if o.MaxMs < 99 {
		t.Fatalf("Max = %.2f，期望 ~100", o.MaxMs)
	}
	if o.AvgMs < 50 || o.AvgMs > 51 {
		t.Fatalf("Avg = %.2f，期望 ~50.5", o.AvgMs)
	}
	// 环形缓冲上限：写入超过 512 次后样本数被截断，但计数继续累加。
	for i := 0; i < statsSampleSize+10; i++ {
		s.observe("List", time.Millisecond, nil, false)
	}
	snap = s.Snapshot()
	if snap[0].Calls != int64(100+statsSampleSize+10) {
		t.Fatalf("累加计数异常: %d", snap[0].Calls)
	}
}

// TestGuardedMeta 校验包装器元信息提取。
func TestGuardedMeta(t *testing.T) {
	inner := &panicDriver{}
	g := Guard(inner, GuardOptions{})
	m, ok := GuardedMeta(g)
	if !ok || m.ID != "panic" {
		t.Fatalf("GuardedMeta 失败: %+v %v", m, ok)
	}
	if _, ok := GuardedMeta(inner); ok {
		t.Fatal("未包装的驱动不应返回 true")
	}
}
