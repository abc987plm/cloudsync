// SPDX-License-Identifier: AGPL-3.0-or-later
// 探测端点冒烟测试（T-39 验收⑥ 端到端面）：GET/POST /accounts/{id}/probe。
package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestProbeEndpoints 覆盖：GET 状态视图（新记账列回显）→ POST 手动探测（mock OK →
// normal + LastProbeOKAt 回填）→ GET 未知账号 404 → POST 未知账号 404。
func TestProbeEndpoints(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	// ① GET /accounts/{id}/probe：初始状态视图。
	rec := a.do(http.MethodGet, "/api/v1/accounts/"+a.accID+"/probe", nil)
	data := a.mustStatus(rec, http.StatusOK)
	var view struct {
		AccountID           string `json:"accountId"`
		CredKind            string `json:"credKind"`
		Status              string `json:"status"`
		LastProbeAt         int64  `json:"lastProbeAt"`
		LastProbeOKAt       int64  `json:"lastProbeOkAt"`
		ProbeFailStreak     int    `json:"probeFailStreak"`
		CaptchaChallenges1h int    `json:"captchaChallenges1h"`
		Paused              bool   `json:"paused"`
	}
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatalf("探测状态响应解析失败: %v\n%s", err, data)
	}
	if view.AccountID != a.accID || view.Status != string(model.AccountNormal) {
		t.Fatalf("初始视图 = %+v", view)
	}
	if view.CredKind != string(model.CredRefreshToken) {
		t.Fatalf("mock 账号默认凭证类型 = %s, 期望 refresh_token", view.CredKind)
	}
	if view.Paused {
		t.Fatalf("初始不应处于暂停态")
	}

	// ② POST /accounts/{id}/probe：手动触发 → mock 驱动 OK →
	//    LastProbeOKAt 落库 + 结果回显。
	rec = a.do(http.MethodPost, "/api/v1/accounts/"+a.accID+"/probe", nil)
	data = a.mustStatus(rec, http.StatusOK)
	var trig struct {
		Status        string `json:"status"`
		LastProbeOKAt int64  `json:"lastProbeOkAt"`
		Result        *struct {
			Verdict    string `json:"verdict"`
			HTTPStatus int    `json:"httpStatus"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &trig); err != nil {
		t.Fatalf("触发响应解析失败: %v\n%s", err, data)
	}
	if trig.Status != string(model.AccountNormal) {
		t.Fatalf("探测后状态 = %s, 期望 normal", trig.Status)
	}
	if trig.LastProbeOKAt == 0 {
		t.Fatalf("探测 OK 后 LastProbeOKAt 应回填")
	}
	if trig.Result == nil || trig.Result.Verdict != string(model.ProbeOK) {
		t.Fatalf("触发响应应携带 verdict=ok 的单次结论: %+v", trig.Result)
	}

	// ③ GET 未知账号 → 404（不出 500）。
	if rec = a.do(http.MethodGet, "/api/v1/accounts/no-such/probe", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号 GET probe = %d, 期望 404", rec.Code)
	}

	// ④ POST 未知账号 → 404。
	if rec = a.do(http.MethodPost, "/api/v1/accounts/no-such/probe", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号 POST probe = %d, 期望 404", rec.Code)
	}
}
