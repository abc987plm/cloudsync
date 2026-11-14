//go:build windows

package app

import (
	"github.com/cloudsync/drive/internal/model"

	"golang.org/x/sys/windows"
)

// singleInstanceMutexName 是命名互斥体名。
//
// 用 `Local\` 前缀而不是 `Global\`：Global 是机器全局命名空间，
// 多用户/多 RDP 会话会互相踢（A 用户登录后 B 用户的实例就被判"已在运行"）。
// Local\ 是每会话命名空间，正好对应"每用户一个实例"的产品语义（FR-83 按用户隔离数据目录）。
const singleInstanceMutexName = `Local\CloudSyncDrive.SingleInstance`

// acquireSingleInstance 获取单实例锁。
//
// 为什么用命名互斥体而不是文件锁：文件锁在进程崩溃后会残留，需要额外做 PID 校验与
// 陈旧锁清理；互斥体由内核随进程句柄关闭自动释放，没有"僵尸锁"问题。
func acquireSingleInstance() (func() error, error) {
	name, err := windows.UTF16PtrFromString(singleInstanceMutexName)
	if err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "构造互斥体名称失败")
	}
	handle, mutexErr := windows.CreateMutex(nil, false, name)
	if mutexErr != nil {
		if mutexErr == windows.ERROR_ALREADY_EXISTS {
			return nil, ErrAlreadyRunning
		}
		return nil, model.Wrap(model.CodeSysInternal, mutexErr, "创建单实例互斥体失败")
	}
	if handle == 0 {
		return nil, model.E(model.CodeSysInternal, "创建单实例互斥体返回空句柄")
	}
	return func() error {
		return windows.CloseHandle(handle)
	}, nil
}
