//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-or-later
// process_other.go —— 非 Windows 桩（保 GOOS=linux 编译；OpenGate 在 Linux 下只做逻辑测试）。
package winapi

import (
	"errors"
	"os"
)

// ErrProcessQueryUnsupported 表示本平台不支持进程名查询。
var ErrProcessQueryUnsupported = errors.New("winapi: ProcessNameOf 仅支持 Windows")

// ProcessNameOf 非 Windows 恒失败（调用方按"未知进程"处理）。
func ProcessNameOf(_ uint32) (string, error) { return "", ErrProcessQueryUnsupported }

// AcquireExclusive 非 Windows 用普通只读打开模拟（测试只断言调用序列）。
func AcquireExclusive(path string) (func() error, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return func() error { return f.Close() }, nil
}
