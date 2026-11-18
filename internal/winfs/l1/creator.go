// SPDX-License-Identifier: AGPL-3.0-or-later
// creator.go —— L1 占位创建器（实现 internal/sync.PlaceholderCreator 语义）：
//
//   - 文件：建父目录树 + 稀疏占位（逻辑大小=云端、物理 0、OFFLINE）；
//   - 目录：MkdirAll（目录树与云端一致）；
//   - 幂等：目标已存在则跳过（绝不覆盖用户内容；状态机按本地形态另行裁决）。
//
// CreateSparseFn 可注入（测试不落盘/跨平台表驱动）。
package l1

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cloudsync/drive/internal/model"
)

// Creator 是 L1 占位创建器。
type Creator struct {
	// CreateSparseFn 覆盖稀疏创建实现（nil = 平台实现 CreateSparse）。
	CreateSparseFn func(path string, size, mtimeMs int64) error

	mu   sync.Mutex
	dirs map[string]bool // 已建目录树缓存（减少重复 MkdirAll 系统调用）
}

// NewCreator 构造 L1 创建器。
func NewCreator() *Creator { return &Creator{dirs: map[string]bool{}} }

// CreateFilePlaceholder 为仅云端文件建稀疏占位。
func (c *Creator) CreateFilePlaceholder(root model.SyncRoot, rel string, size, mtimeMs int64) error {
	if rel == "" {
		return nil
	}
	path := c.join(root.LocalPath, rel)
	if _, err := os.Stat(path); err == nil {
		return nil // 幂等：占位或真实内容已存在，绝不覆盖
	}
	if err := c.ensureDirs(root.LocalPath, rel); err != nil {
		return err
	}
	return c.sparseFn()(path, size, mtimeMs)
}

// CreateDirPlaceholder 为仅云端目录建本地目录（目录占位 = 目录本体）。
func (c *Creator) CreateDirPlaceholder(root model.SyncRoot, rel string) error {
	if rel == "" {
		return nil
	}
	target := c.join(root.LocalPath, rel)
	if _, err := os.Stat(target); err == nil {
		return nil // 幂等：目录已存在
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dirs == nil {
		c.dirs = map[string]bool{}
	}
	c.dirs[target] = true
	return nil
}

// ensureDirs 建立从同步根到 rel 父目录的目录树（缓存去重）。
func (c *Creator) ensureDirs(localRoot, rel string) error {
	parent := filepath.Dir(c.join(localRoot, rel))
	if parent == localRoot {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dirs == nil {
		c.dirs = map[string]bool{}
	}
	if c.dirs[parent] {
		return nil
	}
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return err
	}
	c.dirs[parent] = true
	return nil
}

// join 拼接同步根与相对路径（rel '/' 分隔 → 平台分隔符；目录 rel 去尾斜杠）。
func (c *Creator) join(localRoot, rel string) string {
	return filepath.Join(localRoot, filepath.FromSlash(strings.TrimSuffix(rel, "/")))
}

// sparseFn 返回稀疏创建实现（注入优先）。
func (c *Creator) sparseFn() func(path string, size, mtimeMs int64) error {
	if c.CreateSparseFn != nil {
		return c.CreateSparseFn
	}
	return CreateSparse
}
