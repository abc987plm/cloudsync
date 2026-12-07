// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载 alist 错误 → 九族错误码的三层映射（SDD §7.3 / T-36 验收）。
//
// 三层语义（按优先级）：
//  1. 上下文与哨兵：ctx 取消、alist errs 的 ObjectNotFound/StorageNotFound/
//     NotSupport/NotImplement —— 语义明确，直接映射；
//  2. 业务错误串：alist 驱动把云盘业务码拼进 error 文本（天翼的
//     InvalidSessionKey / 验证码 / 登录失败…），按子串表匹配；
//     网络类症状词（超时/重置/DNS）也在这一层显式登记——它们同样只能从
//     文本里看出来（189pc 的 S3 直传超时由服务端 S3 客户端转述）；
//  3. 兜底：未识别一律 CLOUD_BUSINESS_UNMAPPED（原文保留），禁止静默降级。
//
// 注意兜底的实际裁决：transport.Decide 把 CLOUD_BUSINESS_UNMAPPED 判为
// PolicyFail（终态失败、不重试，见 internal/transport/errors.go）。
// 因此「宁可让上层保守重试」并不成立——可自愈的网络故障必须在第 2 层显式
// 映射成 NET_*，否则一次存储节点超时就会让任务永久失败（P0 缺陷根因）。
package alistadapter

import (
	"context"
	"errors"
	"strings"

	"github.com/cloudsync/drive/internal/model"
	alisterrs "github.com/cloudsync/drive/third_party/alist/core/errs"
)

// bizRule 是一条"错误串子串 → 九族错误码"的匹配规则。
type bizRule struct {
	// substr 是大小写不敏感的匹配串（云端文案，中英混排）。
	substr string
	// code 是映射目标。
	code model.Code
}

// bizRules 是业务错误串匹配表（第 2 层）。
//
// 只收录"语义无歧义"的高频业务码；拿不准的一律落到兜底，
// 避免把"参数错"映射成"凭证过期"触发错误的重新授权流程。
var bizRules = []bizRule{
	// ---- 天翼（189/189pc）会话与登录 ----
	// IP 绑定必须排在 invalidSessionKey 之前：天翼把「会话与登录 IP 不一致」
	// 也包成 InvalidSessionKey，但重授权才是解法（会话本身没过期）。
	{substr: "check ip error", code: model.CodeAuthInvalidGrant},
	{substr: "与登录 ip 绑定", code: model.CodeAuthInvalidGrant},
	{substr: "invalidsessionkey", code: model.CodeAuthExpired},
	{substr: "sessionkey已失效", code: model.CodeAuthExpired},
	{substr: "session过期", code: model.CodeAuthExpired},
	{substr: "用户名或密码", code: model.CodeAuthFailed},
	{substr: "username or password", code: model.CodeAuthFailed},
	{substr: "login failed", code: model.CodeAuthFailed},
	{substr: "验证码", code: model.CodeAuthCaptchaRequired},
	{substr: "verify code", code: model.CodeAuthCaptchaRequired},
	{substr: "captcha", code: model.CodeAuthCaptchaRequired},
	// ---- 天翼（189pc）云端拒发下载链接（P0 十三轮实测：小王子.txt）----
	// "由于版权限制，该文件暂时无法下载"：云端明确拒绝，属永久性（重试无益）。
	{substr: "版权限制", code: model.CodePermDenied},
	{substr: "downloadfilemd5errorcode", code: model.CodePermDenied},
	// ---- 限流与配额 ----
	{substr: "too many requests", code: model.CodeLimitRate429},
	{substr: "请求过于频繁", code: model.CodeLimitRate429},
	{substr: "空间不足", code: model.CodeParamQuotaExceeded},
	{substr: "storage is full", code: model.CodeParamQuotaExceeded},
	{substr: "exceed quota", code: model.CodeParamQuotaExceeded},
	// ---- 资源 ----
	{substr: "已存在", code: model.CodeCloudConflict},
	{substr: "already exists", code: model.CodeCloudConflict},
	{substr: "找不到", code: model.CodeCloudNotFound},
	{substr: "not exist", code: model.CodeCloudNotFound},
	// ---- 网络抖动：传输层症状（P0：天翼 189pc 的 S3 直传超时被当成 unmapped）----
	//
	// 依据：189pc 的直传由**服务端** S3 客户端发起，客户端侧只能看到它转述的
	// Go net/http 文案（types.go RespErr.Error() → "code: S3ClientException ,msg:
	// …Connect to <存储节点>:80 timed out"）。语义等同「存储节点暂不可达」，属
	// 可自愈的网络抖动：映射成 NET_* 才能落到 Decide 的 PolicyBackoff（退避 +
	// 最多 MaxAttempt 次），而不是终态失败。
	//
	// 位置：**放在业务码之后、兜底之前**。业务码（身份/权限/冲突/未找到）比通用
	// 症状词更具体、也更可操作，让它先命中；同时已逐条核对与本节文本的包含关系：
	// "no such host / no such file" 与 "not exist" 互不为子串，"timed out" 不出现在
	// 任何既有规则文本里（回归断言见 TestNetRulesDoNotStealBusinessRules）。
	{substr: "timed out", code: model.CodeNetTimeout},
	{substr: "i/o timeout", code: model.CodeNetTimeout},
	{substr: "tls handshake timeout", code: model.CodeNetTimeout},
	{substr: "timeout", code: model.CodeNetTimeout},
	{substr: "connection reset", code: model.CodeNetReset},
	{substr: "connection refused", code: model.CodeNetReset},
	{substr: "broken pipe", code: model.CodeNetReset},
	{substr: "unexpected eof", code: model.CodeNetReset},
	{substr: "no such host", code: model.CodeNetDNS},
}

