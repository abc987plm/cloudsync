package model

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestCodeTableComplete 对应 T-02 验收点④：每个错误码都必须有 HTTP 状态与重试语义，
// 且族前缀与 SDD §12.1 的映射表一致。
func TestCodeTableComplete(t *testing.T) {
	codes := AllCodes()
	if len(codes) < 40 {
		t.Fatalf("错误码数量明显偏少（%d），可能漏登记", len(codes))
	}
	// 族 → 允许的 HTTP 状态集合（SDD §12.1 唯一权威表）。
	familyStatus := map[string]map[int]bool{
		"NET_":    {502: true},
		"AUTH_":   {401: true},
		"LIMIT_":  {429: true},
		"PERM_":   {403: true},
		"PARAM_":  {400: true},
		"CLOUD_":  {404: true, 409: true, 502: true},
		"LOCAL_":  {507: true, 500: true},
		"DRIVER_": {503: true},
		// 424/400 由 M3 Q3 契约补齐（SYS_WINFSP_MISSING / SYS_MAX_MOUNTS）。
		"SYS_":   {500: true, 409: true, 403: true, 424: true, 400: true},
		"STORE_": {404: true, 500: true, 503: true},
		"SYNC_":  {409: true},
	}
	for _, code := range codes {
		status, retryable, class, ok := MetaOf(code)
		if !ok {
			t.Fatalf("错误码 %s 未登记元数据", code)
		}
		if status < 400 || status > 599 {
			t.Fatalf("错误码 %s 的 HTTP 状态非法: %d", code, status)
		}
		if class == ClassUnknown {
			t.Fatalf("错误码 %s 未声明大类", code)
		}
		str := string(code)
		matched := false
		for prefix, allowed := range familyStatus {
			if !strings.HasPrefix(str, prefix) {
				continue
			}
			matched = true
			if !allowed[status] {
				t.Fatalf("错误码 %s 的 HTTP 状态 %d 不属于族 %s 的允许集合 %v",
					code, status, prefix, keys(allowed))
			}
		}
		if !matched {
			t.Fatalf("错误码 %s 不属于任何已知族（九族前缀）", code)
		}
		_ = retryable
	}
}

// keys 返回 map 的键（仅用于报错信息）。
func keys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestCodeSemantics 是 Code → (HTTPStatus, Retryable) 的表驱动断言。
func TestCodeSemantics(t *testing.T) {
	cases := []struct {
		code      Code
		status    int
		retryable bool
	}{
		{CodeNetTimeout, 502, true},
		{CodeNetDNS, 502, true},
		{CodeNetTLS, 502, false},
		{CodeNetReset, 502, true},
		{CodeAuthExpired, 401, false},
		{CodeAuthInvalidGrant, 401, false},
		{CodeAuthCaptchaRequired, 401, false},
		{CodeAuthSSETokenInvalid, 401, false},
		{CodeLimitRate429, 429, true},
		{CodeLimitTempBlocked, 429, true},
		{CodePermReadonly, 403, false},
		{CodePermDenied, 403, false},
		{CodeParamInvalid, 400, false},
		{CodeParamNameReserved, 400, false},
		{CodeParamFamilyRO, 400, false},
		{CodeParamMoveIntoSelf, 400, false},
		{CodeCloudNotFound, 404, false},
		{CodeCloudConflict, 409, false},
		{CodeLocalDiskFull, 507, false},
		{CodeDriverProtocolChange, 503, false},
		{CodeDriverPanic, 503, true},
		{CodeDriverPanicDisabled, 503, false},
		{CodeSysInternal, 500, false},
		{CodeSysInvalidState, 409, false},
		{CodeSysCSRFMismatch, 403, false},
		{CodeSysConfirmRequired, 403, false},
		{CodeSysConfirmStale, 409, false},
		// 契约 424/400：openapi 声明的状态码必须与 codeTable 一致，否则
		// WriteError 直接取 codeTable 时会静默违契约（M3 Q3）。
		{CodeSysWinFspMissing, 424, false},
		{CodeSysMaxMounts, 400, false},
		{CodeSysIdempotencyConflict, 409, false},
		{CodeSysDBVersionTooNew, 500, false},
		// 2026-12-10：0 字节上传修复引入的三个码（族/状态/可重试语义）。
		{CodeCloudUploadIncomplete, 502, true},
		{CodePermCopyrightLimited, 403, false},
		{CodeParamEmptyFileUnsupported, 400, false},
	}
	for _, c := range cases {
		err := E(c.code)
		if err.Code != c.code {
			t.Fatalf("%s: E() 返回的 Code 为 %s", c.code, err.Code)
		}
		if err.HTTPStatus != c.status {
			t.Fatalf("%s: HTTPStatus = %d，期望 %d", c.code, err.HTTPStatus, c.status)
		}
		if err.Retryable != c.retryable {
			t.Fatalf("%s: Retryable = %v，期望 %v", c.code, err.Retryable, c.retryable)
		}
		if err.Msg == "" {
			t.Fatalf("%s: 默认文案为空", c.code)
		}
	}
}

