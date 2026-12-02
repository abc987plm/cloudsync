// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_errorcode_contract_qa_test.go —— QA 独立取证：Q3 裁决的 424/400 必须真的从 HTTP 出口冒出来。
//
// 为什么需要这个用例：只 grep codeTable 或只看 errors_test.go 表驱动会漏掉
// "handler 层二次覆写状态码"这种第二状态源（上一轮的病根）。这里构造真实的
// model.E + api.WriteError + httptest.ResponseRecorder，解码真实 JSON envelope，
// 断言 HTTP 状态码与 envelope.code 同时正确，且 code 是字符串（不是成功态的整数 0）。
package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/model"
)

// qaEnvelope 用真实 json tag 解码响应体，不用反射：
// 反射看不到 tag 名变化，tag 一旦被改坏，契约前端就会读不到 code。
type qaEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	TraceID string `json:"traceId"`
}

// TestQA_WriteErrorHTTPStatus424And400 断言错误码从 model.E 经 WriteError 贯通到 HTTP 出口。
func TestQA_WriteErrorHTTPStatus424And400(t *testing.T) {
	cases := []struct {
		name       string
		code       model.Code
		wantStatus int
	}{
		{"SYS_WINFSP_MISSING 必须是 424 Failed Dependency", model.CodeSysWinFspMissing, http.StatusFailedDependency},
		{"SYS_MAX_MOUNTS 必须是 400 Bad Request", model.CodeSysMaxMounts, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange：真实 AppError + 真实响应记录器。
			err := model.E(tc.code)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/mounts", nil)

			// Act：走生产 HTTP 出口，不在 handler 里手写任何状态码。
			api.WriteError(rec, req, err)

			// Assert 1：HTTP 状态码取自 codeTable，不能被覆写成 500/409。
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s HTTP 状态 = %d，期望 %d；响应体=%s",
					tc.code, rec.Code, tc.wantStatus, rec.Body.String())
			}
			// Assert 2：解码真实 JSON，确认 envelope.code 是契约码字符串。
			var env qaEnvelope
			if dErr := json.Unmarshal(rec.Body.Bytes(), &env); dErr != nil {
				t.Fatalf("响应体不是合法 JSON envelope: %v; body=%s", dErr, rec.Body.String())
			}
			if env.Code != string(tc.code) {
				t.Fatalf("envelope.code = %q，期望 %q", env.Code, tc.code)
			}
			if env.Message == "" {
				t.Fatal("envelope.message 不应为空")
			}
			if rec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
				t.Fatalf("Content-Type = %q，期望 JSON", rec.Header().Get("Content-Type"))
			}
		})
	}
}

// TestQA_WriteErrorDoesNotLeakOld500Or409 是 V1 的第二道护栏：
// 老口径 500/409 不能从这两个码上冒出来，即使 errors_test.go 的族允许集合里
// 500/409 仍然存在（它们被 CodeSysInternal / CodeSysInvalidState 合法占用）。
func TestQA_WriteErrorDoesNotLeakOld500Or409(t *testing.T) {
	for _, code := range []model.Code{model.CodeSysWinFspMissing, model.CodeSysMaxMounts} {
		err := model.E(code)
		got, _, _ := err.Semantics()
		if code == model.CodeSysWinFspMissing && got == http.StatusInternalServerError {
			t.Fatalf("%s 仍映射旧 500", code)
		}
		if code == model.CodeSysMaxMounts && got == http.StatusConflict {
			t.Fatalf("%s 仍映射旧 409", code)
		}
		if got != http.StatusFailedDependency && got != http.StatusBadRequest {
			t.Fatalf("%s 状态 = %d，不属于 424/400 新契约", code, got)
		}
	}
}
