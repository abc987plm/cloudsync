// SPDX-License-Identifier: AGPL-3.0-or-later
// Package authprobe 是主动探测循环（T-39，增量设计 §8）。
//
// 职责边界：
//   - classify：探测结果 → 7 分类（FR-1D 第 2 条：必须区分，不得归一为"未知错误"）；
//   - policy：探测结论 → 账号 8 态转移 + 失败计数 + 验证码窗口（纯函数，表驱动测试）；
//   - loop：周期调度 + 手动触发 + singleflight 共享（探测与刷新共用同一把每账号锁）。
//
// 架构约束（任务书）：本包不 import driver 具体实现 —— 驱动侧只提供
// Probe 能力位/探测函数（Prober 接口由 service 层适配）；
// 探测记录落 auth_probes 表（Sink 接口由 service 层适配，走 store 单写者）。
package authprobe

import (
	"context"
	"errors"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// VerdictOf 把一次探测的错误（或 nil）折算成 7 分类结论文举（classify 层）。
//
// 输入约定：err 为驱动 AuthProbe 返回的错误（已由驱动侧映射为 *model.AppError；
// 兜底路径上非 AppError 的网络类错误也在此识别）。nil → ProbeOK。
//
// 分类规则（§8.2 switch 的实现，顺序即优先级）：
//  1. 上下文取消/超时 → net_error（取消不是失效）；
//  2. NET_* 族 → net_error（网络抖动不误判会话失效，验收④）；
//  3. AUTH_CAPTCHA_REQUIRED → captcha_required；
//  4. LIMIT_TEMP_BLOCKED / LIMIT_RATE_429 / LIMIT_QUOTA_DAY → temp_blocked；
//  5. AUTH_EXPIRED → expired；
//  6. AUTH_INVALID_GRANT → invalid_grant；
//  7. DRIVER_PROTOCOL_CHANGED → protocol_changed；
//  8. 其余（含未映射业务码）→ net_error（保守：不改账号状态，由人工诊断）。
func VerdictOf(err error) model.ProbeVerdict {
	if err == nil {
		return model.ProbeOK
	}
	// 上下文取消/超时优先（驱动可能在网络层直接透传 ctx 错误）。
	if errors.Is(err, context.Canceled) {
		return model.ProbeNetError
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return model.ProbeNetError
	}
	ae, ok := model.AsAppError(err)
	if !ok || ae == nil {
		// 非 AppError：net 包常见错误的保守识别（超时/重置/EOF）。
		return model.ProbeNetError
	}
	return verdictForCode(ae.Code)
}

// verdictForCode 是"九族错误码 → 7 分类"的映射（与 model.StatusForCode 同源闭合）。
func verdictForCode(code model.Code) model.ProbeVerdict {
	switch code {
	case model.CodeAuthExpired:
		return model.ProbeExpired
	case model.CodeAuthInvalidGrant:
		return model.ProbeInvalidGrant
	case model.CodeAuthCaptchaRequired:
		return model.ProbeCaptchaRequired
	case model.CodeLimitTempBlocked, model.CodeLimitRate429, model.CodeLimitQuotaDay:
		return model.ProbeTempBlocked
	case model.CodeDriverProtocolChange:
		return model.ProbeProtocolChanged
	case model.CodeNetTimeout, model.CodeNetDNS, model.CodeNetTLS, model.CodeNetReset,
		model.CodeNetCanceled:
		return model.ProbeNetError
	default:
		// 未映射的业务码：不猜。归 net_error（不改账号状态）而非 invalid_grant，
		// 避免把"参数错/权限不足"误判成会话失效（FR-1D 第 2 条的保守面）。
		return model.ProbeNetError
	}
}

// RetryAfterOf 从探测错误中提取服务端建议等待时长（temp_blocked 的退避输入）。
// 非 AppError 或无 RetryAfter 时返回 0。
func RetryAfterOf(err error) time.Duration {
	ae, ok := model.AsAppError(err)
	if !ok || ae == nil {
		return 0
	}
	return ae.RetryAfter
}
