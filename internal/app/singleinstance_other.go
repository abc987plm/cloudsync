//go:build !windows

package app

// acquireSingleInstance 在非 Windows 平台上是空实现。
//
// 目标平台是 Windows（CfAPI / WinFsp / USN 都只在 Windows 上存在），
// 非 Windows 构建只用于 CI 里跑纯 Go 单测，因此不做真正的互斥；
// 需要时可以用 flock，但那会给 CI 引入平台相关行为差异，得不偿失。
func acquireSingleInstance() (func() error, error) {
	return func() error { return nil }, nil
}
