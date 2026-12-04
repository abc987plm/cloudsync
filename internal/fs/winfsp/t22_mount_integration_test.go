//go:build windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// t22_mount_integration_test.go —— T-22 ②③ 的真实挂载验收（自动化）。
//
// 背景：此前这两条被判为"🔧 必须真机"，理由是"cgofuse 必须 cgo、本机没有 gcc"。
// 第二十四轮实测推翻该前提（cgofuse v1.5.0 有 !cgo,windows 变体，纯 Go 走 WinFsp
// Launcher 服务加载 winfsp-x64.dll），于是「挂载/卸载」不再需要人工目视即可验证。
//
// 覆盖的验收点（SDD §15 T-22）：
//
//	② 挂载成功后盘符可访问、目录可列举；
//	③ 卸载后盘符消失、FUSE 循环正常退出（不留悬挂卷）。
//
// 不覆盖（仍需真机/人工）：
//   - 资源管理器里的卷标呈现与图标（目视项）；
//   - 文件内容读取（Read 路径需要 Cache/Hydrate 装配，见 TestM3_ReaddirResidualGap）。
package winfsp

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver/mock"
	"golang.org/x/sys/windows"
)

// occupiedMask 返回本机已分配的逻辑盘符位图：bit i 对应 'A'+i（Z 是 bit 25）。
//
// 为什么不能再用 os.Stat("X:\\") 判空闲：**「路径不可访问」≠「逻辑盘符未被占用」**。
// 网络盘（DriveType=4，如 \\172.17.27.10\cssyunwei 映射到 Z:）在不可达/超时时
// os.Stat 同样返回 error，于是被误判为空闲，挂载时撞 `mount point in use`。
// GetLogicalDrives 读的是内核里的盘符分配表，不受网络可达性影响。
func occupiedMask() uint32 {
	m, err := windows.GetLogicalDrives()
	if err != nil {
		return 0
	}
	return m
}

// isOccupied 判断盘符是否已被逻辑盘占用（'A'~'Z' 之外一律视为不可用）。
func isOccupied(mask uint32, letter rune) bool {
	if letter < 'A' || letter > 'Z' {
		return true
	}
	return mask&(1<<(letter-'A')) != 0
}

// freeDriveLetter 找一个当前**未被逻辑盘占用**的盘符（位图判据，不是 os.Stat）。
func freeDriveLetter(t *testing.T, exclude ...string) string {
	t.Helper()
	skip := map[string]bool{}
	for _, e := range exclude {
		skip[e] = true
	}
	mask := occupiedMask() // 只取一次：循环里反复查询既慢又可能看到中间态
	for c := 'Z'; c >= 'D'; c-- {
		letter := string(c)
		if skip[letter] {
			continue
		}
		if !isOccupied(mask, c) {
			return letter
		}
	}
	t.Skip("没有空闲盘符可用于挂载测试")
	return ""
}