// mapError 把底层错误映射为 *model.AppError（nil 透传 nil；AppError 透传）。
//
// op 是操作名（"Init"/"List"/"Put"…），仅用于诊断文案，不参与判定。
func mapError(op string, err error) error {
	if err == nil {
		return nil
	}
	// 已是本项目的 AppError（上层或驱动复用了我们的错误构造）→ 透传。
	if ae, ok := model.AsAppError(err); ok && ae != nil {
		return ae
	}
	// 第 1 层：上下文取消（引擎据此区分"用户取消"与"网络故障"）。
	if errors.Is(err, context.Canceled) {
		return model.E(model.CodeNetCanceled, "%s: %v", op, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return model.E(model.CodeNetTimeout, "%s: %v", op, err)
	}
	// 第 1 层：alist 哨兵错误（经 errs.NewErr 包装后 Cause 仍可判定）。
	switch {
	case alisterrs.IsObjectNotFound(err):
		return model.E(model.CodeCloudNotFound, "%s: %v", op, err)
	case errors.Is(err, alisterrs.StorageNotFound):
		// 存储实例丢失说明适配层的内存合成出了问题，归系统内部错误。
		return model.E(model.CodeSysInternal, "%s: %v", op, err)
	case alisterrs.IsNotSupportError(err):
		return model.E(model.CodeDriverUnsupported, "%s: %v", op, err)
	case alisterrs.IsNotImplement(err):
		return model.E(model.CodeDriverUnsupported, "%s: %v", op, err)
	}
	// 第 2 层：业务错误串匹配。
	msg := strings.ToLower(err.Error())
	for _, r := range bizRules {
		if strings.Contains(msg, r.substr) {
			return model.E(r.code, "%s: %v", op, err)
		}
	}
	// 第 3 层：兜底 —— 未识别一律 unmapped，原文保留供诊断。
	return model.E(model.CodeCloudBusinessUnmapped, "%s: %v", op, err)
}

// isUnsupported 判断错误是否"驱动不支持"（上层据此走降级路径）。
func isUnsupported(err error) bool {
	if errors.Is(err, model.ErrUnsupported) {
		return true
	}
	ae, ok := model.AsAppError(err)
	return ok && ae != nil && ae.Code == model.CodeDriverUnsupported
}
