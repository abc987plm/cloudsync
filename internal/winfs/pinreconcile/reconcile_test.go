package pinreconcile

import (
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// 四种交集情形必须表驱动：切换引擎时最容易丢的是"用户手工 pin"和"永久 pin"，
// 单独写 happy path 测试无法发现并集归并被写成交集/差集。
func TestReconcileFourIntersectionCases(t *testing.T) {
	const nowMs = int64(1_700_000_000_000)
	cases := []struct {
		name          string
		db            []model.PinRecord
		cf            []CFEntry
		wantKept      int
		wantAddedDB   int
		wantAddedCF   int
		wantConflict  int
		wantTarget    string
		wantPermanent bool
	}{
		{
			// 情形① 两侧都 pinned：保持，以 DB 到期时刻回填系统侧。
			name: "db_and_cf_pinned",
			db:   []model.PinRecord{{FilePath: `D:\a.txt`, KeyHash: "k1", PinExpireAt: -1, UpdatedAt: nowMs}},
			cf: []CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\a.txt`, KeyHash: "k1"},
				State: pinstate.State{Pinned: true, Source: "cfapi"}}},
			wantKept: 1, wantTarget: "cfapi", wantPermanent: true,
		},
		{
			// 情形② 仅 DB pinned：切到 cfapi 时必须回填，否则用户的固定意图丢失。
			name:        "db_only",
			db:          []model.PinRecord{{FilePath: `D:\b.txt`, KeyHash: "k2", PinExpireAt: -1, UpdatedAt: nowMs}},
			cf:          []CFEntry{},
			wantAddedCF: 1, wantTarget: "cfapi", wantPermanent: true,
		},
		{
			// 情形③ 仅 CfAPI pinned：用户可能在 Explorer 里手 pin 过，必须以系统侧写回 DB。
			name: "cf_only",
			db:   []model.PinRecord{},
			cf: []CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\c.txt`, KeyHash: "k3"},
				State: pinstate.State{Pinned: true, Source: "cfapi"}}},
			wantAddedDB: 1, wantTarget: "db",
		},
		{
			// 情形④ 冲突：DB 永久 vs CF 有到期时刻。永久是更强的用户意图，DB 必胜。
			name: "conflict_db_permanent_wins",
			db:   []model.PinRecord{{FilePath: `D:\d.txt`, KeyHash: "k4", PinExpireAt: -1, UpdatedAt: nowMs}},
			cf: []CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\d.txt`, KeyHash: "k4"},
				State: pinstate.State{Pinned: true, ExpireAtMs: nowMs + 3600000, Source: "cfapi"}}},
			wantConflict: 1, wantTarget: "cfapi", wantPermanent: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := Reconcile(tc.db, tc.cf, nowMs)
			if rep.Kept != tc.wantKept || rep.AddedDB != tc.wantAddedDB ||
				rep.AddedCF != tc.wantAddedCF || rep.Conflicts != tc.wantConflict {
				t.Fatalf("报告计数 = kept:%d addedDB:%d addedCF:%d conflicts:%d，期望 %d/%d/%d/%d",
					rep.Kept, rep.AddedDB, rep.AddedCF, rep.Conflicts,
					tc.wantKept, tc.wantAddedDB, tc.wantAddedCF, tc.wantConflict)
			}
			if len(rep.Actions) != 1 {
				t.Fatalf("动作数 = %d，期望 1：%+v", len(rep.Actions), rep.Actions)
			}
			a := rep.Actions[0]
			if a.Target != tc.wantTarget {
				t.Fatalf("回填目标 = %s，期望 %s", a.Target, tc.wantTarget)
			}
			if a.Ref.KeyHash == "" || a.Ref.AbsPath == "" {
				t.Fatalf("动作缺少定位键：%+v", a.Ref)
			}
			if tc.wantPermanent && !a.State.Permanent {
				t.Fatalf("冲突/永久场景应保留 DB 的永久语义，实际 %+v", a.State)
			}
		})
	}
}

// TestReconcileEmptyIsNotNil 保证并集为空时报告里的切片仍是 []（JSON 不能是 null）。
func TestReconcileEmptyIsNotNil(t *testing.T) {
	rep := Reconcile(nil, nil, 1)
	if rep.Actions == nil || rep.Paths == nil {
		t.Fatalf("空并集返回了 nil 切片：%+v", rep)
	}
}