// TestT22_MountReaddirUnmount 挂载 → 列举 → Stat → 卸载 → 盘符消失。
func TestT22_MountReaddirUnmount(t *testing.T) {
	if !IsAvailable() {
		t.Skip("当前平台不含挂载能力")
	}
	letter := freeDriveLetter(t)

	p := &Provider{opt: ProviderOptions{
		Driver: mock.New(mock.Options{InitialFiles: []mock.SeedFile{
			{Path: "sub/"},
			{Path: "a.txt", Size: 1234},
		}}),
		ReadOnly: true,
	}}

	host, err := NewHost(HostOptions{
		DriveLetter: letter, VolumeLabel: "cloudsync-t22",
		ReadOnly: true, Provider: p,
	})
	if err != nil {
		t.Fatalf("NewHost 失败: %v", err)
	}

	mountErr := make(chan error, 1)
	go func() { mountErr <- host.Mount(context.Background()) }()

	live := false
	defer func() {
		if !live {
			return
		}
		// 断言中途失败也要把卷卸掉，否则会在测试机上留一个悬挂盘符。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if uErr := host.Unmount(ctx); uErr != nil {
			t.Logf("清理卸载失败（盘符 %s 可能残留，需手工 fsptool unmount）: %v", letter, uErr)
		}
		<-mountErr
	}()

	root := letter + ":\\"

	// WinFsp 挂载是异步的，盘符不会立刻可访问；轮询而不是盲等。
	deadline := time.Now().Add(25 * time.Second)
	var ents []os.DirEntry
	var readErr error
	for time.Now().Before(deadline) {
		select {
		case mErr := <-mountErr:
			t.Fatalf("挂载循环在就绪前退出（盘符 %s 可能已被占用/是网络盘，或 WinFsp 服务异常）: %v", letter, mErr)
		default:
		}
		if ents, readErr = os.ReadDir(root); readErr == nil {
			live = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if readErr != nil {
		t.Fatalf("25s 内无法列举 %s（挂载未就绪）: %v", root, readErr)
	}

	// ② 目录可列举：mock 里的两个条目都要出现，且类型正确。
	byName := map[string]os.DirEntry{}
	for _, e := range ents {
		byName[e.Name()] = e
	}
	if f, ok := byName["a.txt"]; !ok {
		t.Fatalf("挂载根缺少 a.txt，实际条目 %v", names(ents))
	} else if f.IsDir() {
		t.Error("a.txt 被报成目录")
	}
	if d, ok := byName["sub"]; !ok {
		t.Fatalf("挂载根缺少目录 sub，实际条目 %v", names(ents))
	} else if !d.IsDir() {
		t.Error("sub 被报成文件")
	}

	// 注意：这里**不**做 os.Stat(root+"a.txt")。
	// Windows 上 os.Stat 会经 FUSE 触发 Open，而 provider.Open 需要 Cache 装配
	// （本测试用结构体字面量构造 Provider，Cache 为 nil，nil 解引用会被 errc 兜成 EIO）。
	// 单文件元数据由 TestM3_StatFile 在单元层覆盖，不依赖挂载；文件内容读取需要
	// Cache/Hydrate，见 TestM3_ReaddirResidualGap 的登记。

	// ③ 卸载：盘符必须消失、FUSE 循环必须干净退出。
	uctx, ucancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ucancel()
	if err := host.Unmount(uctx); err != nil {
		t.Fatalf("卸载失败: %v", err)
	}
	live = false // 已主动卸载，defer 不必重复

	select {
	case err := <-mountErr:
		if err != nil {
			t.Fatalf("挂载循环异常退出: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("卸载后 FUSE 循环未退出（悬挂卷）")
	}

	if _, err := os.Stat(root); err == nil {
		t.Fatalf("卸载后盘符 %s 仍可访问", letter)
	}
}

func names(ents []os.DirEntry) []string {
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// freeDriveLetters 找 n 个当前**未被逻辑盘占用**的盘符（位图判据，同 freeDriveLetter）。
func freeDriveLetters(t *testing.T, n int, exclude ...string) []string {
	t.Helper()
	skip := map[string]bool{}
	for _, e := range exclude {
		skip[e] = true
	}
	mask := occupiedMask() // 只取一次
	var out []string
	for c := 'Z'; c >= 'D' && len(out) < n; c-- {
		letter := string(c)
		if skip[letter] {
			continue
		}
		if !isOccupied(mask, c) {
			out = append(out, letter)
		}
	}
	return out
}

// TestT22_EightConcurrentMounts T-22 ⑤：8 个卷同时在位、互不串数据、全部干净卸载。
// 24h 句柄泄漏需长窗口，不在本条覆盖范围（见 SDD §15 判据表）。
func TestT22_EightConcurrentMounts(t *testing.T) {
	if !IsAvailable() {
		t.Skip("当前平台不含挂载能力")
	}
	const want = 8
	letters := freeDriveLetters(t, want)
	if len(letters) < want {
		t.Skipf("只有 %d 个空闲盘符，不足以做 %d 盘并发测试", len(letters), want)
	}

	type vol struct {
		letter string
		file   string
		host   *Host
		errCh  chan error
	}
	vols := make([]*vol, 0, want)

	// 无论断言在哪一步失败，都要把 8 个卷全部卸掉并回收 goroutine。
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, v := range vols {
			if uErr := v.host.Unmount(ctx); uErr != nil {
				t.Logf("清理卸载失败（盘符 %s 可能残留）: %v", v.letter, uErr)
			}
			select {
			case <-v.errCh:
			case <-time.After(10 * time.Second):
				t.Logf("盘符 %s 的 FUSE 循环未退出", v.letter)
			}
		}
	}()

	for i, letter := range letters {
		file := fmt.Sprintf("f%d.txt", i)
		p := &Provider{opt: ProviderOptions{
			Driver:   mock.New(mock.Options{InitialFiles: []mock.SeedFile{{Path: file, Size: int64(1000 + i)}}}),
			ReadOnly: true,
		}}
		h, err := NewHost(HostOptions{
			DriveLetter: letter, VolumeLabel: "cloudsync-t22-" + letter,
			ReadOnly: true, Provider: p,
		})
		if err != nil {
			t.Fatalf("第 %d 个卷（%s）NewHost 失败: %v", i, letter, err)
		}
		v := &vol{letter: letter, file: file, host: h, errCh: make(chan error, 1)}
		vols = append(vols, v)
		hv := h
		go func() { v.errCh <- hv.Mount(context.Background()) }()
	}

	// 等 8 个卷全部就绪。
	deadline := time.Now().Add(40 * time.Second)
	for _, v := range vols {
		for {
			if time.Now().After(deadline) {
				t.Fatalf("盘符 %s 在 40s 内未就绪", v.letter)
			}
			select {
			case mErr := <-v.errCh:
				t.Fatalf("盘符 %s 挂载失败（可能已被占用/是网络盘，或 WinFsp 服务异常）: %v", v.letter, mErr)
			default:
			}
			if _, err := os.ReadDir(v.letter + ":\\"); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	// 每个卷只能看到自己的那个文件——卷之间共享了状态（比如 Provider 被复用）就会串。
	for _, v := range vols {
		ents, err := os.ReadDir(v.letter + ":\\")
		if err != nil {
			t.Fatalf("列举 %s 失败: %v", v.letter, err)
		}
		if len(ents) != 1 {
			t.Errorf("盘符 %s 有 %d 个条目，期望 1（%v）", v.letter, len(ents), names(ents))
			continue
		}
		if got := ents[0].Name(); got != v.file {
			t.Errorf("盘符 %s 看到 %q，期望 %q（卷之间串数据）", v.letter, got, v.file)
		}
	}
}
