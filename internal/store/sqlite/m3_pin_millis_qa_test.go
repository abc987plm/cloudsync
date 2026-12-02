// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_pin_millis_qa_test.go —— QA 独立取证：pin_expire_at 从 DB 到 JSON 全链路必须是 Unix 毫秒。
//
// 为什么需要这个用例：历史缺陷 cad650d/b97cc11 正是秒/毫秒混用导致 pin 提前 1000 倍过期。
// 这里用带毫秒尾数（…123）的时间点做往返，秒值会立刻露馅；并用真实 JSON 解码
// 检查 tag 名，反射看不到 tag 被改坏的问题（上一轮病根）。
package sqlite

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestQA_PinExpireAtIsUnixMillisecondsEndToEnd 断言 0/-1/>0 三态原样落库与回读。
func TestQA_PinExpireAtIsUnixMillisecondsEndToEnd(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "pin-ms.db"), SkipQuickCheck: true})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 带毫秒尾数的时间点：若有人改成 .Unix()（秒），123 毫秒精度立刻丢失。
	const nowMs = int64(1_700_000_000_123)
	const futureMs = nowMs + 3_600_123
	rows := []model.PinRecord{
		{FilePath: `D:\pin\permanent.txt`, KeyHash: "k-perm", PinExpireAt: -1, UpdatedAt: nowMs},
		{FilePath: `D:\pin\timed.txt`, KeyHash: "k-timed", PinExpireAt: futureMs, UpdatedAt: nowMs},
		{FilePath: `D:\pin\none.txt`, KeyHash: "k-none", PinExpireAt: 0, UpdatedAt: nowMs},
	}
	for i := range rows {
		if err := db.PinRecords().Upsert(ctx, &rows[i]); err != nil {
			t.Fatalf("写入 pin 记录失败: %v", err)
		}
	}
	for _, want := range rows {
		got, err := db.PinRecords().Get(ctx, want.FilePath)
		if err != nil {
			t.Fatalf("读取 pin 记录失败: %v", err)
		}
		if got.PinExpireAt != want.PinExpireAt || got.UpdatedAt != want.UpdatedAt || got.KeyHash != want.KeyHash {
			t.Fatalf("毫秒往返被改写: got=%+v want=%+v", got, want)
		}
	}

	// ListPinned 只包含 -1 与 >now；0（未钉）不能被算作有效 pin。
	pins, err := db.PinRecords().ListPinned(ctx, nowMs)
	if err != nil {
		t.Fatalf("列举有效 pin 失败: %v", err)
	}
	if len(pins) != 2 {
		t.Fatalf("有效 pin 数 = %d，期望 2（永久+未到期）: %+v", len(pins), pins)
	}
	for _, p := range pins {
		if p.PinExpireAt != -1 && p.PinExpireAt <= nowMs {
			t.Fatalf("未过期 pin 混入: %+v", p)
		}
	}

	// 空结果必须是 [] 而不是 nil（JSON 不能变 null）。
	// 注意：永久 pin（-1）与 nowMs 无关，必须先删净所有记录才能构造空集合。
	for _, want := range rows {
		if err := db.PinRecords().Delete(ctx, want.FilePath); err != nil {
			t.Fatalf("清理 pin 记录失败: %v", err)
		}
	}
	empty, err := db.PinRecords().ListPinned(ctx, futureMs+1)
	if err != nil {
		t.Fatalf("列举空 pin 失败: %v", err)
	}
	if empty == nil {
		t.Fatal("空 pin 集合返回 nil，JSON 会变 null")
	}
	if b, err := json.Marshal(empty); err != nil || string(b) != "[]" {
		t.Fatalf("空 pin 集合 JSON = %s，期望 []", b)
	}
}

// TestQA_PinRecordJSONTagIsPinExpireAt 用真实 JSON 解码确认 tag 名（不是反射）。
func TestQA_PinRecordJSONTagIsPinExpireAt(t *testing.T) {
	rec := model.PinRecord{FilePath: `D:\p.txt`, KeyHash: "k", PinExpireAt: 1_700_000_000_123, UpdatedAt: 1}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var decoded struct {
		FilePath    string `json:"filePath"`
		KeyHash     string `json:"keyHash"`
		PinExpireAt int64  `json:"pinExpireAt"`
		UpdatedAt   int64  `json:"updatedAt"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("反序列化失败: %v body=%s", err, b)
	}
	if decoded.PinExpireAt != rec.PinExpireAt || decoded.KeyHash != rec.KeyHash ||
		decoded.FilePath != rec.FilePath || decoded.UpdatedAt != rec.UpdatedAt {
		t.Fatalf("JSON tag 名或毫秒值不符: decoded=%+v raw=%s", decoded, b)
	}
}
