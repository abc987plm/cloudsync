// SPDX-License-Identifier: AGPL-3.0-or-later
// reconcile_qa_test.go —— QA 独立取证：V5 并集算法四情形 + 冲突 DB 胜的 WARN 日志 + 毫秒口径。
//
// 为什么需要这个用例：现有的 reconcile_test.go 只验报告计数与动作目标，
// 没有验"冲突真的记了 WARN"（SDD §10 自检项），也没有验 State↔PinRecord 的毫秒往返。
// 这里把 slog 默认处理器临时换成内存 buffer，直接抓 WARN 记录；
// 并用带毫秒尾数的时间点走完 FromRecord→ToRecord→EffectiveExpire 全链路。
package pinreconcile

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// TestQA_ReconcileFourIntersectionCasesWithActions 独立重跑四情形，并逐字段核对 Action。
func TestQA_ReconcileFourIntersectionCasesWithActions(t *testing.T) {
	const nowMs = int64(1_700_000_000_123) // 带毫秒尾数，秒值会露馅
	cases := []struct {
		name       string
		db         []model.PinRecord
		cf         []CFEntry
		wantKept   int
		wantAddDB  int
		wantAddCF  int
		wantConf   int
		wantTarget string
		wantOp     string
		wantReason string
		wantExpire int64
	}{
		{
			name:       "①两侧都pinned_以DB到期时刻保持",
			db:         []model.PinRecord{{FilePath: `D:\qa\a.txt`, KeyHash: "ka", PinExpireAt: -1, UpdatedAt: nowMs}},
			cf:         []CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\qa\a.txt`, KeyHash: "ka"}, State: pinstate.State{Pinned: true, Source: "cfapi"}}},
			wantKept:   1,
			wantTarget: "cfapi",
			wantOp:     "keep",
			wantReason: "db_wins",
			wantExpire: -1,
		},
		{
			name:       "②仅DBpinned_回填CfAPI",
			db:         []model.PinRecord{{FilePath: `D:\qa\b.txt`, KeyHash: "kb", PinExpireAt: nowMs + 3600_123, UpdatedAt: nowMs}},
			cf:         []CFEntry{},
			wantAddCF:  1,
			wantTarget: "cfapi",
			wantOp:     "set",
			wantReason: "db_only",
			wantExpire: nowMs + 3600_123,
		},
		{
			name:       "③仅CfAPIpinned_用户手pin写回DB",
			db:         []model.PinRecord{},
			cf:         []CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\qa\c.txt`, KeyHash: "kc"}, State: pinstate.State{Pinned: true, ExpireAtMs: nowMs + 7200_000, Source: "cfapi"}}},
			wantAddDB:  1,
			wantTarget: "db",
			wantOp:     "set",
			wantReason: "cf_only",
			wantExpire: nowMs + 7200_000,
		},
		{
			name:       "④冲突_DB永久胜过CF有到期",
			db:         []model.PinRecord{{FilePath: `D:\qa\d.txt`, KeyHash: "kd", PinExpireAt: -1, UpdatedAt: nowMs}},
			cf:         []CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\qa\d.txt`, KeyHash: "kd"}, State: pinstate.State{Pinned: true, ExpireAtMs: nowMs + 3600_123, Source: "cfapi"}}},
			wantConf:   1,
			wantTarget: "cfapi",
			wantOp:     "keep",
			wantReason: "db_wins",
			wantExpire: -1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := Reconcile(tc.db, tc.cf, nowMs)
			if rep.Kept != tc.wantKept || rep.AddedDB != tc.wantAddDB ||
				rep.AddedCF != tc.wantAddCF || rep.Conflicts != tc.wantConf {
				t.Fatalf("报告计数 = kept:%d addedDB:%d addedCF:%d conflicts:%d，期望 %d/%d/%d/%d",
					rep.Kept, rep.AddedDB, rep.AddedCF, rep.Conflicts,
					tc.wantKept, tc.wantAddDB, tc.wantAddCF, tc.wantConf)
			}
			if len(rep.Actions) != 1 || len(rep.Paths) != 1 {
				t.Fatalf("动作/路径数 = %d/%d，期望 1/1: %+v", len(rep.Actions), len(rep.Paths), rep)
			}
			a := rep.Actions[0]
			if a.Target != tc.wantTarget || a.Op != tc.wantOp || a.Reason != tc.wantReason {
				t.Fatalf("动作不符: target=%s op=%s reason=%s，期望 %s/%s/%s",
					a.Target, a.Op, a.Reason, tc.wantTarget, tc.wantOp, tc.wantReason)
			}
			if a.Ref.AbsPath == "" || a.Ref.KeyHash == "" {
				t.Fatalf("动作缺少定位键: %+v", a.Ref)
			}
			if a.State.ExpireAtMs != tc.wantExpire || a.State.Permanent != (tc.wantExpire == -1) {
				t.Fatalf("动作状态毫秒值不符: %+v，期望 expire=%d", a.State, tc.wantExpire)
			}
		})
	}
}

// captureSlog 临时替换全局 slog 默认处理器；测试内串行调用，不能与 t.Parallel 同用。
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	old := slog.Default()
	buf := &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// TestQA_ConflictCaseEmitsWarnWithDBWins 是 SDD §10 "冲突 DB 胜且有 WARN 日志"的直接取证。
func TestQA_ConflictCaseEmitsWarnWithDBWins(t *testing.T) {
	const nowMs = int64(1_700_000_000_123)
	buf := captureSlog(t)
	rep := Reconcile(
		[]model.PinRecord{{FilePath: `D:\qa\conflict.txt`, KeyHash: "kc2", PinExpireAt: -1, UpdatedAt: nowMs}},
		[]CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\qa\conflict.txt`, KeyHash: "kc2"},
			State: pinstate.State{Pinned: true, ExpireAtMs: nowMs + 3_600_000, Source: "cfapi"}}},
		nowMs)
	if rep.Conflicts != 1 {
		t.Fatalf("冲突计数 = %d，期望 1", rep.Conflicts)
	}
	out := buf.String()
	if !strings.Contains(out, "pin.reconcile_conflict") {
		t.Fatalf("未记录冲突 WARN 日志: %q", out)
	}
	if !strings.Contains(out, "db_wins") {
		t.Fatalf("WARN 日志缺少裁决口径 db_wins: %q", out)
	}
	if !strings.Contains(out, `D:\qa\conflict.txt`) {
		t.Fatalf("WARN 日志缺少冲突路径: %q", out)
	}

	// 对照组：非冲突场景不应误报 WARN，否则日志会淹没真正的冲突。
	buf.Reset()
	Reconcile(
		[]model.PinRecord{{FilePath: `D:\qa\ok.txt`, KeyHash: "ko", PinExpireAt: -1, UpdatedAt: nowMs}},
		[]CFEntry{{Ref: pinstate.PathRef{AbsPath: `D:\qa\ok.txt`, KeyHash: "ko"},
			State: pinstate.State{Pinned: true, Source: "cfapi"}}},
		nowMs)
	if strings.Contains(buf.String(), "pin.reconcile_conflict") {
		t.Fatalf("非冲突场景误报 WARN: %q", buf.String())
	}
}