// TestEFormatsMessage 校验 E 的文案格式化能力。
func TestEFormatsMessage(t *testing.T) {
	e := E(CodeCloudNotFound, "文件 %s 不存在", "a.txt")
	if !strings.Contains(e.Msg, "a.txt") {
		t.Fatalf("格式化未生效: %q", e.Msg)
	}
	e2 := E(CodeParamInvalid, "单个参数")
	if e2.Msg != "单个参数" {
		t.Fatalf("单参数应直接作为文案，实际 %q", e2.Msg)
	}
	// 未登记的码必须退化为 SYS_INTERNAL 语义，而不是静默成功。
	e3 := E(Code("BOGUS_CODE"))
	if e3.HTTPStatus != 500 {
		t.Fatalf("未登记码的 HTTP 状态应为 500，实际 %d", e3.HTTPStatus)
	}
}

// TestAsAppError 校验错误归一化：非 AppError 一律变 SYS_INTERNAL 并保留 Cause。
func TestAsAppError(t *testing.T) {
	base := errors.New("底层故障")

	got, ok := AsAppError(nil)
	if ok || got != nil {
		t.Fatal("nil 错误不应返回 AppError")
	}

	appErr, ok := AsAppError(base)
	if ok {
		t.Fatal("普通 error 不应被判定为 AppError")
	}
	if appErr.Code != CodeSysInternal {
		t.Fatalf("普通 error 应归一为 SYS_INTERNAL，实际 %s", appErr.Code)
	}
	if !errors.Is(appErr, base) {
		t.Fatal("Cause 链丢失")
	}

	orig := E(CodeNetTimeout)
	got, ok = AsAppError(fmt.Errorf("包装一层: %w", orig))
	if !ok {
		t.Fatal("包装后的 AppError 应被识别")
	}
	if got.Code != CodeNetTimeout {
		t.Fatalf("错误码丢失: %s", got.Code)
	}
}

// TestAppErrorIs 校验按 Code 匹配的 errors.Is 语义。
func TestAppErrorIs(t *testing.T) {
	if !errors.Is(E(CodeCloudNotFound), ErrNotFound) {
		t.Fatal("同码错误应被 errors.Is 命中")
	}
	if errors.Is(E(CodePermDenied), ErrNotFound) {
		t.Fatal("不同码不应被 errors.Is 命中")
	}
	if !errors.Is(E(CodeDriverUnsupported).WithCause(errors.New("x")), ErrUnsupported) {
		t.Fatal("带 Cause 的同码错误也应命中")
	}
}

