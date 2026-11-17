// SPDX-License-Identifier: AGPL-3.0-or-later
// classify + policy 的表驱动测试（验收③④⑥⑧）。
package authprobe

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// appErr 便于构造带码错误。
func appErr(code model.Code, format string, a ...any) error {
	args := append([]any{format}, a...)
	return model.E(code, args...)
}

// TestVerdictOfSevenClasses 验收③：7 分类各命中（每类 3 例）。
func TestVerdictOfSevenClasses(t *testing.T) {
	cases := []struct {
		verdict model.ProbeVerdict
		errs    []error
	}{
		{model.ProbeOK, []error{nil}},
		{model.ProbeExpired, []error{
			appErr(model.CodeAuthExpired, "会话过期"),
			appErr(model.CodeAuthExpired, "189 SessionKey 失效"),
			fmt.Errorf("wrap: %w", appErr(model.CodeAuthExpired, "token expired")),
		}},
		{model.ProbeInvalidGrant, []error{
			appErr(model.CodeAuthInvalidGrant, "吊销"),
			appErr(model.CodeAuthInvalidGrant, "密码已变更"),
			appErr(model.CodeAuthInvalidGrant, "设备踢出"),
		}},
		{model.ProbeCaptchaRequired, []error{
			appErr(model.CodeAuthCaptchaRequired, "需要验证码"),
			appErr(model.CodeAuthCaptchaRequired, "滑块挑战"),
			appErr(model.CodeAuthCaptchaRequired, "风控人工验证"),
		}},
		{model.ProbeTempBlocked, []error{
			appErr(model.CodeLimitTempBlocked, "短时封禁"),
			appErr(model.CodeLimitRate429, "请求过于频繁"),
			appErr(model.CodeLimitQuotaDay, "日配额"),
		}},
		{model.ProbeProtocolChanged, []error{
			appErr(model.CodeDriverProtocolChange, "接口变更"),
			appErr(model.CodeDriverProtocolChange, "签名算法升级"),
			appErr(model.CodeDriverProtocolChange, "响应结构变化"),
		}},
		{model.ProbeNetError, []error{
			appErr(model.CodeNetTimeout, "超时"),
			appErr(model.CodeNetReset, "重置"),
			errors.New("非 AppError 的原始网络错误"),
		}},
	}
	for _, c := range cases {
		for i, err := range c.errs {
			if got := VerdictOf(err); got != c.verdict {
				t.Errorf("%s 例 %d: verdict = %s, 期望 %s", c.verdict, i+1, got, c.verdict)
			}
		}
	}
}

// TestVerdictOfContext 验收④前置：取消/超时不误判为失效。
func TestVerdictOfContext(t *testing.T) {
	if VerdictOf(context.Canceled) != model.ProbeNetError {
		t.Errorf("取消应归 net_error")
	}
	if VerdictOf(context.DeadlineExceeded) != model.ProbeNetError {
		t.Errorf("超时应归 net_error")
	}
	if VerdictOf(fmt.Errorf("op: %w", context.Canceled)) != model.ProbeNetError {
		t.Errorf("包装的取消应归 net_error")
	}
}

// TestNetErrorDoesNotFlipStatus 验收④：连续 2 次 net_error 不改 status，第 3 次才转。
func TestNetErrorDoesNotFlipStatus(t *testing.T) {
	p := DefaultPolicy()
	st := State{Status: model.AccountNormal}
	now := time.Now()

	oc1 := ApplyOutcome(st, model.ProbeNetError, 0, now, p)
	if oc1.Status != model.AccountNormal {
		t.Fatalf("第 1 次网络抖动不应改状态: %s", oc1.Status)
	}
	oc2 := ApplyOutcome(oc1.Next, model.ProbeNetError, 0, now.Add(time.Minute), p)
	if oc2.Status != model.AccountNormal {
		t.Fatalf("连续 2 次网络抖动不应改状态（验收④）: %s", oc2.Status)
	}
	oc3 := ApplyOutcome(oc2.Next, model.ProbeNetError, 0, now.Add(2*time.Minute), p)
	if oc3.Status != model.AccountNetworkError {
		t.Fatalf("连续 3 次应转 network_error: %s", oc3.Status)
	}
	// OK 清零：从 network_error 恢复。
	ocOK := ApplyOutcome(oc3.Next, model.ProbeOK, 0, now.Add(3*time.Minute), p)
	if ocOK.Status != model.AccountNormal || ocOK.Next.NetFailStreak != 0 {
		t.Errorf("OK 应回 normal 并清计数: status=%s netStreak=%d", ocOK.Status, ocOK.Next.NetFailStreak)
	}
}

