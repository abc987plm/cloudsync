//go:build !windows || !cgo

// SPDX-License-Identifier: AGPL-3.0-or-later
// mount_other.go —— 非 Windows/cgo 构建的降级桩（覆盖 linux&&cgo，比 !cgo 更严）。
package mount

import "github.com/cloudsync/drive/internal/model"

// hostBuilt 表示当前构建不含 WinFsp 挂载能力。
const hostBuilt = false

func init() {
	platformWinFspProbe = func() (bool, string, error) { return false, "", nil }
}

// defaultHostFactory 恒返回 ErrNotBuilt（能判、能展示，不伪装成挂载成功）。
func defaultHostFactory(fsHostOptions) (Host, error) {
	return nil, model.ErrNotBuilt.WithMsg("当前构建不含 WinFsp 挂载能力（CGO_ENABLED=0 或非 Windows）")
}
