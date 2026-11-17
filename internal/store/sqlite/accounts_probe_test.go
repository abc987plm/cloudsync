// SPDX-License-Identifier: AGPL-3.0-or-later
// UpdateProbeState 的部分更新语义测试（T-39）：nil 列不覆盖、显式列写入。
package sqlite

import (
	"context"
	"reflect"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// TestUpdateProbeStatePartialUpdate 验收探测记账落库：
// 指针字段 nil = 保持原值；显式赋值 = 写入；空更新 = 无副作用。
func TestUpdateProbeStatePartialUpdate(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	id := seedAccount(t, db, "acc-probe", "探测账号")

	// 先写一版基线记账。
	base := int64(1111111111)
	one := 1
	if err := db.Accounts().UpdateProbeState(ctx, id, store.ProbeStateUpdate{
		Status:               ptrStatus(model.AccountNetworkError),
		Detail:               ptrString("网络抖动"),
		ProbeFailStreak:      &one,
		LastProbeAt:          &base,
		CaptchaChallenges1h:  &one,
		CaptchaWindowStartAt: &base,
		MembershipTier:       ptrString("vip"),
	}); err != nil {
		t.Fatalf("基线 UpdateProbeState 失败: %v", err)
	}
	a, err := db.Accounts().Get(ctx, id)
	if err != nil {
		t.Fatalf("读取账号失败: %v", err)
	}
	if a.Status != model.AccountNetworkError || a.StatusDetail != "网络抖动" {
		t.Fatalf("基线状态 = %s/%s, 期望 network_error/网络抖动", a.Status, a.StatusDetail)
	}
	if a.ProbeFailStreak != 1 || a.CaptchaChallenges1h != 1 || a.MembershipTier != "vip" {
		t.Fatalf("基线记账 = streak:%d captcha:%d tier:%s", a.ProbeFailStreak, a.CaptchaChallenges1h, a.MembershipTier)
	}
	if a.LastProbeAt != base || a.CaptchaWindowStartAt != base {
		t.Fatalf("基线时间戳 = probe:%d window:%d", a.LastProbeAt, a.CaptchaWindowStartAt)
	}

	// 部分更新：只改 streak 与状态，其余列必须保持原值。
	three := 3
	okAt := base + 1000
	if err := db.Accounts().UpdateProbeState(ctx, id, store.ProbeStateUpdate{
		Status:          ptrStatus(model.AccountNormal),
		ProbeFailStreak: &three,
		LastProbeOKAt:   &okAt,
	}); err != nil {
		t.Fatalf("部分更新失败: %v", err)
	}
	a, _ = db.Accounts().Get(ctx, id)
	if a.Status != model.AccountNormal {
		t.Fatalf("状态应更新为 normal, 得到 %s", a.Status)
	}
	if a.ProbeFailStreak != 3 || a.LastProbeOKAt != okAt {
		t.Fatalf("显式列未写入: streak=%d okAt=%d", a.ProbeFailStreak, a.LastProbeOKAt)
	}
	// nil 列保持原值（Detail / Captcha / Tier / LastProbeAt / Window）。
	if a.StatusDetail != "网络抖动" || a.CaptchaChallenges1h != 1 || a.MembershipTier != "vip" {
		t.Fatalf("nil 列被覆盖: detail=%q captcha=%d tier=%s", a.StatusDetail, a.CaptchaChallenges1h, a.MembershipTier)
	}
	if a.LastProbeAt != base || a.CaptchaWindowStartAt != base {
		t.Fatalf("nil 时间列被覆盖: probe=%d window=%d", a.LastProbeAt, a.CaptchaWindowStartAt)
	}

	// 空更新：语义成功且无任何变化。
	before, _ := db.Accounts().Get(ctx, id)
	if err := db.Accounts().UpdateProbeState(ctx, id, store.ProbeStateUpdate{}); err != nil {
		t.Fatalf("空更新不应报错: %v", err)
	}
	after, _ := db.Accounts().Get(ctx, id)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("空更新改变了账号行: %+v → %+v", *before, *after)
	}

	// CredKind 变更（重新授权后 Cookie 型转 Token 型等场景）。
	ck := model.CredSessionCookie
	if err := db.Accounts().UpdateProbeState(ctx, id, store.ProbeStateUpdate{CredKind: &ck}); err != nil {
		t.Fatalf("CredKind 更新失败: %v", err)
	}
	a, _ = db.Accounts().Get(ctx, id)
	if a.CredKind != model.CredSessionCookie {
		t.Fatalf("CredKind = %s, 期望 session_cookie", a.CredKind)
	}
}

// 不存在的账号：与既有 Update* 方法一致，UPDATE 0 行受影响不算错误（静默成功）。
func TestUpdateProbeStateMissingAccount(t *testing.T) {
	db := openTestDB(t)
	one := 1
	if err := db.Accounts().UpdateProbeState(context.Background(), "no-such", store.ProbeStateUpdate{ProbeFailStreak: &one}); err != nil {
		t.Fatalf("UPDATE 0 行不应报错: %v", err)
	}
}

func ptrStatus(s model.AccountStatus) *model.AccountStatus { return &s }
func ptrString(s string) *string                           { return &s }