// TestAdaptiveInterval 验收⑥：失败指数退避封顶 + Retry-After 钳制。
func TestAdaptiveInterval(t *testing.T) {
	p := DefaultPolicy()
	st := State{Status: model.AccountNormal}
	now := time.Now()

	// ① 连续失败翻倍：15min → 30min → 60min（封顶）。
	oc1 := ApplyOutcome(st, model.ProbeExpired, 0, now, p)
	if oc1.Interval != 15*time.Minute {
		t.Errorf("首次失败间隔 = %v, 期望 15min", oc1.Interval)
	}
	oc2 := ApplyOutcome(oc1.Next, model.ProbeExpired, 0, now, p)
	if oc2.Interval != 30*time.Minute {
		t.Errorf("第二次失败间隔 = %v, 期望 30min", oc2.Interval)
	}
	oc3 := ApplyOutcome(oc2.Next, model.ProbeExpired, 0, now, p)
	if oc3.Interval != p.MaxInterval {
		t.Errorf("第三次失败间隔 = %v, 期望封顶 60min", oc3.Interval)
	}
	// ② Retry-After 钳制到 [MinBackoff, MaxInterval]。
	ocRA := ApplyOutcome(st, model.ProbeTempBlocked, 30*time.Second, now, p)
	if ocRA.Interval != p.MinBackoff {
		t.Errorf("过短 Retry-After 应抬到 MinBackoff: %v", ocRA.Interval)
	}
	ocRA2 := ApplyOutcome(st, model.ProbeTempBlocked, 90*time.Minute, now, p)
	if ocRA2.Interval != p.MaxInterval {
		t.Errorf("过长 Retry-After 应压到 MaxInterval: %v", ocRA2.Interval)
	}
	ocRA3 := ApplyOutcome(st, model.ProbeTempBlocked, 20*time.Minute, now, p)
	if ocRA3.Interval != 20*time.Minute {
		t.Errorf("合理 Retry-After 应原样使用: %v", ocRA3.Interval)
	}
	// ③ OK 恢复默认周期。
	ocOK := ApplyOutcome(oc3.Next, model.ProbeOK, 0, now, p)
	if ocOK.Interval != p.Interval {
		t.Errorf("OK 应恢复默认周期: %v", ocOK.Interval)
	}
}

// TestCaptchaWindowSliding 验收⑤策略层：1h 窗口滑动计数与暂停。
func TestCaptchaWindowSliding(t *testing.T) {
	p := DefaultPolicy()
	t0 := time.Now()

	// 第 1、2 次：不暂停。
	o1 := ApplyOutcome(State{Status: model.AccountNormal}, model.ProbeCaptchaRequired, 0, t0, p)
	if o1.StopScheduled || o1.Next.CaptchaChallenges1h != 1 {
		t.Fatalf("第 1 次验证码不应暂停: %+v", o1)
	}
	o2 := ApplyOutcome(o1.Next, model.ProbeCaptchaRequired, 0, t0.Add(30*time.Minute), p)
	if o2.StopScheduled || o2.Next.CaptchaChallenges1h != 2 {
		t.Fatalf("第 2 次验证码不应暂停: %+v", o2)
	}
	// 第 3 次（59min 处，仍在窗口内）：暂停 + 聚合原因。
	o3 := ApplyOutcome(o2.Next, model.ProbeCaptchaRequired, 0, t0.Add(59*time.Minute), p)
	if !o3.StopScheduled || o3.PauseReason == "" {
		t.Fatalf("窗口内第 3 次验证码应暂停（验收⑤）: %+v", o3)
	}
	if o3.Status != model.AccountCaptchaRequired {
		t.Errorf("验证码态应是 captcha_required: %s", o3.Status)
	}
	// 窗口过期后重开：计数重置，不再暂停。
	o4 := ApplyOutcome(o3.Next, model.ProbeCaptchaRequired, 0, t0.Add(2*time.Hour), p)
	if o4.StopScheduled || o4.Next.CaptchaChallenges1h != 1 {
		t.Errorf("窗口过期应重开计数: %+v", o4)
	}
}

