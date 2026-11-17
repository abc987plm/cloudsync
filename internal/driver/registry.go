package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/cloudsync/drive/internal/model"
)

// Descriptor 是一个驱动的注册描述。
//
// 为什么要 Caps 而不是在矩阵里"实例化驱动再问能力"：
// 实例化需要 Init（要凭证、要网络），而驱动目录页/能力矩阵必须在**没有任何账号**时
// 也能渲染（首次启动向导第 2 步就要显示 4 个驱动卡片与能力差异）。
type Descriptor struct {
	// Meta 是编译期元信息。
	Meta Meta `json:"meta"`
	// Caps 是该驱动的默认能力声明（编译期常量），注册时做强校验。
	Caps model.Capability `json:"caps"`
	// MetadataOnly 为 true 表示只注册元数据桩（不提供 Factory）：
	// 用于"目录里能看到但点不动"的驱动（增量设计 §5.2）。
	MetadataOnly bool `json:"metadataOnly"`
	// Factory 创建驱动实例；MetadataOnly=false 时必填。
	Factory func() Driver `json:"-"`
}

// Registry 是驱动注册表（编译期注册 + 只读查询）。
type Registry struct {
	mu    sync.RWMutex
	items map[string]Descriptor
	order []string
}

// NewRegistry 创建空的注册表（测试用；生产用 Default）。
func NewRegistry() *Registry {
	return &Registry{items: make(map[string]Descriptor, 8)}
}

// global 是进程内唯一的注册表。各驱动的 init() 通过 Register 把自己塞进来。
var global = NewRegistry()

// Register 把驱动注册到全局注册表（由各驱动的 init() 调用）。
//
// 重名注册**直接 panic**：驱动 ID 是虚拟路径第 1 段、索引键、能力缓存键，
// 重名会在运行期表现成"随机一个驱动接管了另一个驱动的请求"，极难排查。
// 编译期/启动期炸掉是唯一可接受的行为。
func Register(d Descriptor) { global.MustRegister(d) }

// Default 返回全局注册表。
func Default() *Registry { return global }

// MustRegister 注册一个驱动，遇错 panic（FR-11：新增驱动只需 1 个文件 + 1 次 Register）。
func (r *Registry) MustRegister(d Descriptor) {
	if err := r.RegisterDescriptor(d); err != nil {
		panic("driver: 注册失败: " + err.Error())
	}
}

// RegisterDescriptor 注册驱动并返回错误（单测用这个版本，避免 panic 打断测试）。
func (r *Registry) RegisterDescriptor(d Descriptor) error {
	if d.Meta.ID == "" {
		return fmt.Errorf("驱动 ID 不得为空")
	}
	if d.Meta.Name == "" {
		return fmt.Errorf("%s: 驱动展示名不得为空", d.Meta.ID)
	}
	if !d.Meta.Tier.IsValid() {
		return fmt.Errorf("%s: 非法分级 %q", d.Meta.ID, d.Meta.Tier)
	}
	if !d.Meta.Category.IsValid() {
		return fmt.Errorf("%s: 非法分类 %q", d.Meta.ID, d.Meta.Category)
	}
	if d.Factory == nil && !d.MetadataOnly {
		return fmt.Errorf("%s: 缺少 Factory（元数据桩请显式设置 MetadataOnly）", d.Meta.ID)
	}
	if d.MetadataOnly && d.Factory != nil {
		return fmt.Errorf("%s: MetadataOnly=true 时不得提供 Factory", d.Meta.ID)
	}
	// 能力声明的强校验在注册期做，坏声明不上线（SDD §4.3 决策 1）。
	d.Caps = d.Caps.Normalize()
	if d.Caps.DriveID == "" {
		d.Caps.DriveID = d.Meta.ID
	}
	if err := d.Caps.ValidateStructure(); err != nil {
		return err
	}
	if err := d.Caps.Validate(); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.items[d.Meta.ID]; dup {
		return fmt.Errorf("驱动 %q 重复注册", d.Meta.ID)
	}
	r.items[d.Meta.ID] = d
	r.order = append(r.order, d.Meta.ID)
	return nil
}

// List 返回全部驱动的元信息（按注册顺序，稳定可断言）。
func (r *Registry) List() []Meta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Meta, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.items[id].Meta)
	}
	return out
}

// ListByTier 返回指定分级的驱动元信息。
func (r *Registry) ListByTier(tier Tier) []Meta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Meta, 0, len(r.order))
	for _, id := range r.order {
		if r.items[id].Meta.Tier == tier {
			out = append(out, r.items[id].Meta)
		}
	}
	return out
}

// Get 返回驱动描述；ok=false 表示未注册。
func (r *Registry) Get(id string) (Descriptor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.items[id]
	return d, ok
}

