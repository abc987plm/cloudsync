// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_cache_verify_test.go —— FR-47 校验作业三条端点的 HTTP 级验收。
//
// 与 handlers_m3_test.go 分开的原因：那批是 M3 的 14 条（TestM3AllRoutesRegistered
// 里把 14 写成了硬断言），这三条属 M5；混进去会让"14 条是否齐"这条防漏注册的
// 语义糊掉。
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestCacheVerifyStartAccepted 契约 74：POST /cache/verify → 202 + {jobId}。
//
// 两个要点：
//   - 202 不是 200：异步作业受理的语义，客户端据此去轮询；
//   - **不带 body 也必须 202**（契约 requestBody 非 required），且缺省 mode=quick。
func TestCacheVerifyStartAccepted(t *testing.T) {
	h := newM3Harness(t)

	status, env := h.do(http.MethodPost, "/api/v1/cache/verify", nil)
	if status != http.StatusAccepted {
		t.Fatalf("无 body 时状态码 = %d，期望 202（requestBody 非 required）", status)
	}
	data, ok := env.Data.(map[string]any)
	if !ok {
		t.Fatalf("data 不是对象: %T", env.Data)
	}
	if id, _ := data["jobId"].(string); id == "" {
		t.Fatalf("data.jobId 缺失或为空: %v", data)
	}
	if h.cache.lastVerifyMode != verifyModeQuick {
		t.Fatalf("缺省 mode = %q，期望 quick", h.cache.lastVerifyMode)
	}

	status, env = h.do(http.MethodPost, "/api/v1/cache/verify", map[string]any{"mode": "full"})
	if status != http.StatusAccepted {
		t.Fatalf("mode=full 状态码 = %d，期望 202", status)
	}
	if h.cache.lastVerifyMode != verifyModeFull {
		t.Fatalf("透传 mode = %q，期望 full", h.cache.lastVerifyMode)
	}
	if len(data) != 1 {
		t.Fatalf("202 的 data 应只有 jobId（契约），实际 %v", data)
	}
}

// TestCacheVerifyStartRejectsBadMode 枚举外的 mode 必须在 handler 就拒绝（400），
// 不允许"发 Full 却静默跑 quick"。
func TestCacheVerifyStartRejectsBadMode(t *testing.T) {
	h := newM3Harness(t)
	for _, bad := range []string{"Full", "QUICK", "deep"} {
		h.assertErr(http.MethodPost, "/api/v1/cache/verify",
			map[string]any{"mode": bad}, http.StatusBadRequest, model.CodeParamInvalid)
	}
	if h.cache.lastVerifyMode != "" {
		t.Fatalf("非法 mode 不该到达后端，实际收到 %q", h.cache.lastVerifyMode)
	}
}

// TestCacheVerifyStartBusy 契约 74 的错误列：已有作业 → 409 SYS_BUSY。
func TestCacheVerifyStartBusy(t *testing.T) {
	h := newM3Harness(t)
	h.cache.verifyStartErr = model.E(model.CodeSysBusy, "已有校验作业在运行")
	h.assertErr(http.MethodPost, "/api/v1/cache/verify", nil,
		http.StatusConflict, model.CodeSysBusy)
}

// TestCacheVerifyProgressShape 契约 75：data 必须**恰好**是契约声明的四个字段。
//
// 多一个字段就是第二份契约（客户端会开始依赖它）；少一个字段前端画不出进度条。
func TestCacheVerifyProgressShape(t *testing.T) {
	h := newM3Harness(t)
	_, env := h.do(http.MethodGet, "/api/v1/cache/verify/vf-1", nil)
	raw, err := json.Marshal(env.Data)
	if err != nil {
		t.Fatalf("data 无法序列化: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("data 不是对象: %v", err)
	}
	want := []string{"phase", "checked", "inconsistent", "etaMs"}
	if len(data) != len(want) {
		t.Fatalf("data 字段数 = %d，期望 %d：%v", len(data), len(want), data)
	}
	for _, k := range want {
		if _, ok := data[k]; !ok {
			t.Fatalf("data 缺字段 %s: %v", k, data)
		}
	}
	if h.cache.lastJobID != "vf-1" {
		t.Fatalf("path param 未透传: %q", h.cache.lastJobID)
	}
}

// TestCacheVerifyUnknownJob404 契约 75 的错误列：未知 jobId → 404 CLOUD_NOT_FOUND。
func TestCacheVerifyUnknownJob404(t *testing.T) {
	h := newM3Harness(t)
	h.cache.verifyProgressErr = model.E(model.CodeCloudNotFound, "校验作业不存在")
	h.assertErr(http.MethodGet, "/api/v1/cache/verify/vf-nope", nil,
		http.StatusNotFound, model.CodeCloudNotFound)
}

// TestCacheVerifyCancel 契约 76：运行中 → 200/canceled；已结束 → 409 SYS_INVALID_STATE。
func TestCacheVerifyCancel(t *testing.T) {
	h := newM3Harness(t)
	_, env := h.do(http.MethodDelete, "/api/v1/cache/verify/vf-9", nil)
	data, ok := env.Data.(map[string]any)
	if !ok {
		t.Fatalf("data 不是对象: %T", env.Data)
	}
	if data["phase"] != "canceled" {
		t.Fatalf("phase = %v，期望 canceled", data["phase"])
	}
	for _, k := range []string{"jobId", "checked", "inconsistent"} {
		if _, ok := data[k]; !ok {
			t.Fatalf("data 缺字段 %s: %v", k, data)
		}
	}

	h.cache.verifyCancelErr = model.E(model.CodeSysInvalidState, "作业已结束")
	h.assertErr(http.MethodDelete, "/api/v1/cache/verify/vf-9", nil,
		http.StatusConflict, model.CodeSysInvalidState)

	h.cache.verifyCancelErr = model.E(model.CodeCloudNotFound, "校验作业不存在")
	h.assertErr(http.MethodDelete, "/api/v1/cache/verify/vf-nope", nil,
		http.StatusNotFound, model.CodeCloudNotFound)
}

// TestCacheVerifyRoutesRegistered 防漏注册：三条路由都要能走到后端
// （未装配后端时得到的是 500 SYS_NOT_BUILT 而不是 404）。
func TestCacheVerifyRoutesRegistered(t *testing.T) {
	s := New(Options{})
	cases := []struct{ method, target string }{
		{http.MethodPost, "/api/v1/cache/verify"},
		{http.MethodGet, "/api/v1/cache/verify/vf-1"},
		{http.MethodDelete, "/api/v1/cache/verify/vf-1"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		if tc.method != http.MethodGet {
			req.Header.Set("X-CSD-Request", "1")
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound {
			t.Fatalf("路由未注册: %s %s", tc.method, tc.target)
		}
		var env Envelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s 响应非 Envelope: %v", tc.target, err)
		}
		if env.Code != string(model.CodeSysNotBuilt) {
			t.Fatalf("%s code = %v，期望 SYS_NOT_BUILT", tc.target, env.Code)
		}
	}
}
