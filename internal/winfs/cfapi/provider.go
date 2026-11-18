// SPDX-License-Identifier: AGPL-3.0-or-later
// provider.go —— 原生 CfAPI 占位引擎的可注入抽象（平台中立）。
//
// 上层（app/api）只依赖 Provider 接口；真机探测失败时用假实现断言
// CfRegisterSyncRoot → CfCreatePlaceholders 的调用序列与参数（T-19 原生判据）。
// 非 Windows 平台 RealProvider() 返回 nil，Probe() 固定判不可用（保 GOOS=linux 编译）。
package cfapi

import (
	"errors"
	"sync"
)

// ProbeResult 是一次能力探测的结论（持久化进 config placeholder.probe）。
type ProbeResult struct {
	// Available 为 true 时原生路径可用。
	Available bool
	// HResult 是失败时的 HRESULT（成功为 0；DLL 缺失等非 HRESULT 失败也为 0）。
	HResult uint32
	// Reason 是固定判定理由文案（Reason* 常量之一）。
	Reason string
	// Detail 是额外诊断细节（路径、错误串），落日志/诊断包。
	Detail string
}

// ProbeFunc 是探测入口的可替换签名（测试注入假探测结果驱动决策树）。
type ProbeFunc func() ProbeResult

// RegisterOptions 是注册同步根的参数（值类型；各平台绑定各自消费）。
type RegisterOptions struct {
	// ProviderName 是显示名（Explorer 属性页可见）。
	ProviderName string
	// ProviderVersion 是提供方版本字符串。
	ProviderVersion string
	// Identity 是 SyncRootIdentity（Windows 侧 UTF-16 编码传输，长度按字节计）。
	Identity string
	// ProviderID 是稳定 GUID（字符串形态）；空串 = 全零 GUID（平台按名生成）。
	ProviderID string
	// HydrationPrimary 默认 HydrationPolicyProgressive；PopulationPrimary 默认 PopulationPolicyPartial。
	HydrationPrimary  uint32
	PopulationPrimary uint32
}

// PlaceholderEntry 是一条占位创建参数。
type PlaceholderEntry struct {
	// RelPath 是相对同步根的路径，'/' 分隔。
	RelPath string
	// Size 是云端文件大小（占位逻辑大小）。
	Size int64
	// MtimeMs 是云端最后写入时间（Unix 毫秒；0 = 不设置）。
	MtimeMs int64
	// FileIdentity 是提供方自定义标识（nil = 缺省占位标识）。
	FileIdentity []byte
	// Supersede 为 true 时覆盖同路径已有占位符（重注册复用场景）。
	Supersede bool
}

// ErrProviderUnavailable 是非 Windows 平台调用绑定时的统一错误。
var ErrProviderUnavailable = errors.New("cfapi: 本平台无原生绑定（探测应已判定不可用）")

// Provider 是原生占位引擎的可注入抽象。
type Provider interface {
	// RegisterSyncRoot 注册同步根（幂等性由调用方负责）。
	RegisterSyncRoot(rootPath string, o RegisterOptions) error
	// UnregisterSyncRoot 反注册同步根。
	UnregisterSyncRoot(rootPath string) error
	// CreatePlaceholders 批量创建占位符（父目录须已存在）。
	CreatePlaceholders(rootPath string, entries []PlaceholderEntry) error
	// Available 报告绑定层是否真正可用（假实现/非 Windows 为 false）。
	Available() bool
}

// fakeProvider 是测试注入用 Provider：记录调用序列与参数，可编脚本错误。
type fakeProvider struct {
	mu        sync.Mutex
	calls     []string
	root      string
	regOpts   RegisterOptions
	entries   []PlaceholderEntry
	batches   int
	regErr    error
	createErr error
}

func (f *fakeProvider) Available() bool { return true }

func (f *fakeProvider) RegisterSyncRoot(rootPath string, o RegisterOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "RegisterSyncRoot")
	f.root = rootPath
	f.regOpts = o
	return f.regErr
}

func (f *fakeProvider) UnregisterSyncRoot(rootPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "UnregisterSyncRoot")
	return nil
}

func (f *fakeProvider) CreatePlaceholders(rootPath string, entries []PlaceholderEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "CreatePlaceholders")
	f.batches++
	f.root = rootPath
	f.entries = append(f.entries, entries...)
	return f.createErr
}

// NewFakeProvider 构造测试用 Provider（T-19 原生判据：注入假实现断言调用序列）。
func NewFakeProvider() Provider { return &fakeProvider{} }
