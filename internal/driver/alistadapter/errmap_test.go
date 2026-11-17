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
