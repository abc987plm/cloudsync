// SPDX-License-Identifier: AGPL-3.0-or-later
// t41-size-probe 输出 T-41 体积归因所需的驱动注册口径。
//
// 供 scripts/bench-install-size.ps1 调用；单独成命令是为了让「76 桩 /
// 80 注册表条目」这一 §5.2 口径可由脚本实测而非硬编码在文档里。
// 本命令只 import all（触发唯一注册点），不做任何 IO / 网络。
package main

import (
	"fmt"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/all"
)

func main() {
	fmt.Printf("catalog_count=%d\n", all.CatalogCount())
	fmt.Printf("registry_total=%d\n", driver.Default().Count())
}
