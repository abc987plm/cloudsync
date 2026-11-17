// SPDX-License-Identifier: AGPL-3.0-or-later
// probe_test.go —— 探测预算测试（验收⑥：FR-1I 15 分钟预算 + 最便宜探测动作）。
package alist189dual

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestIntervalForTable 探测间隔表（§5.3.4（8）逐行，注入时钟无关——纯函数）。
func TestIntervalForTable(t *testing.T) {
	cfg := DefaultBudgetConfig()
	cases := []struct {
		name       string
		active     bool
		status     model.AccountStatus
		lastRisk   bool
		captchaCnt int
		want       time.Duration
	}{
		{"活跃账号 15min", true, model.AccountNormal, false, 0, 15 * time.Minute},
		{"仅浏览不探测", false, model.AccountNormal, false, 0, 0},
		{"上次触发风控 60min", true, model.AccountNormal, true, 0, 60 * time.Minute},
		{"1h 内 3 次验证码停止", true, model.AccountNormal, false, 3, 0},
		{"need_reauth 停止", true, model.AccountNeedReauth, false, 0, 0},
		{"captcha_required 停止", true, model.AccountCaptchaRequired, false, 0, 0},
		{"temp_blocked 停止", true, model.AccountTempBlocked, false, 0, 0},
		{"disabled 停止", true, model.AccountDisabled, false, 0, 0},
		{"protocol_changed 停止", true, model.AccountProtocolChanged, false, 0, 0},
		{"network_error 停止", true, model.AccountNetworkError, false, 0, 0},
		{"restricted 停止", true, model.AccountRestricted, false, 0, 0},
	}
	for _, c := range cases {
		got := IntervalFor(cfg, c.active, c.status, c.lastRisk, c.captchaCnt)
		if got != c.want {
			t.Errorf("%s: IntervalFor = %s, 期望 %s", c.name, got, c.want)
		}
	}
}

// TestIntervalForConfigurable 验收⑥「间隔可配 5–60min」：配置钳制生效。
func TestIntervalForConfigurable(t *testing.T) {
	cfg := DefaultBudgetConfig()
	// 配到下限之下 → 钳到 5min。
	cfg.ActiveInterval = time.Minute
	if got := IntervalFor(cfg, true, model.AccountNormal, false, 0); got != cfg.MinInterval {
		t.Fatalf("过短配置应钳到下限 5min, 得到 %s", got)
	}
	// 配到上限之上 → 钳到 60min。
	cfg.ActiveInterval = 2 * time.Hour
	if got := IntervalFor(cfg, true, model.AccountNormal, false, 0); got != cfg.MaxInterval {
		t.Fatalf("过长配置应钳到上限 60min, 得到 %s", got)
	}
	// 合法配置直通（用户配 30min → 30min）。
	cfg.ActiveInterval = 30 * time.Minute
	if got := IntervalFor(cfg, true, model.AccountNormal, false, 0); got != 30*time.Minute {
		t.Fatalf("合法配置应直通, 得到 %s", got)
	}
}

// slowFace 是探测时阻塞在 ctx 上的面（超时上限断言，无真实长 sleep）。
type slowFace struct {
	dualFakeBase
	started chan struct{}
}

func (f *slowFace) List(ctx context.Context, _ model.CloudPath, _ model.Page) (*model.ListResult, error) {
	close(f.started) // 通知测试：请求已发出
	<-ctx.Done()     // 挂住直到超时/取消
	return nil, ctx.Err()
}

// TestProbeCheapestCheapestAction 最便宜探测动作：≤1 个请求 / 预算内超时 / 无副作用。
func TestProbeCheapestCheapestAction(t *testing.T) {
	face := &slowFace{started: make(chan struct{})}
	cfg := DefaultBudgetConfig()
	cfg.ProbeTimeout = 200 * time.Millisecond // 测试压缩预算窗（语义不变：ctx 超时即返回）
	start := time.Now()
	res, err := ProbeCheapest(context.Background(), face, cfg)
	elapsed := time.Since(start)
	// 超时上限：探测在预算窗口内完成（验收⑥）。
	if elapsed > cfg.ProbeTimeout+500*time.Millisecond {
		t.Fatalf("探测耗时 %s 超出预算（验收⑥）", elapsed)
	}
	if err == nil {
		t.Fatalf("超时探测应返回错误")
	}
	if res.Verdict != model.ProbeNetError {
		t.Fatalf("ctx 超时应分类为 net_error（不改账号状态）, 得到 %s", res.Verdict)
	}
	if res.LatencyMs < 0 {
		t.Fatalf("latency 应记录")
	}
}

// okProbeFace 是探测成功的面（计数 1 次请求）。
type okProbeFace struct {
	dualFakeBase
	lists int
}

func (f *okProbeFace) List(_ context.Context, _ model.CloudPath, _ model.Page) (*model.ListResult, error) {
	f.lists++
	return &model.ListResult{}, nil
}

func (f *okProbeFace) AuthProbe(context.Context) (*model.AuthProbeResult, error) {
	return &model.AuthProbeResult{Verdict: model.ProbeOK, HTTPStatus: 200}, nil
}

// TestProbeCheapestSingleRequest 探测动作只发 1 个请求（List Limit=1）且 verdict=ok。
func TestProbeCheapestSingleRequest(t *testing.T) {
	face := &okProbeFace{}
	res, err := ProbeCheapest(context.Background(), face, DefaultBudgetConfig())
	if err != nil {
		t.Fatalf("成功探测不应报错: %v", err)
	}
	if res.Verdict != model.ProbeOK || res.HTTPStatus != 200 {
		t.Fatalf("verdict = %s/%d, 期望 ok/200", res.Verdict, res.HTTPStatus)
	}
	if face.lists != 1 {
		t.Fatalf("探测请求 = %d 次, 期望 1（最便宜动作约束）", face.lists)
	}
}

// TestProbeCheapestClassify 探测错误按 errmap 分类（风控特征 → temp_blocked）。
func TestProbeCheapestClassify(t *testing.T) {
	// 风控面：返回 LIMIT_TEMP_BLOCKED。
	face := &classifyingFace{code: model.CodeLimitTempBlocked}
	res, err := ProbeCheapest(context.Background(), face, DefaultBudgetConfig())
	if err == nil {
		t.Fatalf("风控探测应返回错误")
	}
	if res.Verdict != model.ProbeTempBlocked {
		t.Fatalf("verdict = %s, 期望 temp_blocked", res.Verdict)
	}
	// 验证码面。
	face2 := &classifyingFace{code: model.CodeAuthCaptchaRequired}
	res2, _ := ProbeCheapest(context.Background(), face2, DefaultBudgetConfig())
	if res2.Verdict != model.ProbeCaptchaRequired {
		t.Fatalf("verdict = %s, 期望 captcha_required", res2.Verdict)
	}
	// 协议变更面。
	face3 := &classifyingFace{code: model.CodeDriverProtocolChange}
	res3, _ := ProbeCheapest(context.Background(), face3, DefaultBudgetConfig())
	if res3.Verdict != model.ProbeProtocolChanged {
		t.Fatalf("verdict = %s, 期望 protocol_changed", res3.Verdict)
	}
}

// classifyingFace 返回固定错误码的面（分类断言输入）。
type classifyingFace struct {
	dualFakeBase
	code model.Code
}

func (f *classifyingFace) List(context.Context, model.CloudPath, model.Page) (*model.ListResult, error) {
	return nil, model.E(f.code, "探测注入错误")
}
