// Package mock 提供一个内存实现的假驱动（NFR-54）。
//
// 用途：
//   - 单测与契约测试：不依赖网络就能跑通 List/Stat/Mkdir/Move/Copy/Delete/Upload/Download 全接口；
//   - 故障注入：可配置"第 N 次调用返回 429/401"、"sleep N ms"、"panic"，
//     用来验证重试、退避、熔断与 panic 隔离（T-08/T-09 与后续 QA 全靠它）；
//   - UI 演示与压测：可批量生成 N 个文件。
//
// 注册：见同目录 register.go（导入本包即在 init() 里登记到全局注册表，
// 由 internal/driver/all 空白导入拉入；测试也可直接用 driver.NewRegistry() 自行登记）。
package mock

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// DriverID 是假驱动的固定 ID。
const DriverID = "mock"

// Fault 是一条故障注入规则。
type Fault struct {
	// Method 是方法名（如 "List"）；空串表示任意方法。
	Method string
	// OnCall 是"第几次调用"（1 基）；0 表示每次都触发。
	OnCall int
	// Sleep 是触发时先睡多久（用来模拟慢响应/超时）。
	Sleep time.Duration
	// Panic 为 true 时直接 panic（验证 SafeCall 隔离）。
	Panic bool
	// Code 非空时返回该错误码。
	Code model.Code
	// RetryAfter 会写入错误的 Retry-After 字段。
	RetryAfter time.Duration
	// BizCode 写入错误的业务码（用于验证 errmap）。
	BizCode string
}

// Options 是假驱动的构造参数。
type Options struct {
	// InitialFiles 是初始文件列表（relPath → 元数据）。目录以 "/" 结尾。
	InitialFiles []SeedFile
	// SeedCount 是批量生成的测试文件数（生成到 "/seed" 目录下）。
	SeedCount int
	// Quota 是返回的配额；零值表示未知。
	Quota model.Quota
	// Spaces 是空间声明；为空表示单空间驱动。
	Spaces []model.SpaceSpec
	// Caps 可覆盖默认能力；零值字段会被默认值填补。
	Caps model.Capability
	// Faults 是故障注入规则。
	Faults []Fault
}

// SeedFile 是初始文件描述。
type SeedFile struct {
	// Path 是账号内相对路径；以 "/" 结尾表示目录。
	Path string
	// Size 是文件字节数（内容为零字节，按需生成）。
	Size int64
	// Content 非空时作为真实内容（用于下载/哈希断言）。
	Content []byte
}

// entry 是内存中的一个条目。
type entry struct {
	ent     model.CloudEntry
	content []byte
}

// Driver 是内存假驱动。
type Driver struct {
	mu       sync.RWMutex
	cfg      model.AccountConfig
	caps     model.Capability
	entries  map[string]*entry
	faults   []Fault
	counters map[string]int
	sessions map[string]*session
	quota    model.Quota
	closed   bool
	// uploaded 记录通过 Upload/PutPart 写入的会话字节。
	now func() time.Time
}

// session 是分片上传会话。
type session struct {
	data  model.UploadSessionData
	parts map[int32][]byte
}

// DefaultCapability 返回假驱动的默认能力声明（必须通过 Capability.Validate()）。
func DefaultCapability() model.Capability {
	caps := model.Capability{
		DriveID:               DriverID,
		DriveVer:              "1.0.0",
		SupportsMultipart:     true,
		MinChunkSize:          1 << 20, // 1MB
		MaxChunkSize:          8 << 20, // 8MB
		ChunkSizeAlignment:    1,
		MaxChunks:             10000,
		MaxFileSize:           64 << 30, // 64GB（必须 ≥ MaxChunks×MaxChunkSize = 78GB？见下）
		SingleShotMaxSize:     4 << 20,  // 4MB
		SupportsRange:         true,
		RangeGranularity:      0,
		SupportsMove:          true,
		SupportsCopy:          true,
		SupportsRename:        true,
		SupportsMkdir:         true,
		SupportsHash:          true,
		HashAlgo:              "sha256",
		SupportsQuota:         true,
		SupportsTrash:         true,
		MaxConcurrentUpload:   2,
		MaxConcurrentDownload: 2,
		MaxConcurrentMeta:     4,
		CaseSensitive:         true,
		MaxPathLen:            4096,
		PathSeparator:         "/",
		MaxDirDepth:           64,
		AccessMode:            model.AccessStandardProtocol,
		ProtocolContract:      model.ContractPublic,
		RiskLevel:             model.RiskLow,
	}
	// 容量自洽：10000 × 8MB = 78GB ≥ 64GB，满足 Validate() 第 9 条。
	return caps.Normalize()
}

