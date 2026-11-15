//go:build !windows

package sync

// stable_other.go：④ 写入完成判定的非 Windows 降级实现。
//
// 生产目标平台是 Windows（SRS §9.1）；这里只保证跨平台编译与测试可用：
//   - 属性探测用 os.Stat（无共享句柄语义 → 条件 B 恒放行）；
//   - copyOnUpload 直接普通复制（POSIX 无强制锁，独占场景罕见）。

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// defaultProber 是非 Windows 平台的降级探测器。
type defaultProber struct{}

// Sample 实现 Prober。
func (defaultProber) Sample(absPath string) SampleResult {
	res := SampleResult{Exists: false, Size: -1, Mtime: -1}
	fi, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return res
		}
		res.Exists = true
		return res
	}
	res.Exists = true
	res.Size = fi.Size()
	res.Mtime = fi.ModTime().UnixMilli()
	res.Openable = true // POSIX：条件 B 恒放行（无共享冲突语义）
	return res
}

// copyOnUpload 非 Windows 的普通复制降级。
func copyOnUpload(absPath string) (string, error) {
	dir := filepath.Dir(absPath)
	tmp, err := os.CreateTemp(dir, ".cs_upload_*.tmp")
	if err != nil {
		return "", fmt.Errorf("sync: 创建上传临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	src, err := os.Open(absPath)
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("sync: copy_on_upload 打开源文件失败: %w", err)
	}
	defer func() { _ = src.Close() }()
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("sync: copy_on_upload 拷贝失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("sync: copy_on_upload 临时文件关闭失败: %w", err)
	}
	return tmpName, nil
}
