// 本文件把 WebDAV 驱动登记进全局注册表（FR-11：新增驱动 = 1 个目录 + 1 次 Register）。
//
// 之所以单独一个文件而不是塞进 driver.go：注册是驱动目录页/能力矩阵的入口，
// 与实现逻辑分开后，编译期裁剪（exclude 某个驱动）时只需删掉本文件。

package webdav

import "github.com/cloudsync/drive/internal/driver"

// init 在包被导入时完成注册。
//
// 注册会做强校验（能力自洽、ID 唯一），坏声明直接 panic ——
// 这是有意的：带病上线比启动失败更难查。
func init() {
	driver.Register(Descriptor())
}
