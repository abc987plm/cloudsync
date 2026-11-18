// SPDX-License-Identifier: AGPL-3.0-or-later
// errmap.go —— 天翼业务码 → 九族映射（T-37 M7，SDD §5.3.4（7）的唯一实现点）。
//
// 本文件把「天翼侧表现」翻译成 model.Code；其上的 7 分类（authprobe.VerdictOf）
// 与账号 8 态转移（model.StatusForCode）由 T-39 的既有链路承接 —— 本文件
// 只负责「天翼方言 → 统一错误码」，不重复实现分类与状态机。
package alist189dual

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// bizRule 是一条业务码映射规则（天翼业务码片段 → model.Code）。
type bizRule struct {
	// match 是业务码/响应文本的匹配片段（大小写不敏感；空 = 只按 HTTP 状态码匹配）。
	match string
	// httpStatus 非 0 表示本规则还要求该状态码（0 = 任意状态码）。
	httpStatus int
	// code 是映射目标（九族统一错误码）。
	code model.Code
}

// bizRules 是映射表（顺序敏感：特殊规则在前，兜底在后）。
//
// 依据 SDD §5.3.4（7）错误码映射表；「待实测」的业务码由 Spike-9 回填本表。
var bizRules = []bizRule{
	// 会话失效（网页协议 sessionKey 过期特征）。
	{match: "sessionKey", httpStatus: http.StatusUnauthorized, code: model.CodeAuthExpired},
	{match: "session expired", httpStatus: http.StatusUnauthorized, code: model.CodeAuthExpired},
	// 凭证作废（改密、异地登录踢出）。
	{match: "password changed", code: model.CodeAuthInvalidGrant},
	{match: "login elsewhere", code: model.CodeAuthInvalidGrant},
	{match: "kicked", code: model.CodeAuthInvalidGrant},
	// 风控特征：验证码 / 滑块 / 人工验证。
	{match: "captcha", code: model.CodeAuthCaptchaRequired},
	{match: "needcheck", code: model.CodeAuthCaptchaRequired},
	{match: "risk_verify", code: model.CodeAuthCaptchaRequired},
	// 频率限制 / 短时封禁。
	{match: "risk_control", code: model.CodeLimitTempBlocked},
	{match: "too_frequent", code: model.CodeLimitTempBlocked},
	{match: "too frequent", code: model.CodeLimitTempBlocked},
	{match: "operation频繁", code: model.CodeLimitTempBlocked},
	// 签名校验失败（系统时间偏差）→ 映射 AUTH_EXPIRED（**不映射为 NET_**，
	// §5.3.4（7）：先校时重试 1 次，仍失败让用户看到时间问题引导）。
	{match: "signature", httpStatus: http.StatusUnauthorized, code: model.CodeAuthExpired},
	{match: "sign_invalid", code: model.CodeAuthExpired},
	// 家庭云角色只读（HTTP 403 + family 上下文由调用方叠加判定）。
	{match: "no permission", httpStatus: http.StatusForbidden, code: model.CodePermReadonly},
	{match: "forbidden", httpStatus: http.StatusForbidden, code: model.CodePermReadonly},
	// 家庭组解散 / 空间不存在。
	{match: "family not exist", httpStatus: http.StatusNotFound, code: model.CodeCloudNotFound},
	{match: "group dismissed", httpStatus: http.StatusNotFound, code: model.CodeCloudNotFound},
	// 配额不足（分空间提示由 UI 层做）。
	{match: "quota exceeded", code: model.CodeParamQuotaExceeded},
	{match: "space not enough", code: model.CodeParamQuotaExceeded},
}

// MapBiz 把一次底层响应折叠成统一错误码。
//
// 判定顺序（先特殊后兜底）：
//  1. HTTP 状态码硬规则（401 未带任何可识别业务码 → 会话失效）；
//  2. 业务码/响应文本匹配 bizRules；
//  3. 其他未识别 → CLOUD_BUSINESS_UNMAPPED（唯一兜底码，禁止裸 CLOUD_UNKNOWN，
//     bizCode 原样带回供 metrics_daily 收集，§5.3.4（7））。
func MapBiz(bizCode string, httpStatus int) model.Code {
	biz := strings.ToLower(strings.TrimSpace(bizCode))
	for _, r := range bizRules {
		if r.match == "" {
			continue
		}
		if r.httpStatus != 0 && r.httpStatus != httpStatus {
			continue
		}
		if biz != "" && strings.Contains(biz, strings.ToLower(r.match)) {
			return r.code
		}
	}
	// HTTP 状态码兜底规则。
	switch httpStatus {
	case http.StatusUnauthorized:
		return model.CodeAuthExpired // 401 无业务码特征 = 会话失效（保守正确）
	case http.StatusForbidden:
		return model.CodePermReadonly
	case http.StatusNotFound:
		return model.CodeCloudNotFound
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return model.CodeLimitTempBlocked
	}
	if biz != "" {
		return model.CodeCloudBusinessUnmapped
	}
	return model.CodeNetReset
}

// WrapBizError 把底层错误折叠成 *model.AppError（驱动方法的统一出口）。
//
// bizCode 从响应体提取（外层 JSON 的任意 result/msg/code 字段）；
// httpStatus 为 0 表示未拿到 HTTP 状态（纯网络错误 → NET_ 族，交给上层既有映射）。
//
// P0 防线（2026-11-18）：bizCode 为空且 cause 非 nil 时，**不得**把它降级成
// 默认的 NET_RESET——那是"业务码解析失败"的兜底，会把真实错误码吞掉。
// 此时直接采用 cause 的错误码，message 携带底层错误文本，保证上游可诊断
// （此前把 err.Error() 当响应体喂给 ExtractBizCode 必然解析失败，最终只剩
// 一条 "qr_poll: " 空消息）。
func WrapBizError(op string, bizCode string, httpStatus int, cause error) *model.AppError {
	code := MapBiz(bizCode, httpStatus)
	if cause == nil {
		return model.E(code, "%s: %s", op, bizCode)
	}
	if strings.TrimSpace(bizCode) == "" {
		if c := model.CodeOf(cause); c != "" {
			code = c // 用 cause 的真实错误码，绝不默认 NET_RESET
		}
		return model.Wrap(code, cause, "%s: %s", op, cause.Error())
	}
	return model.Wrap(code, cause, "%s: %s", op, bizCode)
}