// Has 判断驱动是否已注册。
func (r *Registry) Has(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.items[id]
	return ok
}

// Count 返回已注册驱动数量。
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.order)
}

// New 按账号配置创建并 Init 一个驱动实例。
//
// 返回的实例已被 Guard 包装：此后任何一次方法调用都被 panic 隔离。
// 驱动未知时返回 CLOUD_NOT_FOUND（openapi：驱动未知亦用此码，404）。
func (r *Registry) New(ctx context.Context, cfg model.AccountConfig) (Driver, error) {
	d, ok := r.Get(cfg.DriveID)
	if !ok {
		return nil, model.E(model.CodeCloudNotFound, "未知驱动: %s", cfg.DriveID)
	}
	if d.MetadataOnly || d.Factory == nil {
		return nil, model.E(model.CodeDriverUnsupported, "驱动 %s 仅有元数据桩，不支持实例化", cfg.DriveID)
	}
	inst := d.Factory()
	if inst == nil {
		return nil, model.E(model.CodeSysInternal, "驱动 %s 的工厂返回了 nil 实例", cfg.DriveID)
	}
	g := Guard(inst, GuardOptions{})
	if err := g.Init(ctx, cfg); err != nil {
		_ = g.Close() // Init 失败也要释放可能已分配的资源
		return nil, err
	}
	return g, nil
}

// NewRaw 创建**未包装**的驱动实例（仅驱动自身的单测与契约测试使用）。
func (r *Registry) NewRaw(id string) (Driver, error) {
	d, ok := r.Get(id)
	if !ok {
		return nil, model.E(model.CodeCloudNotFound, "未知驱动: %s", id)
	}
	if d.Factory == nil {
		return nil, model.E(model.CodeDriverUnsupported, "驱动 %s 不支持实例化", id)
	}
	return d.Factory(), nil
}

// MatrixRow 是能力矩阵的一行（GET /drivers/capability-matrix 的数据单元）。
type MatrixRow struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Tier         Tier     `json:"tier"`
	Category     Category `json:"category"`
	RiskLevel    string   `json:"riskLevel"`
	AccessMode   string   `json:"accessMode"`
	Contract     string   `json:"protocolContract"`
	License      string   `json:"license"`
	Origin       string   `json:"origin"`
	MultiSpace   bool     `json:"multiSpace"`
	MetadataOnly bool     `json:"metadataOnly"`
	// ThrottleVerdict 是限速徽标三态（服务端预计算：Capability.ThrottleVerdict(false)，
	// 矩阵 UI 直接渲染，杜绝前端再造判定逻辑；目录页无账号上下文 isMember 恒 false）。
	ThrottleVerdict model.ThrottleVerdict `json:"throttleVerdict"`
	Caps            model.Capability      `json:"caps"`
}

// Matrix 导出能力矩阵（按 tier → id 排序，输出稳定）。
func (r *Registry) Matrix() []MatrixRow {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rows := make([]MatrixRow, 0, len(r.order))
	for _, id := range r.order {
		d := r.items[id]
		rows = append(rows, MatrixRow{
			ID:           d.Meta.ID,
			Name:         d.Meta.Name,
			Version:      d.Meta.Version,
			Tier:         d.Meta.Tier,
			Category:     d.Meta.Category,
			RiskLevel:    d.Meta.RiskLevel.String(),
			AccessMode:   d.Caps.AccessMode.String(),
			Contract:     d.Caps.ProtocolContract.String(),
			License:      string(d.Meta.Provenance.License),
			Origin:       string(d.Meta.Provenance.Origin),
			MultiSpace:   d.Caps.SupportsMultiSpace,
			MetadataOnly: d.MetadataOnly,
			// ThrottleVerdict(false)：矩阵是账号无关的目录面，
			// isMember 恒 false（不可探测驱动短路返回 unknown）。
			ThrottleVerdict: d.Caps.ThrottleVerdict(false),
			Caps:            d.Caps,
		})
	}
	tierRank := map[Tier]int{TierCore: 0, TierOptional: 1, TierExperimental: 2}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Tier != rows[j].Tier {
			return tierRank[rows[i].Tier] < tierRank[rows[j].Tier]
		}
		return rows[i].ID < rows[j].ID
	})
	return rows
}

// MatrixJSON 导出能力矩阵 JSON（openapi 的 /drivers/capability-matrix 响应体）。
func (r *Registry) MatrixJSON() ([]byte, error) {
	rows := r.Matrix()
	raw, err := json.MarshalIndent(struct {
		Drivers []MatrixRow `json:"drivers"`
		Count   int         `json:"count"`
	}{Drivers: rows, Count: len(rows)}, "", "  ")
	if err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "序列化能力矩阵失败")
	}
	return raw, nil
}
