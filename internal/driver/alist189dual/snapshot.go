// SPDX-License-Identifier: AGPL-3.0-or-later
// snapshot.go —— open.e.189.cn 扫码 API 的录制/回放层（T-37 M6 快照面）。
//
// 产物对应 docs/api-snapshots/189/*.json（带 PROVENANCE 同级溯源标注）。
// 响应样例**合成自 alist v3.66.0 189 驱动源码 + 公开的 open.e.189.cn API 面**，
// 非真实流量抓包——真机抓包/扫码验证列入 docs/uat-m15-manual.md（UAT-21），
// 抓包后用真实响应替换本文件的 fixtures 与 docs 快照（字段名/值域不变）。
package alist189dual

import (
	"context"
	"time"
)

// 快照 fixture：与 docs/api-snapshots/189/qrcode-status.json 逐字对应。
// （合成录制；真实抓包后替换，见文件头溯源说明。）
const (
	// snapQRWaiting 是「已生成未扫码」的轮询响应。
	snapQRWaiting = `{"result":"0","data":{"qrCodeStatus":"1"}}`
	// snapQRScanned 是「已扫码待确认」的轮询响应。
	snapQRScanned = `{"result":"0","data":{"qrCodeStatus":"2"}}`
	// snapQRConfirmed 是「确认成功」的轮询响应（Cookie 集合脱敏占位）。
	snapQRConfirmed = `{"result":"0","data":{"qrCodeStatus":"3","redirectUrl":"https://cloud.189.cn/main.action","sessionKey":"<REDACTED>","cookie":{"COOKIE_LOGIN_USER":"<REDACTED>","E_INVITE_TGID":"<REDACTED>"}},"nickName":"<REDACTED>"}`
	// snapQRExpired 是「二维码过期」的轮询响应。
	snapQRExpired = `{"result":"0","data":{"qrCodeStatus":"-1"}}`
)

// SnapshotQRTransport 是 QRTransport 的快照回放实现（接入演示 / 契约测试）。
//
// 脚本：每次 Poll 按创建序号推进（waiting → scanned → confirmed）；
// NewSnapshotQRTransport 默认 3 步脚本，可经 WithScript 覆盖（测试用）。
type SnapshotQRTransport struct {
	script  []string // 轮询脚本（快照 JSON 或状态值）
	seq     int
	now     func() time.Time
	ttl     time.Duration
	png     []byte
	cookies map[string]string
}

// NewSnapshotQRTransport 构造默认脚本（waiting → scanned → confirmed）的回放传输。
func NewSnapshotQRTransport() *SnapshotQRTransport {
	return &SnapshotQRTransport{
		script: []string{snapQRWaiting, snapQRScanned, snapQRConfirmed},
		now:    time.Now,
		ttl:    QRSessionTimeout,
		png:    []byte{0x89, 'P', 'N', 'G'}, // 占位 PNG 魔数（演示用；真实二维码由生产传输层生成）
	}
}

// WithScript 覆盖轮询脚本（元素为快照 JSON 串或 QRStatus 值）。
func (t *SnapshotQRTransport) WithScript(steps []string) *SnapshotQRTransport {
	t.script = steps
	return t
}

// WithClock 注入时钟（超时断言用）。
func (t *SnapshotQRTransport) WithClock(now func() time.Time) *SnapshotQRTransport {
	t.now = now
	return t
}

// CreateSession 实现 QRTransport（回放 qrcodeGenerated.do 的合成响应结构）。
func (t *SnapshotQRTransport) CreateSession(_ context.Context) (*QRSession, error) {
	t.seq = 0
	return &QRSession{
		Token:     "snap-token",
		ImagePNG:  t.png,
		Content:   "https://open.e.189.cn/api/qr?token=snap-token",
		ExpiresAt: t.now().Add(t.ttl),
	}, nil
}

// Poll 实现 QRTransport（按脚本推进；脚本耗尽后停在 QRExpired）。
func (t *SnapshotQRTransport) Poll(_ context.Context, _ string) (*QRPollResult, error) {
	if t.seq >= len(t.script) {
		return &QRPollResult{Status: QRExpired}, nil
	}
	step := t.script[t.seq]
	t.seq++
	switch step {
	case snapQRWaiting, string(QRWaiting):
		return &QRPollResult{Status: QRWaiting}, nil
	case snapQRScanned, string(QRScanned):
		return &QRPollResult{Status: QRScanned}, nil
	case snapQRExpired, string(QRExpired):
		return &QRPollResult{Status: QRExpired}, nil
	default:
		// confirmed（含 Cookie 集合）：真实 Cookie 由生产传输层从响应提取，
		// 快照回放给脱敏占位值 —— 仅满足「必需字段校验」通过。
		return &QRPollResult{
			Status:   QRConfirmed,
			Cookies:  map[string]string{QRCookieKey: "snapshot-session", "E_INVITE_TGID": "snapshot-tg"},
			Nickname: "快照昵称",
		}, nil
	}
}

// 编译期断言：快照传输满足编排面。
var _ QRTransport = (*SnapshotQRTransport)(nil)
