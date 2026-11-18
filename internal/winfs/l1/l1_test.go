// SPDX-License-Identifier: AGPL-3.0-or-later
// l1_test.go —— L1 稀疏占位验收：逻辑大小一致率、物理占用 0、离线属性、幂等创建。
// 真实稀疏文件断言仅 Windows 落盘（>4GB 逻辑大小不占物理空间，磁盘开销仅目录）。
package l1

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestCreateSparseRealSizes 覆盖普通与 >4GB 逻辑大小的稀疏占位（L1 判据①）。
// 物理占用断言只对 ≥1 簇（4096B）生效：<1 簇内容 MFT 常驻（8~104B，
// 文件系统固有语义，无法归零且量级可忽略）。
func TestCreateSparseRealSizes(t *testing.T) {
	if !isWindows() {
		t.Skip("稀疏占位为 Windows NTFS 专属；注入路径已由 TestCreatorIdempotent 覆盖")
	}
	dir := t.TempDir()
	sizes := []int64{0, 1, 4096, 1 << 20, 1 << 30, (int64(4) << 30) + 512, int64(5) << 30}
	for i, size := range sizes {
		path := filepath.Join(dir, "f"+string(rune('a'+i))+".bin")
		mtime := time.Now().Add(-time.Hour)
		if err := CreateSparse(path, size, mtime.UnixMilli()); err != nil {
			t.Fatalf("CreateSparse(size=%d): %v", size, err)
		}
		info, err := InspectSparse(path)
		if err != nil {
			t.Fatalf("InspectSparse(size=%d): %v", size, err)
		}
		if info.Size != size {
			t.Fatalf("逻辑大小不一致: want=%d got=%d", size, info.Size)
		}
		if size >= 4096 && info.AllocSize != 0 {
			t.Fatalf("物理占用必须为 0（稀疏解分配）: size=%d alloc=%d", size, info.AllocSize)
		}
		if !info.Offline() {
			t.Fatalf("必须带 FILE_ATTRIBUTE_OFFLINE: size=%d attrs=0x%08X", size, info.Attrs)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.ModTime().UnixMilli(); got != mtime.UnixMilli() {
			t.Fatalf("mtime 回填不符: want=%d got=%d", mtime.UnixMilli(), got)
		}
	}
}

// TestCreatorIdempotent 幂等：已存在目标跳过（绝不覆盖用户内容）；目录树自动建立。
func TestCreatorIdempotent(t *testing.T) {
	var created []string
	c := NewCreator()
	c.CreateSparseFn = func(path string, size, mtimeMs int64) error {
		created = append(created, path)
		return os.WriteFile(path, nil, 0o600) // 模拟真实创建（幂等判定靠 os.Stat）
	}
	root := model.SyncRoot{ID: "r", LocalPath: filepath.Join(t.TempDir(), "root")}

	if err := c.CreateFilePlaceholder(root, "a/b/f1.bin", 7, 0); err != nil {
		t.Fatalf("第一次创建: %v", err)
	}
	if err := c.CreateFilePlaceholder(root, "a/b/f1.bin", 7, 0); err != nil {
		t.Fatalf("第二次创建（应幂等跳过）: %v", err)
	}
	if len(created) != 1 {
		t.Fatalf("已存在目标必须跳过: created=%v", created)
	}
	// 目录树：父目录已由第一次创建建立（目录缓存），断言真实落盘。
	if _, err := os.Stat(filepath.Join(root.LocalPath, "a", "b")); err != nil {
		t.Fatalf("父目录树未建立: %v", err)
	}
	// 目录占位：空目录也要建。
	if err := c.CreateDirPlaceholder(root, "empty/dir"); err != nil {
		t.Fatalf("CreateDirPlaceholder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root.LocalPath, "empty", "dir")); err != nil {
		t.Fatalf("空目录树未建立: %v", err)
	}
}

// isWindows 平台判定（构建标签之外的运行时跳转）。
func isWindows() bool {
	return os.PathSeparator == '\\'
}
