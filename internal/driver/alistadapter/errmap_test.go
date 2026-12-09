// SPDX-License-Identifier: AGPL-3.0-or-later
// errmap 三层映射的表驱动契约测试。
package alistadapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/transport"
	alisterrs "github.com/cloudsync/drive/third_party/alist/core/errs"
)

func TestMapErrorSentinels(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want model.Code
	}{
		{"对象未找到", alisterrs.ObjectNotFound, model.CodeCloudNotFound},
		{"包装后对象未找到", alisterrs.NewErr(alisterrs.ObjectNotFound, "列目录"), model.CodeCloudNotFound},
		{"存储未找到", alisterrs.StorageNotFound, model.CodeSysInternal},
		{"不支持", alisterrs.NotSupport, model.CodeDriverUnsupported},
		{"未实现", alisterrs.NotImplement, model.CodeDriverUnsupported},
		{"包装后不支持", alisterrs.NewErr(alisterrs.NotSupport, "Move"), model.CodeDriverUnsupported},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mapError("Test", c.err)
			ae, ok := model.AsAppError(got)
			if !ok || ae == nil {
				t.Fatalf("应映射为 AppError, 得到 %v", got)
			}
			if ae.Code != c.want {
				t.Errorf("code = %s, 期望 %s", ae.Code, c.want)
			}
		})
	}
}

func TestMapErrorBusinessStrings(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want model.Code
	}{
		{"会话失效", "InvalidSessionKey: SessionKey已失效", model.CodeAuthExpired},
		{"登录失败", "login failed: 密码错误", model.CodeAuthFailed},
		{"需要验证码", "需要输入验证码", model.CodeAuthCaptchaRequired},
		{"限流", "Too Many Requests", model.CodeLimitRate429},
		{"配额", "空间不足", model.CodeParamQuotaExceeded},
		{"冲突", "文件已存在", model.CodeCloudConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ae, ok := model.AsAppError(mapError("Test", errors.New(c.msg)))
			if !ok || ae.Code != c.want {
				t.Errorf("%s → %v, 期望 %s", c.msg, ae, c.want)
			}
		})
	}
}

func TestMapErrorFallbackUnmapped(t *testing.T) {
	// 未知业务串必须落到 unmapped（禁止静默降级）。
	ae, ok := model.AsAppError(mapError("List", errors.New("biz code 99999 未知异常")))
	if !ok || ae.Code != model.CodeCloudBusinessUnmapped {
		t.Errorf("未识别错误应映射 CLOUD_BUSINESS_UNMAPPED, 得到 %v", ae)
	}
	if !strings.Contains(ae.Error(), "biz code 99999") {
		t.Errorf("unmapped 错误应保留原文: %s", ae.Error())
	}
}

func TestMapErrorContextAndPassthrough(t *testing.T) {
	// ctx 取消 → NET_CANCELED。
	if ae, _ := model.AsAppError(mapError("Put", context.Canceled)); ae == nil || ae.Code != model.CodeNetCanceled {
		t.Errorf("取消应映射 NET_CANCELED, 得到 %v", ae)
	}
	// ctx 超时 → NET_TIMEOUT。
	if ae, _ := model.AsAppError(mapError("Put", context.DeadlineExceeded)); ae == nil || ae.Code != model.CodeNetTimeout {
		t.Errorf("超时应映射 NET_TIMEOUT, 得到 %v", ae)
	}
	// AppError 透传不二次包装。
	origin := model.E(model.CodeCloudConflict, "原始冲突")
	if got := mapError("Test", origin); got != origin {
		t.Errorf("AppError 应透传")
	}
	// nil 透传。
	if mapError("Test", nil) != nil {
		t.Errorf("nil 应透传")
	}
}

func TestIsUnsupported(t *testing.T) {
	if !isUnsupported(model.ErrUnsupported) {
		t.Errorf("ErrUnsupported 应判为 unsupported")
	}
	if !isUnsupported(model.E(model.CodeDriverUnsupported, "%s", "x")) {
		t.Errorf("DRIVER_UNSUPPORTED 应判为 unsupported")
	}
	if isUnsupported(model.E(model.CodeCloudNotFound, "%s", "x")) {
		t.Errorf("CLOUD_NOT_FOUND 不应判为 unsupported")
	}
	if isUnsupported(fmt.Errorf("plain error")) {
		t.Errorf("普通错误不应判为 unsupported")
	}
}

// TestMapErrorIPBound IP 绑定错误（P0 五轮）：归 AUTH_INVALID_GRANT（重授权可解），
// 不得归 AUTH_EXPIRED（会话没过期，重新扫码也没用，先要同网络）。
func TestMapErrorIPBound(t *testing.T) {
	err := mapError("List", errors.New(
		"天翼云盘会话与登录 IP 绑定（cookiesIp=202.105.12.222, curIp=202.105.12.218）："+
			"请关闭代理/VPN 后在同一网络下重新授权，或改为用户名密码登录"))
	if model.CodeOf(err) != model.CodeAuthInvalidGrant {
		t.Fatalf("IP 绑定应映射 AUTH_INVALID_GRANT: %v", model.CodeOf(err))
	}
	if !strings.Contains(err.Error(), "cookiesIp=202.105.12.222") ||
		!strings.Contains(err.Error(), "curIp=202.105.12.218") {
		t.Fatalf("IP 信息必须透出: %v", err)
	}
	// 原始英文形态也命中。
	err2 := mapError("List", errors.New("check ip error - curIp=1.1.1.1, cookiesIp=2.2.2.2"))
	if model.CodeOf(err2) != model.CodeAuthInvalidGrant {
		t.Fatalf("原始 check ip error 应映射 AUTH_INVALID_GRANT: %v", model.CodeOf(err2))
	}
}

