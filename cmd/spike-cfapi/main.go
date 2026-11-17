// cmd/spike-cfapi/main.go
//
// Spike-1（SDD §16 R1,L4933）：CfAPI 硬门禁最小验证程序。
//
// 目标：用纯 syscall（CldApi.dll + windows.NewCallback，无 cgo）验证
//
//	CfRegisterSyncRoot → CfCreatePlaceholders(100MB) → FETCH_DATA 回调
//	→ CfExecute(TRANSFER_DATA) 假数据水合 → 文件可读 这条最小闭环。
//
// 三种模式：
//
//	verify  — 客观自动化验证（对应 R1 判据①②③④的程序化等价路径）；
//	manual  — 打开 Explorer + notepad，供人工双击/目视确认；
//	cleanup — 反注册同步根并删除临时目录。
//
// 任何一步失败都返回非零退出码并打印 HRESULT，绝不假装通过。
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	mode := flag.String("mode", "verify", "运行模式：verify | manual | cleanup")
	root := flag.String("root", "", "同步根目录（默认 %TEMP%\\cloudsync-spike1）")
	flag.Parse()

	if err := dispatch(*mode, *root); err != nil {
		fmt.Fprintln(os.Stderr, "SPIKE-FAIL:", err)
		os.Exit(1)
	}
}