// Descriptor 返回假驱动的注册描述。
func Descriptor() driver.Descriptor {
	return driver.Descriptor{
		Meta: driver.Meta{
			ID:         DriverID,
			Name:       "内存假驱动（测试用）",
			Version:    "1.0.0",
			AuthKinds:  []model.AuthKind{model.AuthKindBasicAuth},
			Tier:       driver.TierExperimental,
			Category:   driver.CategoryExperimental,
			SearchKeys: []string{"mock", "测试", "假驱动"},
			RiskLevel:  model.RiskLow,
			Credential: model.CredentialPolicy{Kind: model.CredStaticSecret},
			Provenance: driver.Provenance{
				Origin:  driver.OriginSelf,
				License: driver.LicenseMIT,
				Host:    driver.HostMain,
			},
		},
		Caps:    DefaultCapability(),
		Factory: func() driver.Driver { return New(Options{}) },
	}
}

// New 创建一个内存假驱动。
func New(opts Options) *Driver {
	caps := opts.Caps
	if caps.DriveID == "" {
		caps = DefaultCapability()
	}
	if opts.Spaces != nil {
		caps.Spaces = opts.Spaces
	}
	caps.SupportsMultiSpace = len(caps.Spaces) > 1
	caps = caps.Normalize()

	d := &Driver{
		caps:     caps,
		entries:  make(map[string]*entry, len(opts.InitialFiles)+opts.SeedCount+8),
		faults:   append([]Fault(nil), opts.Faults...),
		counters: make(map[string]int, 32),
		sessions: make(map[string]*session, 4),
		quota:    opts.Quota,
		now:      time.Now,
	}
	if d.quota.Total == 0 {
		d.quota = model.UnknownQuota()
	}
	// 根目录永远存在。
	d.putEntry("", model.CloudEntry{Name: "", IsDir: true, Mtime: d.now().UnixMilli(), CloudID: "root"}, nil)
	for _, f := range opts.InitialFiles {
		d.seed(f)
	}
	for i := 0; i < opts.SeedCount; i++ {
		name := fmt.Sprintf("seed/file%05d.txt", i)
		d.seed(SeedFile{Path: name, Size: int64(i % 4096)})
	}
	return d
}

// seed 写入一条初始条目（自动补父目录）。
func (d *Driver) seed(f SeedFile) {
	path := strings.TrimSuffix(f.Path, "/")
	isDir := strings.HasSuffix(f.Path, "/")
	d.ensureParents(path)
	ent := model.CloudEntry{
		Name:      baseName(path),
		IsDir:     isDir,
		Size:      f.Size,
		SizeKnown: true,
		Mtime:     d.now().UnixMilli(),
		CloudID:   "id:" + path,
	}
	var content []byte
	if f.Content != nil && !isDir {
		content = append([]byte(nil), f.Content...)
		ent.Size = int64(len(content))
	}
	d.putEntry(path, ent, content)
}

// ensureParents 确保 path 的所有祖先目录存在。
func (d *Driver) ensureParents(path string) {
	segs := strings.Split(path, "/")
	for i := 1; i < len(segs); i++ {
		parent := strings.Join(segs[:i], "/")
		d.mu.RLock()
		_, exists := d.entries[parent]
		d.mu.RUnlock()
		if exists {
			continue
		}
		d.putEntry(parent, model.CloudEntry{
			Name: baseName(parent), IsDir: true, SizeKnown: true,
			Mtime: d.now().UnixMilli(), CloudID: "id:" + parent,
		}, nil)
	}
}

// putEntry 在指定路径写入（或覆盖）条目。
func (d *Driver) putEntry(path string, ent model.CloudEntry, content []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries[path] = &entry{ent: ent, content: content}
}

// baseName 返回路径最后一段。
func baseName(p string) string {
	if p == "" {
		return ""
	}
	if idx := strings.LastIndex(p, "/"); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

// ---- 故障注入 ----

// inject 检查是否命中故障规则。
func (d *Driver) inject(ctx context.Context, method string) error {
	d.mu.Lock()
	d.counters[method]++
	n := d.counters[method]
	faults := d.faults
	d.mu.Unlock()

	for _, f := range faults {
		if f.Method != "" && f.Method != method {
			continue
		}
		if f.OnCall != 0 && f.OnCall != n {
			continue
		}
		if f.Sleep > 0 {
			t := time.NewTimer(f.Sleep)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return model.Wrap(model.CodeNetTimeout, ctx.Err(), "注入的延迟被取消")
			}
		}
		if f.Panic {
			panic(fmt.Sprintf("mock: 注入 panic @ %s 第 %d 次调用", method, n))
		}
		if f.Code != "" {
			e := model.E(f.Code).WithMsg(fmt.Sprintf("mock 注入错误 @ %s 第 %d 次调用", method, n))
			if f.RetryAfter > 0 {
				e = e.WithRetryAfter(f.RetryAfter)
			}
			if f.BizCode != "" {
				e = e.WithBizCode(f.BizCode)
			}
			return e
		}
	}
	return nil
}

// CallCount 返回某方法被调用的次数（断言用）。
func (d *Driver) CallCount(method string) int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.counters[method]
}

// AddFault 运行期追加一条故障规则。
func (d *Driver) AddFault(f Fault) {
	d.mu.Lock()
	d.faults = append(d.faults, f)
	d.mu.Unlock()
}
