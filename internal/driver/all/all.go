// Package all 是驱动的**唯一注册点**：通过空白导入把各驱动的 init() 拉进二进制。
//
// 为什么单独一个包：注册是 init() 的副作用，若由 app 直接 import 每个驱动，
// 新增驱动就要改 app 的 import 列表（改动文件数 = 2，破坏 FR-11 的"只改 1 个文件"）。
// 有了本包，"新增驱动"= 新建驱动目录 + 在本文件加一行 `import _`。
//
// 当前已接入：webdav（M1 的唯一真实驱动，M1 DoD 端到端靠它）、mock（测试/演示）、
// alist 派生驱动的元数据桩（T-36 §5.2：目录里能看到但点不动）。
package all

import (
	// mock 是内存驱动的注册入口（单测/契约测试/UI 演示用）。
	_ "github.com/cloudsync/drive/internal/driver/mock"
	// webdav 是真实网络驱动的注册入口（M1 DoD 的唯一真实驱动）。
	_ "github.com/cloudsync/drive/internal/driver/webdav"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/alist189dual"
	"github.com/cloudsync/drive/internal/driver/alistadapter"
)

func init() {
	// alist 派生驱动不使用 init() 自注册（其注册需要显式函数以便测试
	// 使用独立注册表），由本包的 init() 作为装配点调用 —— 与本包的
	// "唯一注册点"语义一致：import all 即获得全部内置驱动。
	// 失败即 panic：坏声明上线比启动失败更难查（与 Register 的哲学一致）。
	if err := alistadapter.DefaultRegistryStubs(); err != nil {
		panic("driver/all: alist 元数据桩注册失败: " + err.Error())
	}
	// T-37：天翼云盘真实驱动（drive_id=189，双协议降级 + 双空间）。
	// 注意顺序：先注册桩（189pc 展示桩），再注册真实 189（重名会 panic）。
	if err := alist189dual.Register(driver.Default()); err != nil {
		panic("driver/all: 天翼云盘驱动注册失败: " + err.Error())
	}
	// T-40：驱动目录候选池（76 个元数据桩，§5.2 口径漏斗的「候选」层）。
	// 目录里能看到但点不动；重复 ID 会被跳过（真实驱动优先）。
	if err := RegisterCatalog(driver.Default()); err != nil {
		panic("driver/all: 驱动目录候选池注册失败: " + err.Error())
	}
}
