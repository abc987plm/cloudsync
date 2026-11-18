// SPDX-License-Identifier: AGPL-3.0-or-later
// creator.go —— 原生占位创建器：注册同步根 + 批量建占位（平台中立，
// 方法集与 internal/sync.PlaceholderCreator 接口结构化匹配）。
//
// 调用序列契约（T-19 原生判据，假 Provider 断言）：
//
//	CfRegisterSyncRoot(root) → [CfCreatePlaceholders(batch)...]
package cfapi

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/cloudsync/drive/internal/model"
)

// Creator 是原生占位创建器。
type Creator struct {
	// Provider 是绑定实现；nil = RealProvider()（非 Windows 为 nil → 全部返回不可用）。
	Provider Provider
	// ProviderID 是本实例的稳定 GUID（config.providerId）。
	ProviderID string

	mu         sync.Mutex
	registered map[string]bool
}

// NewCreator 构造原生创建器。
func NewCreator(providerID string, p Provider) *Creator {
	return &Creator{Provider: p, ProviderID: providerID, registered: map[string]bool{}}
}

// ensureRegistered 幂等注册同步根（同一进程同一根只注册一次）。
func (c *Creator) ensureRegistered(rootPath string) error {
	p := c.provider()
	if p == nil {
		return ErrProviderUnavailable
	}
	root := NormalizeRootPath(rootPath)
	c.mu.Lock()
	done := c.registered[root]
	c.mu.Unlock()
	if done {
		return nil
	}
	if err := p.RegisterSyncRoot(root, RegisterOptions{
		ProviderName:    "CloudSync Drive",
		ProviderVersion: "1.0.0",
		Identity:        root, // SyncRootIdentity 取同步根本地路径（稳定、可重注册复用）
		ProviderID:      c.ProviderID,
	}); err != nil {
		return err
	}
	c.mu.Lock()
	c.registered[root] = true
	c.mu.Unlock()
	return nil
}

// provider 返回绑定实现（nil 安全）。
func (c *Creator) provider() Provider {
	if c.Provider != nil {
		return c.Provider
	}
	return RealProvider()
}

// CreateFilePlaceholder 为仅云端文件建原生占位（含父目录树；已存在则幂等跳过）。
func (c *Creator) CreateFilePlaceholder(root model.SyncRoot, rel string, size, mtimeMs int64) error {
	p := c.provider()
	if p == nil {
		return ErrProviderUnavailable
	}
	if err := ensureParentDirs(root.LocalPath, rel); err != nil {
		return err
	}
	if _, err := os.Stat(nativeJoin(root.LocalPath, rel)); err == nil {
		return nil // 幂等：占位/真实内容已存在，绝不覆盖（状态机按本地形态裁决）
	}
	if err := c.ensureRegistered(root.LocalPath); err != nil {
		return err
	}
	return p.CreatePlaceholders(root.LocalPath, []PlaceholderEntry{{
		RelPath: rel, Size: size, MtimeMs: mtimeMs,
	}})
}

// CreateDirPlaceholder 为仅云端目录建本地目录（原生路径下真实目录即目录占位）。
func (c *Creator) CreateDirPlaceholder(root model.SyncRoot, rel string) error {
	return ensureParentDirs(root.LocalPath, rel)
}

// ensureParentDirs 建立从同步根到 rel 父目录的完整目录树（含空目录占位场景）。
func ensureParentDirs(localRoot, rel string) error {
	if rel == "" {
		return nil
	}
	parent := filepath.Dir(nativeJoin(localRoot, rel))
	return os.MkdirAll(parent, 0o750)
}

// nativeJoin 拼接本地路径（rel 用 '/' 分隔，转平台分隔符）。
func nativeJoin(localRoot, rel string) string {
	return filepath.Join(localRoot, filepath.FromSlash(strings.TrimSuffix(rel, "/")))
}

// SortRels 按层级排序相对路径（父先于子；批量建占位前使用）。
func SortRels(rels []string) {
	sort.Strings(rels)
}