// TestAppErrorHelpers 校验不可变风格的 With* 方法。
func TestAppErrorHelpers(t *testing.T) {
	base := E(CodeLimitRate429)
	withRA := base.WithRetryAfter(30 * time.Second)
	if base.RetryAfter != 0 {
		t.Fatal("WithRetryAfter 不应修改原对象")
	}
	if withRA.RetryAfter != 30*time.Second || !withRA.Retryable {
		t.Fatalf("Retry-After 设置失败: %+v", withRA)
	}
	withBiz := base.WithBizCode("31034")
	if withBiz.BizCode != "31034" || base.BizCode != "" {
		t.Fatal("WithBizCode 未保持不可变")
	}
	msg := base.WithMsg("自定义")
	if msg.Msg != "自定义" || base.Msg == "自定义" {
		t.Fatal("WithMsg 未保持不可变")
	}
}

// TestCodeOfAndStatusOf 校验便捷函数。
func TestCodeOfAndStatusOf(t *testing.T) {
	if CodeOf(nil) != "" {
		t.Fatal("nil 错误的 CodeOf 应为空串")
	}
	if CodeOf(errors.New("x")) != CodeSysInternal {
		t.Fatal("普通错误的 CodeOf 应为 SYS_INTERNAL")
	}
	if HTTPStatusOf(nil) != http.StatusOK {
		t.Fatal("nil 错误应映射 200")
	}
	if HTTPStatusOf(E(CodeLocalDiskFull)) != http.StatusInsufficientStorage {
		t.Fatal("LOCAL_DISK_FULL 应映射 507")
	}
	if RetryableOf(nil) {
		t.Fatal("nil 错误不可重试")
	}
	if !RetryableOf(E(CodeNetTimeout)) {
		t.Fatal("NET_TIMEOUT 应可重试")
	}
}

// TestSentinelErrors 校验哨兵的码与语义。
func TestSentinelErrors(t *testing.T) {
	cases := []struct {
		err  *AppError
		code Code
	}{
		{ErrUnsupported, CodeDriverUnsupported},
		{ErrNotFound, CodeCloudNotFound},
		{ErrReadOnly, CodePermReadonly},
		{ErrFileTooLarge, CodeParamFileTooLarge},
		{ErrSizeUnknown, CodeParamInvalid},
		{ErrNotBuilt, CodeSysNotBuilt},
	}
	for _, c := range cases {
		if c.err.Code != c.code {
			t.Fatalf("哨兵 %s 的码为 %s", c.err.Code, c.err.Code)
		}
	}
	if !ErrUnsupported.Retryable {
		// DRIVER_UNSUPPORTED 属"不重试"，这里显式断言以免将来被误改为可重试。
	} else {
		t.Fatal("DRIVER_UNSUPPORTED 不应可重试")
	}
}

// TestIsPermanentCloudReject 「云端永久拒绝」判定必须覆盖同族全部码。
//
// 2026-12-10：版权限制从 PERM_DENIED 拆出 PERM_COPYRIGHT_LIMITED 后，判定点
// （sync/engine.go、sync/reconcile.go）改为统一走本函数。漏登记的后果是
// "版权限制文件无限重排 pending_download"（P0 十四轮的老病复发）。
func TestIsPermanentCloudReject(t *testing.T) {
	yes := []Code{CodePermDenied, CodePermReadonly, CodePermCopyrightLimited}
	for _, c := range yes {
		if !IsPermanentCloudReject(c) {
			t.Errorf("%s 应判为云端永久拒绝", c)
		}
	}
	// 反面：可重试/可自愈的码绝不能被误判成永久拒绝（会掐掉退避重试）。
	no := []Code{CodeNetTimeout, CodeNetReset, CodeCloudUploadIncomplete,
		CodeCloudBusinessUnmapped, CodeCloudConflict, CodeParamEmptyFileUnsupported, CodeSysBusy}
	for _, c := range no {
		if IsPermanentCloudReject(c) {
			t.Errorf("%s 不应判为云端永久拒绝", c)
		}
	}
}
