//go:build !windows

// cmd/spike-cfapi/cfapi_other.go
// 非 Windows 平台的编译占位，保证 GOOS=linux 全量编译不断。
// Spike-1 本身是 Windows CfAPI 门禁，非 Windows 下不可用。
package main

import "fmt"

func dispatch(mode, root string) error {
	return fmt.Errorf("spike-cfapi 仅支持 Windows（CfAPI / CldApi.dll）；当前平台不可用")
}
