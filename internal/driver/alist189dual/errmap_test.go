// SPDX-License-Identifier: AGPL-3.0-or-later
// errmap_test.go —— 天翼业务码映射表驱动测试（T-37 M7）。
package alist189dual

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestMapBizTable 表驱动：SDD §5.3.4（7）映射表的每一条都命中。
func TestMapBizTable(t *testing.T) {
	cases := []struct {
		name    string
		bizCode string
		status  int
		want    model.Code
	}{
		{"会话失效", "sessionKey expired", http.StatusUnauthorized, model.CodeAuthExpired},
		{"会话失效(英文)", "session expired", http.StatusUnauthorized, model.CodeAuthExpired},
		{"凭证作废(改密)", "password changed", 0, model.CodeAuthInvalidGrant},
		{"凭证作废(异地)", "login elsewhere", 0, model.CodeAuthInvalidGrant},
		{"验证码", "need_captcha", 0, model.CodeAuthCaptchaRequired},
		{"滑块", "risk_verify", 0, model.CodeAuthCaptchaRequired},
		{"频率限制", "risk_control", 0, model.CodeLimitTempBlocked},
		{"操作频繁", "too_frequent", 0, model.CodeLimitTempBlocked},
		{"签名失败", "sign_invalid", 0, model.CodeAuthExpired},
		{"家庭云403", "no permission", http.StatusForbidden, model.CodePermReadonly},
		{"家庭组解散", "family not exist", http.StatusNotFound, model.CodeCloudNotFound},
		{"配额不足", "quota exceeded", 0, model.CodeParamQuotaExceeded},
		{"401无业务码", "", http.StatusUnauthorized, model.CodeAuthExpired},
		{"403无业务码", "", http.StatusForbidden, model.CodePermReadonly},
		{"404无业务码", "", http.StatusNotFound, model.CodeCloudNotFound},
		{"429无业务码", "", http.StatusTooManyRequests, model.CodeLimitTempBlocked},
		{"未识别业务码", "biz_99999_x", 500, model.CodeCloudBusinessUnmapped},
	}
	for _, c := range cases {
		got := MapBiz(c.bizCode, c.status)
		if got != c.want {
			t.Errorf("%s: MapBiz(%q,%d) = %s, 期望 %s", c.name, c.bizCode, c.status, got, c.want)
		}
	}
	// 兜底：未映射业务码禁止裸 CLOUD_UNKNOWN（§5.3.4（7）裁定）。
	if got := MapBiz("weird_new_code", 500); got == model.CodeCloudNotFound {
		t.Fatalf("未识别码不应落到 CLOUD_NOT_FOUND")
	}
}

// TestMapVerdict 统一错误码 → 探测 7 分类（与 T-39 classify 一致）。
func TestMapVerdict(t *testing.T) {
	cases := []struct {
		code model.Code
		want model.ProbeVerdict
	}{
		{model.CodeAuthExpired, model.ProbeExpired},
		{model.CodeAuthInvalidGrant, model.ProbeInvalidGrant},
		{model.CodeAuthCaptchaRequired, model.ProbeCaptchaRequired},
		{model.CodeLimitTempBlocked, model.ProbeTempBlocked},
		{model.CodeDriverProtocolChange, model.ProbeProtocolChanged},
		{model.CodeNetTimeout, model.ProbeNetError},
		{model.CodeNetDNS, model.ProbeNetError},
		{model.CodeCloudBusinessUnmapped, model.ProbeNetError}, // 未映射保守归 net_error
	}
	for _, c := range cases {
		if got := MapVerdict(c.code); got != c.want {
			t.Errorf("MapVerdict(%s) = %s, 期望 %s", c.code, got, c.want)
		}
	}
}

// TestIsParseFailure 解析失败判定（降级状态机的计数输入）：
// JSON 语法/类型错误与 DRIVER_PROTOCOL_CHANGED 计入；网络/业务错误不计入。
func TestIsParseFailure(t *testing.T) {
	syntax := jsonSyntaxErr()
	if !IsParseFailure(syntax) {
		t.Fatalf("JSON 语法错误应计入解析失败")
	}
	if !IsParseFailure(model.E(model.CodeDriverProtocolChange, "响应结构突变")) {
		t.Fatalf("DRIVER_PROTOCOL_CHANGED 应计入解析失败")
	}
	if IsParseFailure(model.E(model.CodeLimitTempBlocked, "风控")) {
		t.Fatalf("业务错误不应计入解析失败")
	}
	if IsParseFailure(model.E(model.CodeNetTimeout, "超时")) {
		t.Fatalf("网络错误不应计入解析失败")
	}
	if IsParseFailure(nil) {
		t.Fatalf("nil 不是解析失败")
	}
	// JSON 类型错误（字段类型变化 = 响应结构突变的常见形态）。
	var v struct {
		A int `json:"a"`
	}
	typeErr := json.Unmarshal([]byte(`{"a":"not-int"}`), &v)
	if typeErr == nil || !IsParseFailure(typeErr) {
		t.Fatalf("JSON 类型错误应计入解析失败")
	}
}

// TestExtractBizCode 响应体业务码宽松提取。
func TestExtractBizCode(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{`{"result":"10001","msg":"x"}`, "10001"},
		{`{"result":0}`, ""}, // 0 = 成功，不是业务码
		{`{"code":"risk_control"}`, "risk_control"},
		{`{"errorCode":"E123"}`, "E123"},
		{`{"msg":"操作过于频繁"}`, "操作过于频繁"},
		{`not-json`, ""},
	}
	for _, c := range cases {
		if got := ExtractBizCode([]byte(c.body)); got != c.want {
			t.Errorf("ExtractBizCode(%s) = %q, 期望 %q", c.body, got, c.want)
		}
	}
}

// TestDetectRiskFeatures 风控特征识别（探测预算的 lastRisk 输入）。
func TestDetectRiskFeatures(t *testing.T) {
	captcha, blocked := DetectRiskFeatures([]byte(`{"needCaptcha":true}`))
	if !captcha || blocked {
		t.Fatalf("needCaptcha 应命中验证码特征")
	}
	captcha, blocked = DetectRiskFeatures([]byte(`{"msg":"risk_control, wait 300s"}`))
	if captcha || !blocked {
		t.Fatalf("risk_control 应命中封禁特征")
	}
	captcha, blocked = DetectRiskFeatures([]byte(`{"ok":true}`))
	if captcha || blocked {
		t.Fatalf("正常响应不应命中风控特征")
	}
}
