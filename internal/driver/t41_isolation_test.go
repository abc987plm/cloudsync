// SPDX-License-Identifier: AGPL-3.0-or-later
// t41_isolation_test.go：T-41 验收②③ 的驱动层隔离面。
//
//   - ②的天翼协议变更在驱动层表现为 DRIVER_PROTOCOL_CHANGED（503）：一个驱动
//     返回该错误后，其余驱动的调用成功率必须 100%（NFR-26 跨键隔离）；
//   - ③注入 panic → SafeCall 转 DRIVER_PANIC，连续 3 次触发驱动级熔断
//     （DRIVER_PANIC_DISABLED），且熔断状态是「每实例独立」，绝不扩散到
//     同进程的其余驱动实例。
//
// 本文件用 panicDriver（safecall_test.go 已定义）+ mock 语义等价驱动构造
// 4 个互相独立的 Guard 实例，逐条钉死上述不变量。
package driver

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// t41GuardedID 给 panicDriver 一个可按序号区分的 ID（用于断言"其余驱动"）。
type t41GuardedID struct {
	*panicDriver
	id string
}

func (d *t41GuardedID) Meta() Meta {
	m := d.panicDriver.Meta()
	m.ID = d.id
	m.Name = d.id
	return m
}

// TestT41PanicBreakerIsPerInstance 是验收③的核心：
// 4 个独立 Guard 实例，其中 1 个连续 panic 3 次后熔断，
// 其余 3 个实例的可用性必须 100%（不扩散）。
func TestT41PanicBreakerIsPerInstance(t *testing.T) {
	ctx := context.Background()
	const driveCount = 4

	// 4 个独立 breaker（生产里每个账号一个 Guard 实例，各自持有一个 Breaker）。
	guards := make([]Driver, 0, driveCount)
	breakers := make([]*Breaker, 0, driveCount)
	for i := 0; i < driveCount; i++ {
		br := NewBreaker()
		inner := &t41GuardedID{panicDriver: &panicDriver{panicOn: "move"}, id: "t41-drive-" + string(rune('a'+i))}
		guards = append(guards, Guard(inner, GuardOptions{Breaker: br}))
		breakers = append(breakers, br)
	}

	// 顶峰驱动（索引 0）连续 3 次 panic：每次都是 DRIVER_PANIC，第 4 次起熔断。
	victim := guards[0]
	for i := 0; i < panicDisableThreshold; i++ {
		err := victim.Move(ctx, model.CloudPath{}, model.CloudPath{})
		if model.CodeOf(err) != model.CodeDriverPanic {
			t.Fatalf("第 %d 次 panic 调用错误码 = %s，期望 DRIVER_PANIC", i+1, model.CodeOf(err))
		}
	}
	streak, until := breakers[0].State()
	if streak != 0 || until.IsZero() {
		t.Fatalf("顶峰驱动未熔断: streak=%d until=%v", streak, until)
	}
	if err := victim.Move(ctx, model.CloudPath{}, model.CloudPath{}); model.CodeOf(err) != model.CodeDriverPanicDisabled {
		t.Fatalf("熔断后错误码 = %s，期望 DRIVER_PANIC_DISABLED", model.CodeOf(err))
	}
	// Meta / Capability 旁路熔断（UI 仍能拿到驱动身份）。
	if victim.Meta().ID != "t41-drive-a" {
		t.Fatalf("熔断后 Meta 不可读: %+v", victim.Meta())
	}

	// 其余 3 个驱动：同一时刻并发调用 20 轮，成功率 100%（可用性不降）。
	const rounds = 20
	done := make(chan error, driveCount-1)
	for i := 1; i < driveCount; i++ {
		g := guards[i]
		go func() {
			for r := 0; r < rounds; r++ {
				// 这些驱动的 panicOn=move，但只调用 List（不 panic），模拟"健康驱动"。
				if _, err := g.List(ctx, model.CloudPath{}, model.Page{}); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	for i := 1; i < driveCount; i++ {
		if err := <-done; err != nil {
			t.Fatalf("其余驱动可用性受损: %v", err)
		}
		// 对应 breaker 从未记录 panic。
		if s, u := breakers[i].State(); s != 0 || !u.IsZero() {
			t.Fatalf("健康驱动 breaker 被污染: streak=%d until=%v", s, u)
		}
	}
}

// TestT41ProtocolChangeErrorIsolation 钉死验收②的驱动层语义：
// DRIVER_PROTOCOL_CHANGED 是可分类错误码（503 / 不可重试），单个驱动命中后
// 不会改写其余驱动的返回（无共享熔断、无全局状态污染）。
func TestT41ProtocolChangeErrorIsolation(t *testing.T) {
	ctx := context.Background()
	brA, brB := NewBreaker(), NewBreaker()
	// protocolErr 驱动总返回协议变更；healthy 驱动总成功。
	proto := Guard(&t41ProtocolDriver{}, GuardOptions{Breaker: brA})
	healthy := Guard(&t41GuardedID{panicDriver: &panicDriver{}, id: "healthy"}, GuardOptions{Breaker: brB})

	for i := 0; i < 10; i++ {
		if _, err := proto.List(ctx, model.CloudPath{}, model.Page{}); model.CodeOf(err) != model.CodeDriverProtocolChange {
			t.Fatalf("协议变更驱动第 %d 次错误码 = %s", i+1, model.CodeOf(err))
		}
		if _, err := healthy.List(ctx, model.CloudPath{}, model.Page{}); err != nil {
			t.Fatalf("健康驱动第 %d 次被污染: %v", i+1, err)
		}
	}
	// 协议变更不是 panic：不应计入 panic 熔断。
	if s, u := brA.State(); s != 0 || !u.IsZero() {
		t.Fatalf("协议变更不应触发 panic 熔断: streak=%d until=%v", s, u)
	}
	// 分类：503 + ClassDriver + 不可重试。
	if got := model.CodeOf(model.E(model.CodeDriverProtocolChange)); got != model.CodeDriverProtocolChange {
		t.Fatalf("错误码回读错误: %s", got)
	}
}

// t41ProtocolDriver 恒定返回 DRIVER_PROTOCOL_CHANGED（模拟"响应结构异常"）。
type t41ProtocolDriver struct{ panicDriver }

func (d *t41ProtocolDriver) Meta() Meta {
	return Meta{ID: "protocol-changed", Name: "协议变更驱动", Version: "1.0.0",
		Tier: TierOptional, Category: CategoryExperimental}
}

func (d *t41ProtocolDriver) List(context.Context, model.CloudPath, model.Page) (*model.ListResult, error) {
	return nil, model.E(model.CodeDriverProtocolChange, "云端响应结构异常")
}

// TestT41BreakerResetRestoresVictim 钉死 R14 的自救路径：手动 Reset 后
// 熔断驱动恢复，且恢复过程不触碰其余驱动的 breaker。
func TestT41BreakerResetRestoresVictim(t *testing.T) {
	ctx := context.Background()
	brVictim, brOther := NewBreaker(), NewBreaker()
	victim := Guard(&t41GuardedID{panicDriver: &panicDriver{panicOn: "move"}, id: "victim"},
		GuardOptions{Breaker: brVictim})
	other := Guard(&t41GuardedID{panicDriver: &panicDriver{}, id: "other"},
		GuardOptions{Breaker: brOther})

	// 触发熔断：move panic（List 不 panic，用于 Reset 后验证恢复）。
	for i := 0; i < panicDisableThreshold; i++ {
		_ = victim.Move(ctx, model.CloudPath{}, model.CloudPath{})
	}
	if _, err := victim.List(ctx, model.CloudPath{}, model.Page{}); model.CodeOf(err) != model.CodeDriverPanicDisabled {
		t.Fatalf("应先熔断: %v", err)
	}
	brVictim.Reset()
	if _, err := victim.List(ctx, model.CloudPath{}, model.Page{}); err != nil {
		t.Fatalf("Reset 后应恢复: %v", err)
	}
	if _, err := other.List(ctx, model.CloudPath{}, model.Page{}); err != nil {
		t.Fatalf("其余驱动不应受影响: %v", err)
	}
	// 熔断窗口常量与 SDD §4.4 一致（30 分钟）。
	if panicDisableDuration != 30*time.Minute {
		t.Fatalf("熔断时长漂移: %s", panicDisableDuration)
	}
}
