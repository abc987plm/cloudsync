// SPDX-License-Identifier: AGPL-3.0-or-later
// handshake_test.go —— P0 四轮：双协议握手错误透出 + Cookie 串往返无损。
package alist189dual

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// TestInitHandshakeErrorsSurface 两个握手错误都必须进最终 message（此前被丢弃）。
func TestInitHandshakeErrorsSurface(t *testing.T) {
	d := New(Options{
		PCFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return nil, errors.New("189pc 指纹校验失败 (proto drift)")
		},
		WebFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return nil, errors.New("cookie 登录失败: cookie_names=[SSON] 最终URL=https://open.e.189.cn/web/login")
		},
	})
	err := d.Init(context.Background(), model.AccountConfig{AccountID: "acc-x"})
	if err == nil {
		t.Fatal("双协议失败必须报错")
	}
	msg := err.Error()
	for _, want := range []string{"189pc 指纹校验失败", "最终URL=https://open.e.189.cn/web/login", "proto drift"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message 缺 %q: %s", want, msg)
		}
	}
	if model.CodeOf(err) != model.CodeAuthExpired {
		t.Fatalf("错误码应为 AUTH_EXPIRED: %v", model.CodeOf(err))
	}
	// 不得再只剩笼统一句。
	if strings.Contains(msg, "请重新授权") && !strings.Contains(msg, "189pc=") {
		t.Fatalf("仍是笼统错误: %s", msg)
	}
}

// TestInitHandshakeNilFactory 工厂未装配的面标注"未装配/未执行"。
func TestInitHandshakeNilFactory(t *testing.T) {
	d := New(Options{
		PCFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return nil, errors.New("pc boom")
		},
		// WebFactory nil
	})
	err := d.Init(context.Background(), model.AccountConfig{AccountID: "acc-y"})
	if err == nil || !strings.Contains(err.Error(), "未装配/未执行") {
		t.Fatalf("web 面未装配需显式标注: %v", err)
	}
	if !strings.Contains(err.Error(), "pc boom") {
		t.Fatalf("pc 错误丢失: %v", err)
	}
}

// TestCookieStringRoundTripProperty Cookie 串序列化→解析往返无损（200 次随机，
// 值覆盖 ';' ',' 空格 引号 '=' '%' '+' '/' 等 Cookie 串分隔符与保留字符）。
func TestCookieStringRoundTripProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	alphabet := []rune("abcXYZ019_;, \"'=%+/\\|.:?&<>~!@#()[]{}*^\t-")
	randValue := func() string {
		n := rng.Intn(24) // 0~23 字符（含空值）
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteRune(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	for round := 0; round < 200; round++ {
		cookies := map[string]string{}
		for i := 0; i < 1+rng.Intn(6); i++ {
			cookies["K"+strings.ToUpper(string(rune('A'+i)))] = randValue()
		}
		round1 := ParseCookieString(SerializeCookieString(cookies))
		if len(round1) != len(cookies) {
			t.Fatalf("第 %d 轮键数不符: ser=%q got=%v want=%v",
				round, SerializeCookieString(cookies), round1, cookies)
		}
		for k, want := range cookies {
			if round1[k] != want {
				t.Fatalf("第 %d 轮键 %s 往返失真: ser=%q got=%q want=%q",
					round, k, SerializeCookieString(cookies), round1[k], want)
			}
		}
		// 二次往返（幂等）：序列化必须稳定（键排序）。
		ser1 := SerializeCookieString(round1)
		ser2 := SerializeCookieString(ParseCookieString(ser1))
		if ser1 != ser2 {
			t.Fatalf("第 %d 轮序列化不稳定: %q vs %q", round, ser1, ser2)
		}
	}
}

// TestCookieStringLegacyCompat 历史未编码串（存量 DB）仍可解析。
func TestCookieStringLegacyCompat(t *testing.T) {
	got := ParseCookieString("COOKIE_LOGIN_USER=real-login-user; E_INVITE_TGID=tg-real")
	if got["COOKIE_LOGIN_USER"] != "real-login-user" || got["E_INVITE_TGID"] != "tg-real" {
		t.Fatalf("存量串解析回归: %v", got)
	}
}
