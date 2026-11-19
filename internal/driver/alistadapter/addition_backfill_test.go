// SPDX-License-Identifier: AGPL-3.0-or-later
// addition_backfill_test.go —— 装配级回归（P0 七轮）。
//
// 根 bug：adapter.Init 此前只调 SetStorage（Storage.Addition 是 JSON 字符串），
// 从不把 Addition 反序列化回驱动实例 → 驱动 Addition 永远零值 → 所有凭证
// （session_key/cookie/username…）都到不了驱动，表现为"用户名或密码为空"。
//
// 本文件锁定三点：
//  1. BuildStorage → SetStorage → Unmarshal 回填后，真实 189pc 实例的 Addition 已填充；
//  2. Adapter.Init 端到端（httptest 假 189pc）：扫码 token 注入成功、零密码请求、
//     getUserInfo 收到正确 SessionKey 与 HMAC Signature 头；
//  3. 修复前形态（不回填）在同样装配下是零值（反证测试，防"修了但没生效"回归）。
package alistadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	cloud189pc "github.com/cloudsync/drive/third_party/alist/drivers/189pc"
	base "github.com/cloudsync/drive/third_party/alist/drivers/base"
)

// qrTokenCfg 构造扫码 token 账号配置（驼峰 Credentials，与 PollAuth 产物一致）。
func qrTokenCfg() model.AccountConfig {
	return model.AccountConfig{
		DriveID:   "189pc",
		AccountID: "acc-pc-1",
		Credentials: map[string]string{
			"sessionKey":    "SK-QR-1",
			"sessionSecret": "SS-QR-1",
			"accessToken":   "AT-QR-1",
			"refreshToken":  "RT-QR-1",
			"loginName":     "18900000000@189.cn",
		},
		Settings: map[string]string{"family_id": "999"}, // 跳过家庭云自动探测
	}
}

// TestAdditionBackfill189pc 装配回归：BuildStorage 的 JSON 回填后 Addition 已填充。
func TestAdditionBackfill189pc(t *testing.T) {
	d := &cloud189pc.Cloud189PC{}
	st, err := BuildStorage("189pc", "/189pc/a", "a", d.GetAddition(), qrTokenCfg())
	if err != nil {
		t.Fatalf("BuildStorage: %v", err)
	}
	if st.Addition == "" {
		t.Fatal("Storage.Addition 不应为空")
	}

	// 修复前形态：仅 SetStorage → Addition 零值（反证）。
	d.SetStorage(st)
	if d.Addition.SessionKey != "" {
		t.Fatal("反证失败：SetStorage 本不应回填 Addition（说明前提已变，检查测试）")
	}

	// 修复形态：显式回填 → 全字段就位。
	if uerr := json.Unmarshal([]byte(st.Addition), d.GetAddition()); uerr != nil {
		t.Fatalf("回填失败: %v", uerr)
	}
	if d.Addition.SessionKey != "SK-QR-1" || d.Addition.SessionSecret != "SS-QR-1" ||
		d.Addition.AccessToken != "AT-QR-1" || d.Addition.RefreshToken != "RT-QR-1" ||
		d.Addition.LoginName != "18900000000@189.cn" {
		t.Fatalf("Addition 回填不完整: %+v", d.Addition)
	}
	if d.Addition.FamilyID != "999" {
		t.Fatalf("Settings 覆盖未生效: %q", d.Addition.FamilyID)
	}
}

// TestAdapterInit189pcQRTokens 端到端：Adapter.Init（含回填）→ 扫码 token 直连，
// 零密码请求，HMAC 签名头正确。
func TestAdapterInit189pcQRTokens(t *testing.T) {
	FreezeConf(t.TempDir(), true) // base.NewRestyClient 依赖全局 conf

	var userInfoHits, otherHits atomic.Int32
	var gotSessionKey, gotSignature string
	mux := http.NewServeMux()
	mux.HandleFunc("/getUserInfo.action", func(w http.ResponseWriter, r *http.Request) {
		userInfoHits.Add(1)
		gotSessionKey = r.Header.Get("SessionKey")
		gotSignature = r.Header.Get("Signature")
		_, _ = w.Write([]byte(`{"loginName":"18900000000@189.cn","sessionKey":"SK-QR-1","sessionSecret":"SS-QR-1"}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	oldAPI := cloud189pc.API_URL
	cloud189pc.API_URL = srv.URL
	t.Cleanup(func() { cloud189pc.API_URL = oldAPI })

	a := New(Options{
		Meta: driver.Meta{ID: "189pc", Name: "189CloudPC"},
		Caps: model.Capability{},
		NewAlist: func() alistdriver.Driver {
			return &cloud189pc.Cloud189PC{}
		},
	})
	if err := a.Init(context.Background(), qrTokenCfg()); err != nil {
		t.Fatalf("Adapter.Init 应成功（修复前会报用户名或密码为空）: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })

	if userInfoHits.Load() != 1 {
		t.Fatalf("应以 getUserInfo 校验一次: %d", userInfoHits.Load())
	}
	if otherHits.Load() != 0 {
		t.Fatalf("不得触发任何密码登录请求: %d 次", otherHits.Load())
	}
	if gotSessionKey != "SK-QR-1" {
		t.Fatalf("HMAC 头 SessionKey 错误（凭证未到驱动）: %q", gotSessionKey)
	}
	if gotSignature == "" {
		t.Fatal("HMAC Signature 头缺失")
	}
}

// TestAdapterInitInitializesBaseClients Adapter.Init 必须初始化 vendored base 的
// 全局 HTTP 客户端（189pc 直传 put() 用 base.HttpClient；nil 会 panic，P0 十轮）。
func TestAdapterInitInitializesBaseClients(t *testing.T) {
	FreezeConf(t.TempDir(), true)
	var userInfoHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/getUserInfo.action", func(w http.ResponseWriter, r *http.Request) {
		userInfoHits.Add(1)
		_, _ = w.Write([]byte(`{"loginName":"u","sessionKey":"SK-QR-1","sessionSecret":"SS-QR-1"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	oldAPI := cloud189pc.API_URL
	cloud189pc.API_URL = srv.URL
	t.Cleanup(func() { cloud189pc.API_URL = oldAPI })

	a := New(Options{
		Meta:     driver.Meta{ID: "189pc", Name: "189CloudPC"},
		Caps:     model.Capability{},
		NewAlist: func() alistdriver.Driver { return &cloud189pc.Cloud189PC{} },
	})
	if err := a.Init(context.Background(), qrTokenCfg()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if base.HttpClient == nil {
		t.Fatal("base.HttpClient 未初始化（上传直传将 nil panic）")
	}
	if base.RestyClient == nil || base.NoRedirectClient == nil {
		t.Fatal("base 全局 resty 客户端未初始化")
	}
}
