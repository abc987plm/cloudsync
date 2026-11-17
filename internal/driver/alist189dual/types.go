// SPDX-License-Identifier: AGPL-3.0-or-later
// Package alist189dual —— 天翼云盘驱动门面（T-37，SDD §5.3.4）。
//
// 天翼是 4 个 P0 驱动里唯一「同一账号两套不兼容协议 + 两个并列空间 +
// 只能扫码不能 refresh」的驱动。本包是它的驱动门面（M2–M8 共 7 个文件）：
//
//	M2 register.go    注册（drive_id=189，两套内部协议实例）
//	M3 selector.go    双协议握手、降级/恢复状态机、用户锁定、审计
//	M4 space.go       个人云/家庭云枚举、只读强制点
//	M5 capability.go  两套协议各一份 Capability + 降级矩阵
//	M6 auth.go        扫码会话编排（快照/录制层，真机 UAT-21 列入人工清单）
//	M7 errmap.go      天翼业务码 → 九族映射（7 分类 + 8 态的输入面）
//	Y  probe.go       探测动作与风控预算（FR-1I：15 分钟预算）
//
// 硬约束（§5.3.4（2））：业务代码里 `protocol == "189"` 的出现次数必须为 0
// ——协议差异只允许出现在本包内（grep 门禁）；底层协议编解码复用
// third_party/alist 的 189/189pc 实现（ADR-04），本包不重造协议轮子。
//
// 分层约束：driver 只依赖 model —— 本包**不** import store/notify/authprobe，
// 审计落库与通知经 Options 里的回调注入（service 适配层接线）。
package alist189dual

import (
	"context"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// DriveID 是天翼云盘对外驱动 ID（虚拟路径第 1 段）。
// 189pc 与 189 是同一 drive_id 的两个内部协议实例（§5.3.4（1））。
const DriveID = "189"

// 空间 ID 与路径段（§5.3.4（4）三段式路径映射的唯一事实源）。
const (
	// SpaceIDPersonal 个人云（恒在，Optional=false）。
	SpaceIDPersonal = "personal"
	// SpaceIDFamily 家庭云（Optional：无家庭组时不展示）。
	SpaceIDFamily = "family"
	// SegmentPersonal 是个人云的路径段（恒定，不随改名变化）。
	SegmentPersonal = "个人云"
	// SegmentFamily 是家庭云的路径段（恒定）。
	SegmentFamily = "家庭云"
)

// FaceFactory 构造某协议面的底层驱动实例（已完成 Init）。
//
// 生产实现：alistadapter 适配 third_party/alist 的 189/189pc 驱动；
// 测试实现：httptest 假服务器背后的小 fake。签名返回 driver.Driver，
// 是为了复用既有统一抽象（本包不做第二次抽象层）。
type FaceFactory func(ctx context.Context, cfg model.AccountConfig) (driver.Driver, error)

// EventSink 接收协议迁移审计行（service 适配层写入 protocol_events 表；
// 返回错误仅记录日志，不阻断切换本身——切换的可用性优先于审计完整性）。
type EventSink func(ctx context.Context, ev *model.ProtocolEvent) error

// NoticeSink 接收聚合通知（kind/title/body 三元组）。
//
// 为什么不直接用 notify.Event：分层约束 driver 只依赖 model，
// notify 的装配在 service/app 层完成（kind 常量由 service 侧映射）。
type NoticeSink func(kind, title, body string)

// Options 是 DualDriver 的构造参数（全部可注入，测试零网络）。
type Options struct {
	// PCFactory 构造 189pc（强协议）底层实例；nil = 该协议面不可用。
	PCFactory FaceFactory
	// WebFactory 构造 189（Web 弱协议）底层实例；nil = 该协议面不可用。
	WebFactory FaceFactory
	// Now 注入时钟（降级窗口/24h 重试计时全部经它）；nil = time.Now。
	Now func() time.Time
	// EmitEvent 审计回调（每次协议迁移一行）；nil = 不审计（仅测试场景）。
	EmitEvent EventSink
	// Notify 聚合通知回调；nil = 不通知。
	Notify NoticeSink
	// QRTransport 是扫码 HTTP 面的注入点（真机扫码 transport 从此处注入；
	// nil = 快照回放，仅用于链路验证与契约测试）。同一 driver 实例内的
	// 多次 AuthFlow 共用同一个 transport，会话按 token 隔离。
	QRTransport QRTransport
}

func (o *Options) normalize() {
	if o.Now == nil {
		o.Now = time.Now
	}
}

// protocolFace 是一个协议面的运行时句柄。
type protocolFace struct {
	id   model.ProtocolID
	drv  driver.Driver
	caps model.Capability
}

// spaceOfPath 判定一条虚拟相对路径归属的空间（本包内唯一的路径→空间判定点）。
//
// 规则（§5.3.4（4））：rel 首段 == 空间 path_segment（"个人云"/"家庭云"）；
// 空 rel（账号根）恒归属个人云。组名绝不进入 rel_path。
func spaceOfPath(rel string) (spaceID string, segment string, err error) {
	if rel == "" {
		return SpaceIDPersonal, SegmentPersonal, nil
	}
	seg := firstSegment(rel)
	switch seg {
	case SegmentPersonal:
		return SpaceIDPersonal, seg, nil
	case SegmentFamily:
		return SpaceIDFamily, seg, nil
	default:
		// 未登记段：按个人云处理（个人云下的子目录）。
		return SpaceIDPersonal, seg, nil
	}
}

// firstSegment 取 rel 的第 1 段（'/' 分隔，不做反转义——段比较用转义形态）。
func firstSegment(rel string) string {
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' {
			return rel[:i]
		}
	}
	return rel
}
