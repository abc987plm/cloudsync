package mock

import "github.com/cloudsync/drive/internal/driver"

// 注册时机：包被导入时（由 internal/driver/all 空白导入）。
//
// 为什么用 init() 而不是让 app 显式注册：
// 注册必须是"导入即生效"的副作用，否则新增驱动要改 app 的装配代码，
// 违背 FR-11「新增驱动只改 1 个文件」。init() 里只做注册表登记（纯内存 map 写入），
// 不建连接、不读文件、不起 goroutine —— 因此可安全地在 init 阶段执行。
func init() {
	driver.Register(Descriptor())
}
