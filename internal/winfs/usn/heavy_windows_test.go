//go:build heavy && windows

// heavy_windows_test.go：T-11 验收 ④——1 万文件创建场景事件捕获率 100%。
//
// 运行方式（不进常规 CI，避免拖慢）：
//
//	go test -tags heavy ./internal/winfs/usn/ -run TestHeavyUsn -v -count=1
//
// 两个断言：
//
//	a. 事件捕获率：USN 重放捕获的 create 事件 == 目录递归计数（10000）；
//	b. FSCTL_ENUM_USN_DATA 全量枚举的子树文件计数 == 目录递归计数。
package usn

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const heavyFileCount = 10000

func TestHeavyUsnTenThousandCreates(t *testing.T) {
	r, dir := newTestReader(t)

	// 起点游标。
	if _, err := r.Query(); err != nil {
		t.Fatalf("Query 失败: %v", err)
	}
	_ = waitForNextUsn(t, r, 2*time.Second)
	cursor, err := r.Query()
	if err != nil {
		t.Fatalf("取游标失败: %v", err)
	}

	// 创建 1 万个文件（平铺在子目录，避免污染 volume 根）。
	sub := filepath.Join(dir, "heavy")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir 失败: %v", err)
	}
	for i := 0; i < heavyFileCount; i++ {
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("h%06d.dat", i)), []byte("x"), 0o644); err != nil {
			t.Fatalf("创建第 %d 个文件失败: %v", i, err)
		}
	}
	usnEnd := waitForNextUsn(t, r, 30*time.Second)

	// 断言 a：USN 重放事件捕获率。
	created := make(map[string]bool, heavyFileCount)
	err = r.Replay(context.Background(), cursor.NextUsn, usnEnd, func(rec Record) error {
		if EventKindOf(rec.Reason) == EventCreate && rec.Name[0] == 'h' {
			created[rec.Name] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Replay 失败: %v", err)
	}
	missing := 0
	for i := 0; i < heavyFileCount; i++ {
		name := fmt.Sprintf("h%06d.dat", i)
		if !created[name] {
			missing++
			if missing <= 5 {
				t.Logf("丢失事件: %s", name)
			}
		}
	}
	if missing > 0 {
		t.Fatalf("USN 事件捕获率 %d/%d（丢失 %d）", heavyFileCount-missing, heavyFileCount, missing)
	}
	t.Logf("断言 a：USN 重放捕获 %d/%d = 100%%", heavyFileCount, heavyFileCount)

	// 断言 b：FSCTL_ENUM_USN_DATA 全量枚举的子树计数 == 目录递归计数。
	walkCount := 0
	err = filepath.WalkDir(sub, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			walkCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("目录递归失败: %v", err)
	}

	// 全卷枚举 → frn → parent 映射 → 从子树根 FRN 可达的文件数。
	rootFRN, err := frnOfPath(sub)
	if err != nil {
		t.Fatalf("取子树根 FRN 失败: %v", err)
	}
	type mftEntry struct {
		parent uint64
		isDir  bool
	}
	tree := make(map[uint64]mftEntry, 1<<20)
	covered := 0
	err = r.EnumAll(func(rec Record) error {
		tree[rec.FRN] = mftEntry{parent: rec.ParentFRN, isDir: rec.IsDir()}
		covered++
		return nil
	})
	if err != nil {
		t.Fatalf("EnumAll 失败: %v", err)
	}

	enumCount := 0
	for frn, e := range tree {
		if e.isDir {
			continue
		}
		// 沿 parent 链上溯，能到达 rootFRN 即子树内（深度有限，防坏链）。
		cur, depth := frn, 0
		for depth < 512 {
			if cur == rootFRN {
				enumCount++
				break
			}
			p, ok := tree[cur]
			if !ok || p.parent == 0 || p.parent == cur {
				break
			}
			cur = p.parent
			depth++
		}
	}
	if enumCount != walkCount {
		t.Fatalf("断言 b：ENUM_USN_DATA 子树计数 %d != 目录递归计数 %d（卷上共枚举 %d 条）",
			enumCount, walkCount, covered)
	}
	t.Logf("断言 b：ENUM_USN_DATA 子树计数 %d == 目录递归计数 %d（全卷 %d 条）",
		enumCount, walkCount, covered)
}

// frnOfPath 打开路径取 FRN。
func frnOfPath(p string) (uint64, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	var bi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &bi); err != nil {
		return 0, err
	}
	return uint64(bi.FileIndexHigh)<<32 | uint64(bi.FileIndexLow), nil
}
