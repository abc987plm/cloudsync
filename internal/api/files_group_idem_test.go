// files_group_idem_test.go：批量写端点的幂等保护验收（T05）。
//
// 断言方式以**驱动调用次数**为主（`CallCount`），比断言响应体更有说服力：
// 响应能伪造，驱动副作用不能。
package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// TestIdemReplayDoesNotReexecute 覆盖 T03 验收点⑤：同 key 重放同一请求 → 200
// 且驱动不再被调用。
func TestIdemReplayDoesNotReexecute(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "a.txt", Content: []byte("a")},
		{Path: "b.txt", Content: []byte("b")},
	}, nil))
	body := map[string]any{
		"paths": []string{h.vpath("a.txt"), h.vpath("b.txt")},
		"mode":  "trash",
	}
	rec := h.do(http.MethodPost, "/api/v1/files/delete", body, "idem-del-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("首次状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	first := rec.Body.String()
	if n := h.driver(t).CallCount("Delete"); n != 2 {
		t.Fatalf("首次应调用 Delete 2 次，实际 %d", n)
	}

	rec = h.do(http.MethodPost, "/api/v1/files/delete", body, "idem-del-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("重放状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	if n := h.driver(t).CallCount("Delete"); n != 2 {
		t.Fatalf("重放不该再执行（Delete 仍应为 2 次），实际 %d", n)
	}
	// 回放内容应与首次一致（traceId 除外）。
	var want, got model.BatchResult
	if err := json.Unmarshal(mustData(t, first), &want); err != nil {
		t.Fatalf("首次结果解析失败: %v", err)
	}
	if err := json.Unmarshal(mustData(t, rec.Body.String()), &got); err != nil {
		t.Fatalf("重放结果解析失败: %v", err)
	}
	if len(got.Succeeded) != len(want.Succeeded) || len(got.Succeeded) != 2 {
		t.Fatalf("重放结果与首次不一致: want=%v got=%v", want.Succeeded, got.Succeeded)
	}
}

// TestIdemSameKeyDifferentPayload 覆盖 T03 验收点⑥：同 key 不同 paths → 409。
func TestIdemSameKeyDifferentPayload(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "a.txt", Content: []byte("a")},
		{Path: "b.txt", Content: []byte("b")},
	}, nil))
	rec := h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": []string{h.vpath("a.txt")}, "mode": "trash",
	}, "idem-del-2")
	if rec.Code != http.StatusOK {
		t.Fatalf("首次状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": []string{h.vpath("b.txt")}, "mode": "trash",
	}, "idem-del-2")
	if rec.Code != http.StatusConflict {
		t.Fatalf("同 key 不同 payload 状态码 = %d，期望 409：%s", rec.Code, rec.Body.String())
	}
	if code, _ := h.env(rec); code != string(model.CodeSysIdempotencyConflict) {
		t.Fatalf("错误码 = %v，期望 SYS_IDEMPOTENCY_CONFLICT", code)
	}
}

// TestIdemMissingKeyStillExecutes 覆盖 T03 验收点⑦：缺 Idempotency-Key 照常执行，
// 但日志出现 `files.idempotency.missing`（既有裁决：不拒绝，只可观测）。
func TestIdemMissingKeyStillExecutes(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "a.txt", Content: []byte("a")},
	}, nil))
	rec := h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": []string{h.vpath("a.txt")}, "mode": "trash",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("缺头状态码 = %d，期望 200（不拒绝）：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(h.logs.String(), "files.idempotency.missing") {
		t.Fatalf("缺头必须记 files.idempotency.missing 警告日志:\n%s", h.logs.String())
	}
}

// TestIdemConfirmFlowWithSameKey 是幂等与确认流的交叉点（最容易踩的坑）：
// 「首调 403 → 带 confirmToken 重放」**用同一个 Idempotency-Key** 必须成功。
//
// 若指纹里包含 confirmToken，这里会得到 409 —— 加了幂等反而让确认流 100% 失败。
func TestIdemConfirmFlowWithSameKey(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor(manyFiles("many", 60), nil))
	body := map[string]any{"paths": []string{h.vpath("many")}, "mode": "trash"}

	rec := h.do(http.MethodPost, "/api/v1/files/delete", body, "idem-del-3")
	ch := h.mustChallenge(rec)

	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": body["paths"], "mode": "trash", "confirmToken": ch.ConfirmToken,
	}, "idem-del-3")
	if rec.Code != http.StatusOK {
		t.Fatalf("带 token 重放状态码 = %d，期望 200（指纹必须排除 confirmToken）：%s",
			rec.Code, rec.Body.String())
	}
	if n := h.driver(t).CallCount("Delete"); n != 1 {
		t.Fatalf("目录删除应对驱动调用 1 次（子树由其内部处理），实际 %d", n)
	}
}

// TestIdemMoveReplayOnce 覆盖 T04 验收点⑦：同 key 重放 move → 驱动 Move 只被调用一次。
func TestIdemMoveReplayOnce(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "src/a.txt", Content: []byte("a")},
		{Path: "dst/"},
	}, nil))
	body := map[string]any{
		"srcs": []string{h.vpath("src/a.txt")},
		"dst":  h.vpath("dst"),
	}
	rec := h.do(http.MethodPost, "/api/v1/files/move", body, "idem-mv-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("首次 move 状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	rec = h.do(http.MethodPost, "/api/v1/files/move", body, "idem-mv-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("重放 move 状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	if n := h.driver(t).CallCount("Move"); n != 1 {
		t.Fatalf("重放不该再搬运（Move 应为 1 次），实际 %d", n)
	}
}

// TestIdemEndpointPrefixIsolation 同一 key 用在**不同端点**上不该互相串味。
func TestIdemEndpointPrefixIsolation(t *testing.T) {
	h := newGroupHarness(t, seededDescriptor([]mock.SeedFile{
		{Path: "src/a.txt", Content: []byte("a")},
		{Path: "dst/"},
		{Path: "x.txt", Content: []byte("x")},
	}, nil))
	rec := h.do(http.MethodPost, "/api/v1/files/move", map[string]any{
		"srcs": []string{h.vpath("src/a.txt")}, "dst": h.vpath("dst"),
	}, "shared-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("move 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	rec = h.do(http.MethodPost, "/api/v1/files/delete", map[string]any{
		"paths": []string{h.vpath("x.txt")}, "mode": "trash",
	}, "shared-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("不同端点复用同一 key 不该冲突，状态码 = %d：%s", rec.Code, rec.Body.String())
	}
}

// mustData 从响应体里取 data 原文（失败即 Fatal）。
func mustData(t *testing.T, body string) json.RawMessage {
	t.Helper()
	env := decodeEnvelope(t, body)
	if env.Data == nil {
		t.Fatalf("响应缺少 data: %s", body)
	}
	return env.Data
}