// TestCredKeyAliasesQRCodeTokens 扫码 token 映射（P0 六轮）：驼峰 Credentials 键
// → 189pc Addition 的 snake_case 字段（session_key 等），一处定义两处消费。
func TestCredKeyAliasesQRCodeTokens(t *testing.T) {
	want := map[string]string{
		"cookie":        "cookie",
		"sessionKey":    "session_key",
		"sessionSecret": "session_secret",
		"accessToken":   "access_token",
		"refreshToken":  "refresh_token",
		"loginName":     "login_name",
	}
	got := map[string]string{}
	for _, a := range credKeyAliases {
		got[a.credKey] = a.additionKey
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("别名映射错误 %s: got=%q want=%q（全表=%v）", k, got[k], v, got)
		}
	}
}

// TestMapErrorIncompleteUploadIsRetryable 上传会话不完整（2026-12-10 线上 1448 条）：
//
// 原文（天翼 189pc，D://script 下 0 字节文件）：
//
//	Upload: code: IncompleteUpload ,msg: sessionKey=9a7e355d-…, uploaded part
//	number less than total slice part number, please continue uploaded! requestId=…
//
// 三条断言：
//  1. 归 CLOUD_UPLOAD_INCOMPLETE（专属码，不是兜底 UNMAPPED）；
//  2. Decide → PolicyBackoff（可续传/可重试，不是 PolicyFail 终态）；
//  3. 文案里那个 sessionKey 是**账号级**会话键，不能被认证段规则抢走成 AUTH_*。
func TestMapErrorIncompleteUploadIsRetryable(t *testing.T) {
	const text = `Upload: code: IncompleteUpload ,msg: sessionKey=9a7e355d-698b-495f-958d-261e8d98f3db, ` +
		`uploaded part number less than total slice part number, please continue uploaded! ` +
		`requestId=0f5a2b16-1b1b-4d3c-9a4e-1f0f0f0f0f0f`
	err := mapError("Upload", errors.New(text))
	if got := model.CodeOf(err); got != model.CodeCloudUploadIncomplete {
		t.Fatalf("code = %s，期望 %s（原文: %s）", got, model.CodeCloudUploadIncomplete, text)
	}
	if !strings.Contains(err.Error(), "uploaded part number less than total slice") {
		t.Fatalf("原文必须保留（诊断要能看出是分片没收全）: %v", err)
	}
	if d := transport.Decide(err, 1); d.Policy != transport.PolicyBackoff {
		t.Fatalf("裁决 = %s，期望 PolicyBackoff（可续传，不是终态）", d.Policy)
	}
	// 反方向：兜底码在 Decide 里是 PolicyFail —— 这正是本规则的修复目标。
	if d := transport.Decide(model.E(model.CodeCloudBusinessUnmapped, "x"), 1); d.Policy != transport.PolicyFail {
		t.Fatalf("兜底码应仍为 PolicyFail（用于证明本用例确实修到了点上），实际 %s", d.Policy)
	}

	// 只有 msg 片段（无 IncompleteUpload 码）也必须命中。
	if got := model.CodeOf(mapError("Upload", errors.New(
		"uploaded part number less than total slice part number, please continue uploaded!"))); got != model.CodeCloudUploadIncomplete {
		t.Fatalf("仅 msg 片段也应命中 %s，实际 %s", model.CodeCloudUploadIncomplete, got)
	}
}

// TestMapErrorCopyrightLimitedTerminal 版权限制：独立终态业务码（不是 PERM_DENIED，
// 也不会被顺带出现的网络症状词抢走）。
func TestMapErrorCopyrightLimitedTerminal(t *testing.T) {
	cases := []string{
		"Link: res_code: DownloadFileMD5ErrorCode ,res_msg: 由于版权限制，该文件暂时不支持下载",
		"由于版权限制，该文件暂时无法下载",
		"DownloadFileMD5ErrorCode=9421",
	}
	for _, msg := range cases {
		err := mapError("Link", errors.New(msg))
		if got := model.CodeOf(err); got != model.CodePermCopyrightLimited {
			t.Fatalf("code = %s，期望 %s（原文: %s）", got, model.CodePermCopyrightLimited, msg)
		}
		if d := transport.Decide(err, 1); d.Policy != transport.PolicyFail {
			t.Fatalf("版权限制必须终态失败，实际 %s（原文: %s）", d.Policy, msg)
		}
	}
	// 文案可读性：UI 直接展示的默认码本文案必须说清"版权限制不可下载"。
	if ae := model.E(model.CodePermCopyrightLimited); !strings.Contains(ae.Msg, "版权限制") {
		t.Fatalf("默认文案必须点明版权限制: %q", ae.Msg)
	}
}
