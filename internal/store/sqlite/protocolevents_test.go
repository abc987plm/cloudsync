// SPDX-License-Identifier: AGPL-3.0-or-later
// protocol_events store 测试（T-37 验收④ 的落库面）。
package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// TestProtocolEventStoreLifecycle 覆盖：Append（ID 回填）→ ListRecent（DESC + since 过滤）
// → Count → 参数校验（原因码未登记 / 空 account_id）。
func TestProtocolEventStoreLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	id := seedAccount(t, db, "acc-pe", "双协议账号")
	st := db.ProtocolEvents()

	t0 := time.UnixMilli(1700000000000)

	// ① 接入落定："" → 189pc（auto）。
	ev1 := model.NewProtocolEvent(id, "", model.Proto189PC, model.ReasonProtocolInit, true, t0)
	if err := st.Append(ctx, ev1); err != nil {
		t.Fatalf("写入接入审计失败: %v", err)
	}
	if ev1.ID == 0 {
		t.Fatalf("Append 应回填自增 ID")
	}

	// ② 降级：189pc → 189（连续 3 次解析失败，auto）。
	ev2 := model.NewProtocolEvent(id, model.Proto189PC, model.Proto189, model.ReasonParseFailLimit, true, t0.Add(30*time.Second))
	if err := st.Append(ctx, ev2); err != nil {
		t.Fatalf("写入降级审计失败: %v", err)
	}

	// ③ 恢复：189 → 189pc（24h 静默重试成功，auto）。
	ev3 := model.NewProtocolEvent(id, model.Proto189, model.Proto189PC, model.ReasonUpgradeRetryOK, true, t0.Add(24*time.Hour))
	if err := st.Append(ctx, ev3); err != nil {
		t.Fatalf("写入恢复审计失败: %v", err)
	}

	// ④ 用户锁定：auto=false。
	ev4 := model.NewProtocolEvent(id, model.Proto189PC, model.Proto189, model.ReasonUserLocked, false, t0.Add(25*time.Hour))
	if err := st.Append(ctx, ev4); err != nil {
		t.Fatalf("写入锁定审计失败: %v", err)
	}

	// ListRecent：全量 4 行，按 at DESC。
	evs, err := st.ListRecent(ctx, id, 0, 0)
	if err != nil {
		t.Fatalf("查询审计失败: %v", err)
	}
	if len(evs) != 4 {
		t.Fatalf("审计行 = %d, 期望 4", len(evs))
	}
	if evs[0].ReasonCode != model.ReasonUserLocked || evs[3].ReasonCode != model.ReasonProtocolInit {
		t.Fatalf("排序应为 at DESC: %s → %s", evs[0].ReasonCode, evs[3].ReasonCode)
	}

	// since 过滤：24h 后的 2 行。
	evs, _ = st.ListRecent(ctx, id, t0.Add(24*time.Hour).UnixMilli(), 0)
	if len(evs) != 2 {
		t.Fatalf("since 过滤后 = %d 行, 期望 2", len(evs))
	}

	// Count。
	if n, _ := st.Count(ctx); n != 4 {
		t.Fatalf("Count = %d, 期望 4", n)
	}

	// 参数校验：原因码未登记。
	bad := model.NewProtocolEvent(id, model.Proto189PC, model.Proto189, "no_such", true, t0)
	if err := st.Append(ctx, bad); err == nil {
		t.Fatalf("未登记原因码应被拒绝")
	}
	// 空 account_id。
	if err := st.Append(ctx, model.NewProtocolEvent("", model.Proto189PC, model.Proto189, model.ReasonUserLocked, true, t0)); err == nil {
		t.Fatalf("空 account_id 应被拒绝")
	}
}