// TestQA_PinStateExpireAtMsFullChain 断言 0/-1/>0 三态在 State↔PinRecord 转换中不被当成秒。
func TestQA_PinStateExpireAtMsFullChain(t *testing.T) {
	const nowMs = int64(1_700_000_000_123)
	const futureMs = nowMs + 3_600_123
	ref := pinstate.PathRef{AbsPath: `D:\qa\ms.txt`, KeyHash: "kms"}

	timed := pinstate.State{Pinned: true, ExpireAtMs: futureMs, Source: "db"}
	st := pinstate.FromRecord(model.PinRecord{FilePath: ref.AbsPath, KeyHash: ref.KeyHash,
		PinExpireAt: futureMs, UpdatedAt: nowMs}, nowMs)
	if st.ExpireAtMs != futureMs || st.Permanent || !st.Pinned {
		t.Fatalf("FromRecord 毫秒被改写: %+v，期望 expire=%d", st, futureMs)
	}
	rec := pinstate.ToRecord(ref, st, nowMs)
	if rec.PinExpireAt != futureMs {
		t.Fatalf("ToRecord 毫秒被改写: %d，期望 %d", rec.PinExpireAt, futureMs)
	}
	if got := pinstate.EffectiveExpire(timed); got != futureMs {
		t.Fatalf("EffectiveExpire = %d，期望 %d", got, futureMs)
	}
	if !rec.Pinned(nowMs) || rec.Pinned(futureMs+1) {
		t.Fatalf("过期判定错误: pinnedNow=%v pinnedAfter=%v", rec.Pinned(nowMs), rec.Pinned(futureMs+1))
	}

	perm := pinstate.ToRecord(ref, pinstate.State{Pinned: true, Permanent: true}, nowMs)
	if perm.PinExpireAt != -1 || !perm.Pinned(nowMs+1_000_000_000) {
		t.Fatalf("永久 pin 语义损坏: %+v", perm)
	}
	unpinned := pinstate.ToRecord(ref, pinstate.State{Pinned: false}, nowMs)
	if unpinned.PinExpireAt != 0 || unpinned.Pinned(nowMs) {
		t.Fatalf("未钉住语义损坏: %+v", unpinned)
	}
}

// TestQA_ReconcileEmptySlicesAreJSONEmpty 断言空集合 JSON 是 [] 而不是 null（解码真实 JSON）。
func TestQA_ReconcileEmptySlicesAreJSONEmpty(t *testing.T) {
	rep := Reconcile(nil, nil, 1)
	if rep.Actions == nil || rep.Paths == nil {
		t.Fatalf("空报告返回 nil 切片: %+v", rep)
	}
	b, err := json.Marshal(struct {
		Actions []Action `json:"actions"`
		Paths   []string `json:"paths"`
	}{Actions: rep.Actions, Paths: rep.Paths})
	if err != nil || !strings.Contains(string(b), `"actions":[]`) || !strings.Contains(string(b), `"paths":[]`) {
		t.Fatalf("空报告 JSON = %s err=%v，期望 [] 而非 null", b, err)
	}
}
