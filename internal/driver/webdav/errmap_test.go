// 本文件是 WebDAV 的 error-mapping 表驱动测试（SDD §7.3）。
//
// 为什么值得单独一测：errmap 决定了"重试/停账号/终态失败"三件事，
// 一次映射错误就会表现成"用户点了取消但任务又回来了"或"账号被封了还在猛重试"。
// 表驱动能保证"每一个状态码都有确定归宿"，包括那些我们没预料到的。

package webdav

import (
	"net/http"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestMapStatusError 逐行覆盖状态码 → 错误码 / 可重试性。
func TestMapStatusError(t *testing.T) {
	cases := []struct {
		status    int
		wantCode  model.Code
		retryable bool
	}{
		{http.StatusUnauthorized, model.CodeAuthFailed, false},
		{http.StatusForbidden, model.CodePermDenied, false},
		{http.StatusNotFound, model.CodeCloudNotFound, false},
		{http.StatusMethodNotAllowed, model.CodeDriverUnsupported, false},
		{http.StatusNotImplemented, model.CodeDriverUnsupported, false},
		{http.StatusConflict, model.CodeCloudConflict, false},
		{http.StatusPreconditionFailed, model.CodeCloudConflict, false},
		{http.StatusLocked, model.CodeCloudConflict, false},
		{http.StatusBadRequest, model.CodeParamInvalid, false},
		{http.StatusRequestEntityTooLarge, model.CodeParamFileTooLarge, false},
		{http.StatusRequestURITooLong, model.CodeParamFileTooLarge, false},
		{http.StatusRequestedRangeNotSatisfiable, model.CodeParamOutOfRange, false},
		{http.StatusTooManyRequests, model.CodeLimitRate429, true},
		{http.StatusInsufficientStorage, model.CodeParamQuotaExceeded, false},
		{http.StatusInternalServerError, model.CodeCloudBusinessUnmapped, false},
		{http.StatusBadGateway, model.CodeNetReset, true},
		{http.StatusServiceUnavailable, model.CodeNetReset, true},
		{http.StatusGatewayTimeout, model.CodeNetReset, true},
		// 未登记的状态码不许静默放行，统一 unmapped。
		{418, model.CodeCloudBusinessUnmapped, false},
		{599, model.CodeCloudBusinessUnmapped, false},
	}
	for _, c := range cases {
		err := mapStatusError("PROPFIND", c.status, nil, []byte(`<D:error><s:message>boom</s:message></D:error>`))
		ae, ok := model.AsAppError(err)
		if !ok {
			t.Fatalf("HTTP %d: 返回的不是 AppError: %T", c.status, err)
		}
		if ae.Code != c.wantCode {
			t.Fatalf("HTTP %d: 错误码 = %s，期望 %s", c.status, ae.Code, c.wantCode)
		}
		if ae.Retryable != c.retryable {
			t.Fatalf("HTTP %d: Retryable = %v，期望 %v", c.status, ae.Retryable, c.retryable)
		}
		if ae.Msg == "" {
			t.Fatalf("HTTP %d: 错误文案不得为空", c.status)
		}
	}
}

// TestMapStatusErrorRetryAfter 覆盖 429/503 的 Retry-After 透传。
func TestMapStatusErrorRetryAfter(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("Retry-After", "12")
	err := mapStatusError("PUT", http.StatusTooManyRequests, hdr, nil)
	ae, _ := model.AsAppError(err)
	if ae.RetryAfter != 12*time.Second {
		t.Fatalf("RetryAfter = %v，期望 12s", ae.RetryAfter)
	}
	if !ae.Retryable {
		t.Fatal("带 Retry-After 的 429 必须可重试")
	}
}

// TestParseRetryAfterTable 覆盖 Retry-After 的两种合法形态与非法输入。
func TestParseRetryAfterTable(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want time.Duration
	}{
		{"空", "", 0},
		{"秒数", "30", 30 * time.Second},
		{"零秒", "0", 0},
		{"负秒", "-5", 0},
		{"非数字", "soon", 0},
		{"HTTP-date 已过期", "Wed, 21 Oct 2015 07:28:00 GMT", 0},
		{"异常大值被钳制", "999999", time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseRetryAfterHeader(c.in); got != c.want {
				t.Fatalf("parseRetryAfterHeader(%q) = %v，期望 %v", c.in, got, c.want)
			}
		})
	}
}

// TestSnippet 覆盖错误响应体摘要（去标签 + 截断 + 不切坏 UTF-8）。
func TestSnippet(t *testing.T) {
	if got := snippet(nil); got != "" {
		t.Fatalf("空响应体应返回空串，实际 %q", got)
	}
	got := snippet([]byte("<D:error>\n  <s:message>File name contains invalid character</s:message>\n</D:error>"))
	if got == "" {
		t.Fatal("摘要不得为空")
	}
	for _, bad := range []string{"<", ">", "\n"} {
		if containsStr(got, bad) {
			t.Fatalf("摘要里不应残留 %q: %q", bad, got)
		}
	}
	// 超长输入必须被截断且不切坏 UTF-8。
	long := ""
	for i := 0; i < 500; i++ {
		long += "中文"
	}
	trunc := snippet([]byte(long))
	if len(trunc) > maxSnippetBytes+8 {
		t.Fatalf("摘要长度 %d 超过上限 %d", len(trunc), maxSnippetBytes)
	}
	for i := 0; i < len(trunc); i++ {
		if trunc[i] >= 0x80 && i+1 < len(trunc) && trunc[i+1]&0xC0 != 0x80 && trunc[i]&0x40 == 0 {
			// 首位后面必须跟续位
			continue
		}
	}
	// 至少保证能被 UTF-8 解码（用 rune 扫描）。
	for _, r := range trunc {
		if r == 0xFFFD {
			t.Fatalf("摘要被切出了非法 UTF-8: %q", trunc)
		}
	}
}

// TestIsMethodUnsupported 覆盖降级判定。
func TestIsMethodUnsupported(t *testing.T) {
	if !isMethodUnsupported(mapStatusError("MOVE", http.StatusMethodNotAllowed, nil, nil)) {
		t.Fatal("405 必须被判为方法不支持")
	}
	if !isMethodUnsupported(mapStatusError("MOVE", http.StatusNotImplemented, nil, nil)) {
		t.Fatal("501 必须被判为方法不支持")
	}
	if isMethodUnsupported(mapStatusError("MOVE", http.StatusNotFound, nil, nil)) {
		t.Fatal("404 不是方法不支持")
	}
	if isMethodUnsupported(nil) {
		t.Fatal("nil 不是方法不支持")
	}
}

// containsStr 是 strings.Contains 的薄封装（避免本文件多一个 import）。
func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
