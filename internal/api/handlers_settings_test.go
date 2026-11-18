// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_settings_test.go —— /settings 切换面（T-19 验收：httptest 全决策路径）。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// fakeSettingsBackend 是 SettingsBackend 的内存实现（决策驱动）。
type fakeSettingsBackend struct {
	mode     string
	reprobes int
}

func (f *fakeSettingsBackend) Items(_ context.Context) ([]SettingItem, error) {
	return []SettingItem{
		{Key: SettingKeyPlaceholderMode, Value: f.mode, Type: "enum",
			Enum: []string{"auto", "cfapi", "l1", "winfsp_junction"}, Scope: "global"},
		{Key: SettingKeyPlaceholderEff, Value: "l1", Type: "string", Scope: "global"},
		{Key: SettingKeyPlaceholderProbe, Value: map[string]any{"available": false}, Type: "json", Scope: "global"},
	}, nil
}

func (f *fakeSettingsBackend) Patch(_ context.Context, patch map[string]any) (
	map[string]any, []string, error) {
	applied := map[string]any{}
	for k, v := range patch {
		switch k {
		case SettingKeyPlaceholderMode:
			m, _ := v.(string)
			if m != "auto" && m != "cfapi" && m != "l1" && m != "winfsp_junction" {
				return nil, nil, model.E(model.CodeParamInvalid, "占位模式 %q 非法", m)
			}
			f.mode = m
			applied[k] = m
		case SettingKeyPlaceholderRetry:
			b, _ := v.(bool)
			if !b {
				return nil, nil, model.E(model.CodeParamInvalid, "reprobe 必须为 true")
			}
			f.reprobes++
			applied[k] = map[string]any{"available": true}
		}
	}
	return applied, []string{}, nil
}

func settingsRequest(t *testing.T, s *Server, method, body string) map[string]any {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, "/api/v1/settings", nil)
	} else {
		req = httptest.NewRequest(method, "/api/v1/settings", bytes.NewBufferString(body))
	}
	req.Header.Set("X-CSD-Request", "1") // CSRF 中间件要求
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var env struct {
		Code any             `json:"code"` // 成功为数值 0，错误为字符串码
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应非 JSON envelope: %s", rec.Body.String())
	}
	return map[string]any{"code": env.Code, "data": env.Data, "status": rec.Code}
}

// TestSettingsGETReturnsItems GET /settings 全量设置。
func TestSettingsGETReturnsItems(t *testing.T) {
	s := New(Options{Settings: &fakeSettingsBackend{mode: "auto"}})
	res := settingsRequest(t, s, http.MethodGet, "")
	if res["code"] != float64(0) {
		t.Fatalf("GET settings 失败: %v", res)
	}
	var data struct {
		Items []SettingItem `json:"items"`
	}
	if err := json.Unmarshal(res["data"].(json.RawMessage), &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Items) != 3 {
		t.Fatalf("设置项数量错误: %d", len(data.Items))
	}
	if data.Items[0].Key != SettingKeyPlaceholderMode || data.Items[0].Value != "auto" {
		t.Fatalf("mode 项错误: %+v", data.Items[0])
	}
}

// TestSettingsPatchMode 切换即时生效（回显 applied + restartRequired 空）。
func TestSettingsPatchMode(t *testing.T) {
	fb := &fakeSettingsBackend{mode: "auto"}
	s := New(Options{Settings: fb})
	res := settingsRequest(t, s, http.MethodPatch, `{"placeholder.mode":"l1"}`)
	if res["code"] != float64(0) {
		t.Fatalf("PATCH 失败: %v", res)
	}
	if fb.mode != "l1" {
		t.Fatalf("模式未切换: %s", fb.mode)
	}
	var data struct {
		Applied         map[string]any `json:"applied"`
		RestartRequired []string       `json:"restartRequired"`
	}
	_ = json.Unmarshal(res["data"].(json.RawMessage), &data)
	if data.Applied[SettingKeyPlaceholderMode] != "l1" {
		t.Fatalf("applied 回显错误: %v", data.Applied)
	}
	if len(data.RestartRequired) != 0 {
		t.Fatalf("占位切换不应要求重启: %v", data.RestartRequired)
	}
}

// TestSettingsPatchInvalidMode 非法值 → 400。
func TestSettingsPatchInvalidMode(t *testing.T) {
	s := New(Options{Settings: &fakeSettingsBackend{}})
	res := settingsRequest(t, s, http.MethodPatch, `{"placeholder.mode":"bogus"}`)
	if res["code"] != "PARAM_INVALID" {
		t.Fatalf("非法模式应 PARAM_INVALID: %v", res)
	}
}

// TestSettingsPatchReprobe 重探按钮：PATCH placeholder.probe.reprobe=true。
func TestSettingsPatchReprobe(t *testing.T) {
	fb := &fakeSettingsBackend{}
	s := New(Options{Settings: fb})
	res := settingsRequest(t, s, http.MethodPatch, `{"placeholder.probe.reprobe":true}`)
	if res["code"] != float64(0) || fb.reprobes != 1 {
		t.Fatalf("重探未触发: code=%v reprobes=%d", res["code"], fb.reprobes)
	}
	// 非 true 值拒绝。
	res = settingsRequest(t, s, http.MethodPatch, `{"placeholder.probe.reprobe":false}`)
	if res["code"] != "PARAM_INVALID" {
		t.Fatalf("reprobe=false 应拒绝: %v", res)
	}
}

// TestSettingsNotAssembled 未装配后端 → SYS_INTERNAL（不让 handler 空指针）。
func TestSettingsNotAssembled(t *testing.T) {
	s := New(Options{})
	res := settingsRequest(t, s, http.MethodGet, "")
	if res["code"] != "SYS_INTERNAL" {
		t.Fatalf("未装配应 SYS_INTERNAL: %v", res)
	}
}