// NormalizeAuthError 保证驱动授权面的错误不裸抛且保留真实原因（P0 双吞修复）。
//
// 入参已是 *AppError（或包装了 AppError）→ 原样返回（code+message 都不丢）；
// 否则按 cause 的错误码包装，message 携带底层错误文本。
// 注意：绝不把 err.Error()（错误文本）当作 HTTP 响应体喂给 ExtractBizCode。
func NormalizeAuthError(op string, err error) error {
	if err == nil {
		return nil
	}
	if ae, ok := model.AsAppError(err); ok {
		return ae
	}
	return model.Wrap(model.CodeOf(err), err, "%s: %s", op, err.Error())
}

// ExtractBizCode 从响应体提取业务码（宽松提取：result / code / errorCode 任一非零）。
func ExtractBizCode(body []byte) string {
	var probe struct {
		Result    any    `json:"result"`
		Code      any    `json:"code"`
		ErrorCode string `json:"errorCode"`
		Msg       string `json:"msg"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return ""
	}
	switch v := probe.Result.(type) {
	case string:
		if v != "" && v != "0" {
			return v
		}
	case float64:
		if v != 0 {
			return formatBizInt(v)
		}
	}
	switch v := probe.Code.(type) {
	case string:
		if v != "" && v != "0" {
			return v
		}
	case float64:
		if v != 0 {
			return formatBizInt(v)
		}
	}
	if probe.ErrorCode != "" {
		return probe.ErrorCode
	}
	// msg 里的风控特征短语也是「业务码」（如"操作过于频繁"）。
	return probe.Msg
}

func formatBizInt(v float64) string {
	return strings.TrimSuffix(strings.TrimPrefix(
		strings.TrimSpace(jsonNumber(v)), "0"), ".")
}

func jsonNumber(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// DetectRiskFeatures 从响应体识别风控特征（验证码 / 短时封禁）。
//
// 用于 AuthProbe 的 verdict 分类与探测预算的「上次探测触发风控 → 拉长到 60min」。
func DetectRiskFeatures(body []byte) (captcha, tempBlocked bool) {
	lower := strings.ToLower(string(body))
	for _, kw := range []string{"captcha", "needcheck", "risk_verify", "verifycode", "滑块"} {
		if strings.Contains(lower, kw) {
			captcha = true
			break
		}
	}
	for _, kw := range []string{"risk_control", "too_frequent", "too frequent", "blacklist", "temp_block"} {
		if strings.Contains(lower, kw) {
			tempBlocked = true
			break
		}
	}
	return captcha, tempBlocked
}

// IsParseFailure 判断一个错误是否算「协议解析失败」（降级状态机的计数输入）。
//
// 计数范围（§5.3.4（3）「189pc 连续 3 次解析失败」）：
//   - 显式 DRIVER_PROTOCOL_CHANGED（响应结构突变 / 字段缺失）；
//   - JSON 解析错误（encoding/json 的语法/类型错误——响应结构变化的最常见表现）。
//
// 网络错误（NET_*）与业务错误（风控/验证码）**不**计入解析失败——
// 它们不代表协议变更，降级解决不了。
func IsParseFailure(err error) bool {
	if err == nil {
		return false
	}
	if ae, ok := model.AsAppError(err); ok {
		return ae.Code == model.CodeDriverProtocolChange
	}
	// 非 AppError 的 JSON 解析错误（底层适配层未折叠的原生错误）。
	var syntax *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if asJSONSyntax(err, &syntax) || asJSONType(err, &typeErr) {
		return true
	}
	return false
}

// asJSONSyntax / asJSONType 是 errors.As 的窄封装（保持本文件 import 面干净）。
func asJSONSyntax(err error, target **json.SyntaxError) bool {
	for err != nil {
		if e, ok := err.(*json.SyntaxError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func asJSONType(err error, target **json.UnmarshalTypeError) bool {
	for err != nil {
		if e, ok := err.(*json.UnmarshalTypeError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// MapVerdict 把统一错误码折叠成探测 7 分类（authprobe 的 verdict 输入面；
// 与 T-39 的 classify.go 语义一致，此处为驱动侧的等价映射——AuthProbe
// 返回值自带 verdict，不经 authprobe.Loop 也能给出正确分类）。
func MapVerdict(code model.Code) model.ProbeVerdict {
	switch code {
	case model.CodeAuthExpired:
		return model.ProbeExpired
	case model.CodeAuthInvalidGrant:
		return model.ProbeInvalidGrant
	case model.CodeAuthCaptchaRequired:
		return model.ProbeCaptchaRequired
	case model.CodeLimitTempBlocked:
		return model.ProbeTempBlocked
	case model.CodeDriverProtocolChange:
		return model.ProbeProtocolChanged
	case model.CodeNetTimeout, model.CodeNetDNS, model.CodeNetTLS, model.CodeNetReset,
		model.CodeNetCanceled:
		return model.ProbeNetError
	default:
		// 未映射业务码保守归 net_error（不改账号状态，T-39 约定）。
		return model.ProbeNetError
	}
}
