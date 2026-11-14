// Package all 是驱动的**唯一注册点**：通过空白导入把各驱动的 init() 拉进二进制。
//
// 为什么单独一个包：注册是 init() 的副作用，若由 app 直接 import 每个驱动，
// 新增驱动就要改 app 的 import 列表（改动文件数 = 2，破坏 FR-11 的"只改 1 个文件"）。
// 有了本包，"新增驱动"= 新建驱动目录 + 在本文件加一行 `import _`。
//
// 当前已接入：webdav（M1 的唯一真实驱动，M1 DoD 端到端靠它）、mock（测试/演示）。
package all

import (
	// mock 是内存驱动的注册入口（单测/契约测试/UI 演示用）。
	_ "github.com/cloudsync/drive/internal/driver/mock"
	// webdav 是真实网络驱动的注册入口（M1 DoD 的唯一真实驱动）。
	_ "github.com/cloudsync/drive/internal/driver/webdav"
)