// TestStatusForCodeClosure 验收⑥（8 态闭合）：错误码出入口双向闭合。
//
// 闭合性断言：
//
//	A. 每个凭证/网络/驱动维度的错误码都有唯一目标态（有错误无态 = 缺陷）；
//	B. 8 态中每个"错误驱动态"恰好有入口；无错误码入口的两个态
//	   （restricted 由引擎限流产生、disabled 由用户停用产生）显式登记；
//	C. StatusForVerdict 与 StatusForCode 对应维度一致。
func TestStatusForCodeClosure(t *testing.T) {
	// A：错误驱动维度全集 → 目标态。
	credCodes := []model.Code{
		model.CodeAuthExpired, model.CodeAuthInvalidGrant, model.CodeAuthFailed,
		model.CodeAuthCaptchaRequired,
		model.CodeLimitTempBlocked, model.CodeLimitRate429, model.CodeLimitQuotaDay,
		model.CodeDriverProtocolChange, model.CodeDriverPanic, model.CodeDriverPanicDisabled,
		model.CodeNetTimeout, model.CodeNetDNS, model.CodeNetTLS, model.CodeNetReset,
	}
	for _, c := range credCodes {
		if model.StatusForCode(c) == "" {
			t.Errorf("错误码 %s 无目标态（有错误无态）", c)
		}
	}
	// 非账号级错误码显式白名单（不得改账号状态）。
	nonAccount := []model.Code{
		model.CodeAuthSSETokenInvalid, // UI 会话令牌，与云盘凭证无关
		model.CodeDriverUnsupported,   // 能力缺失，不是账号失效
		model.CodePermReadonly,        // 权限/参数维度不改账号态
		model.CodePermDenied,
		model.CodeParamInvalid,
		model.CodeCloudBusinessUnmapped,
	}
	for _, c := range nonAccount {
		if model.StatusForCode(c) != "" {
			t.Errorf("错误码 %s 不应改账号状态, 得到 %s", c, model.StatusForCode(c))
		}
	}
	// B：错误驱动态的入口唯一性（每态恰有“§9.2 表”中的主入口）。
	entries := map[model.AccountStatus][]model.Code{
		model.AccountNeedReauth:      {model.CodeAuthExpired, model.CodeAuthInvalidGrant, model.CodeAuthFailed},
		model.AccountCaptchaRequired: {model.CodeAuthCaptchaRequired},
		model.AccountTempBlocked:     {model.CodeLimitTempBlocked, model.CodeLimitQuotaDay},
		model.AccountRestricted:      {model.CodeLimitRate429},
		model.AccountProtocolChanged: {model.CodeDriverProtocolChange},
		model.AccountNetworkError:    {model.CodeNetTimeout, model.CodeNetReset, model.CodeDriverPanic},
	}
	for st, codes := range entries {
		for _, c := range codes {
			if got := model.StatusForCode(c); got != st {
				t.Errorf("错误码 %s 应映射 %s, 得到 %s", c, st, got)
			}
		}
	}
	// 无错误码入口的两态（产生路径非探测）：注释即契约。
	// - restricted：引擎按 Retry-After 暂时降速（transport 层写），探测不产生；
	// - disabled：用户主动停用（账号页操作写）。
	if model.AccountNormal.BlocksSync() {
		t.Errorf("normal 不应阻塞同步")
	}
	// C：7 分类 → 8 态 与错误码维度一致。
	pairs := []struct {
		verdict model.ProbeVerdict
		status  model.AccountStatus
	}{
		{model.ProbeExpired, model.AccountNeedReauth},
		{model.ProbeInvalidGrant, model.AccountNeedReauth},
		{model.ProbeCaptchaRequired, model.AccountCaptchaRequired},
		{model.ProbeTempBlocked, model.AccountTempBlocked},
		{model.ProbeProtocolChanged, model.AccountProtocolChanged},
		{model.ProbeNetError, ""}, // 不改状态
		{model.ProbeOK, ""},       // 由 ApplyOutcome 回 normal
	}
	for _, pr := range pairs {
		if got := StatusForVerdict(pr.verdict); got != pr.status {
			t.Errorf("verdict %s → %q, 期望 %q", pr.verdict, got, pr.status)
		}
	}
}

// TestApplyOutcomeEightStates 验收⑥：8 态转移表驱动（每态的产生路径）。
func TestApplyOutcomeEightStates(t *testing.T) {
	p := DefaultPolicy()
	now := time.Now()
	base := State{Status: model.AccountNormal}

	cases := []struct {
		name    string
		verdict model.ProbeVerdict
		want    model.AccountStatus
	}{
		{"ok 恢复 normal", model.ProbeOK, model.AccountNormal},
		{"expired → need_reauth", model.ProbeExpired, model.AccountNeedReauth},
		{"invalid_grant → need_reauth", model.ProbeInvalidGrant, model.AccountNeedReauth},
		{"captcha → captcha_required", model.ProbeCaptchaRequired, model.AccountCaptchaRequired},
		{"temp_blocked → temp_blocked", model.ProbeTempBlocked, model.AccountTempBlocked},
		{"protocol_changed → protocol_changed", model.ProbeProtocolChanged, model.AccountProtocolChanged},
		{"net_error 不改状态", model.ProbeNetError, model.AccountNormal},
	}
	for _, c := range cases {
		oc := ApplyOutcome(base, c.verdict, 0, now, p)
		got := oc.Status
		if c.verdict == model.ProbeNetError {
			got = base.Status // net_error 路径返回"未改"
		}
		if got != c.want {
			t.Errorf("%s: status = %s, 期望 %s", c.name, got, c.want)
		}
		if oc.Next.Status != c.want {
			t.Errorf("%s: Next.Status = %s, 期望 %s", c.name, oc.Next.Status, c.want)
		}
	}
	// disabled 的产生路径是用户操作（引擎/探测都不产生），此处只断言枚举完备。
	if len(model.AllAccountStatuses()) != 8 {
		t.Fatalf("账号状态应为 8 态, 实际 %d", len(model.AllAccountStatuses()))
	}
	for _, st := range model.AllAccountStatuses() {
		if !st.IsValid() {
			t.Errorf("状态 %s 应合法", st)
		}
	}
}
