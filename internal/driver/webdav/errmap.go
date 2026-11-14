// 本文件承载 WebDAV 的"HTTP 状态码 → 九族错误码"映射（SDD §7.3）。
//
// 为什么单独一个文件：errmap 是驱动与上层的唯一错误契约面。
// 传输引擎的"是否重试/是否停账号/是否终态失败"三件事全部由这里的映射决定，
// 所以它必须能被表驱动测试逐行覆盖（webdav_errmap_test.go）。
//
// 映射原则：
//  1. 认证类（401/403）**不可重试** —— 重试只会把账号撞进更长的封禁；
//  2. 限流类（429）可重试，且必须把 Retry-After 带出去（引擎按它排优先级）；
//  3. 服务端 5xx 分两种：500 是"服务端代码缺陷"（不可重试，报 unmapped）；
//     502/503/504 是"上游暂时不可达"（可重试，映射到 NET_RESET）；
//  4. 未识别的状态码**不许静默降级**：一律 CLOUD_BUSINESS_UNMAPPED 并保留状态码。

package webdav

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// maxSnippetBytes 是错误响应体摘要的字节上限（只用于日志/诊断文案）。
const maxSnippetBytes = 180

// mapStatusError 把"非期望状态码"映射成 *model.AppError。
//
// op 是操作名（"PROPFIND"/"PUT"…），仅用于文案；serverMsg 是响应体摘要。
func mapStatusError(op string, status int, header http.Header, body []byte) error {
	detail := snippet(body)
	msg := op + ": HTTP " + strconv.Itoa(status)
	if detail != "" {
		msg += " " + detail
	}
	switch status {
	// ---- 认证 / 权限 ----
	case http.StatusUnauthorized: // 401
		return model.E(model.CodeAuthFailed, "%s", msg)
	case http.StatusForbidden: // 403
		// 403 也可能是"账号配额已满"，但标准 WebDAV 分不出来，统一按权限处理，
		// 配额场景由 PUT 返回 507 覆盖。
		return model.E(model.CodePermDenied, "%s", msg)
	case http.StatusMethodNotAllowed, http.StatusNotImplemented: // 405 / 501
		return model.E(model.CodeDriverUnsupported, "%s", msg)

	// ---- 资源 ----
	case http.StatusNotFound: // 404
		return model.E(model.CodeCloudNotFound, "%s", msg)
	case http.StatusConflict, // 409
		http.StatusPreconditionFailed, // 412
		http.StatusLocked:             // 423 RFC 4918 资源被锁
		return model.E(model.CodeCloudConflict, "%s", msg)
	case http.StatusBadRequest: // 400
		return model.E(model.CodeParamInvalid, "%s", msg)
	case http.StatusRequestEntityTooLarge, // 413
		http.StatusRequestURITooLong: // 414
		return model.E(model.CodeParamFileTooLarge, "%s", msg)
	case http.StatusRequestedRangeNotSatisfiable: // 416
		return model.E(model.CodeParamOutOfRange, "%s", msg)

	// ---- 限流 ----
	case http.StatusTooManyRequests: // 429
		return applyRetryAfter(model.E(model.CodeLimitRate429, "%s", msg), header)
	case http.StatusInsufficientStorage: // 507
		return model.E(model.CodeParamQuotaExceeded, "%s", msg)

	// ---- 服务端 ----
	case http.StatusInternalServerError: // 500
		return model.E(model.CodeCloudBusinessUnmapped, "%s", msg)
	case http.StatusBadGateway, // 502
		http.StatusServiceUnavailable, // 503
		http.StatusGatewayTimeout:     // 504
		return applyRetryAfter(model.E(model.CodeNetReset, "%s", msg), header)
	}
	// 兜底：未识别的状态码不许静默放行（否则上层会把 3xx/4xx 当成功）。
	if status >= 500 {
		return model.E(model.CodeCloudBusinessUnmapped, "%s", msg)
	}
	return model.E(model.CodeCloudBusinessUnmapped, "%s", msg)
}

// applyRetryAfter 若响应带 Retry-After 则写入错误的建议等待时长。
func applyRetryAfter(err *model.AppError, header http.Header) error {
	if header == nil {
		return err
	}
	d := parseRetryAfterHeader(header.Get("Retry-After"))
	if d <= 0 {
		return err
	}
	return err.WithRetryAfter(d)
}

// parseRetryAfterHeader 解析 Retry-After（秒数或 HTTP-date），上限 1 小时。
func parseRetryAfterHeader(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return capRetryAfter(time.Duration(secs) * time.Second)
	}
	if t, err := http.ParseTime(v); err == nil {
		return capRetryAfter(time.Until(t))
	}
	return 0
}

// capRetryAfter 把等待时长钳制到 [0, 1h]，避免被服务端的荒唐值拖死任务。
func capRetryAfter(d time.Duration) time.Duration {
	const maxWait = time.Hour
	if d <= 0 {
		return 0
	}
	if d > maxWait {
		return maxWait
	}
	return d
}

// snippet 把响应体压成一行可读摘要（去标签、压空白、截断）。
//
// 为什么保留响应体摘要：WebDAV 的 4xx 常常把原因写在 XML 的 <s:message> 里
// （SabreDAV 的 "File name contains at least one invalid character" 之类），
// 没有它，用户只会看到"HTTP 400"，完全无法自救。
func snippet(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	if len(body) > 8*maxSnippetBytes {
		body = body[:8*maxSnippetBytes]
	}
	s := strings.Map(func(r rune) rune {
		switch r {
		case '<', '>':
			return ' '
		case '\r', '\n', '\t':
			return ' '
		}
		return r
	}, string(body))
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxSnippetBytes {
		// 按 rune 边界截断，避免切出半个 UTF-8 序列。
		cut := maxSnippetBytes
		for cut > 0 && (s[cut]&0xC0) == 0x80 {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// isMethodUnsupported 判断错误是否"该方法不支持"（405/501 的映射结果）。
//
// 降级路径（MOVE → COPY+DELETE、COPY → 递归 GET+PUT）靠它决策。
func isMethodUnsupported(err error) bool {
	return errorCodeOf(err) == model.CodeDriverUnsupported
}

// errorCodeOf 返回错误的九族错误码；非 *AppError 返回空串。
func errorCodeOf(err error) model.Code {
	ae, ok := model.AsAppError(err)
	if !ok || ae == nil {
		return ""
	}
	return ae.Code
}

// refineSourceMissing 把"源不存在"的 403 纠正为 CLOUD_NOT_FOUND。
//
// 为什么需要它：RFC 4918 规定 MOVE/COPY 的源不存在应回 404，但实现并不一致
// （golang.org/x/net/webdav 就回 403）。403 会被映射成 PERM_DENIED，
// 用户看到"权限不足"却怎么改权限都没用 —— 这类"文案把人带沟里"的错误
// 必须在校验一次源之后纠正。只在错误路径上多发一次 PROPFIND，不进入热路径。
func refineSourceMissing(ctx context.Context, cli *client, fromRel string, cause error) error {
	if errorCodeOf(cause) != model.CodePermDenied {
		return cause
	}
	if ctx.Err() != nil {
		return cause
	}
	if _, err := cli.propfindOne(ctx, fromRel); err != nil {
		if errorCodeOf(err) == model.CodeCloudNotFound {
			return err
		}
	}
	return cause
}
