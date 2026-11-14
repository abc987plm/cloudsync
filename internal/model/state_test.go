package model

import (
	"testing"
)

// TestSyncStateEnumValues 断言 11 态的字符串值与 openapi SyncStateEnum 逐字一致。
func TestSyncStateEnumValues(t *testing.T) {
	want := map[SyncState]string{
		StateCloudOnly:       "cloud_only",
		StatePendingDownload: "pending_download",
		StateDownloading:     "downloading",
		StateSynced:          "synced",
		StateLocalOnly:       "local_only",
		StatePendingUpload:   "pending_upload",
		StateUploading:       "uploading",
		StateConflict:        "conflict",
		StateFailed:          "failed",
		StateIgnored:         "ignored",
		StatePendingDelete:   "pending_delete",
	}
	states := AllStates()
	if len(states) != 11 {
		t.Fatalf("应有 11 个状态，实际 %d 个", len(states))
	}
	for s, str := range want {
		if string(s) != str {
			t.Fatalf("状态 %v 的字符串值为 %q，期望 %q", s, string(s), str)
		}
		if !s.IsValid() {
			t.Fatalf("状态 %s 应被 IsValid 认可", s)
		}
	}
	if StateUnset.IsValid() {
		t.Fatal("StateUnset 不应属于 11 态")
	}
	if SyncState("bogus").IsValid() {
		t.Fatal("未知状态不应通过 IsValid")
	}
}

// TestAllLegalEdges 对应 T-02 验收点①：每个合法边都必须可迁移。
func TestAllLegalEdges(t *testing.T) {
	edges := AllTransitions()
	if len(edges) == 0 {
		t.Fatal("转换表为空")
	}
	for _, tr := range edges {
		if !CanTransition(tr.From, tr.To) {
			t.Fatalf("合法边未被认可: %s → %s (trigger=%s)", tr.From, tr.To, tr.Trigger)
		}
		if tr.Trigger == "" {
			t.Fatalf("边 %s → %s 缺少 Trigger", tr.From, tr.To)
		}
		if got := TriggerOf(tr.From, tr.To); got == "" {
			t.Fatalf("边 %s → %s 查不到 trigger", tr.From, tr.To)
		} else if !triggersOfPair(tr.From, tr.To)[got] {
			t.Fatalf("边 %s → %s 的 TriggerOf 返回 %s，不在该边的 trigger 集合内",
				tr.From, tr.To, got)
		}
	}
}

// TestAllIllegalEdges 是全量非法边覆盖：对 12×11 的组合逐一断言，
// 凡不在转换表里的组合都必须被判定为非法（比"抽样"更强，且只多几微秒）。
func TestAllIllegalEdges(t *testing.T) {
	legal := make(map[[2]SyncState]bool, len(transitions))
	for _, tr := range transitions {
		legal[[2]SyncState{tr.From, tr.To}] = true
	}
	froms := append([]SyncState{StateUnset}, AllStates()...)
	tos := AllStates()
	illegalCount := 0
	for _, from := range froms {
		for _, to := range tos {
			want := legal[[2]SyncState{from, to}]
			got := CanTransition(from, to)
			if got != want {
				t.Fatalf("CanTransition(%q, %q) = %v，期望 %v", from, to, got, want)
			}
			if !want {
				illegalCount++
			}
		}
	}
	if illegalCount == 0 {
		t.Fatal("非法边数量为 0，说明索引构造有问题")
	}
	t.Logf("合法边 %d 条，非法边 %d 条", len(transitions), illegalCount)
}

// TestNoSelfLoopExceptPaused 断言没有自环（暂停语义靠"冻结"实现，不靠自环边）。
func TestNoSelfLoopExceptPaused(t *testing.T) {
	for _, tr := range transitions {
		if tr.From == tr.To {
			t.Fatalf("转换表不应包含自环: %s → %s（暂停语义由 TrSyncRootPaused 冻结实现）", tr.From, tr.To)
		}
	}
}

// TestTerminalStates 校验终态定义与"是否有进行中活动"一致。
func TestTerminalStates(t *testing.T) {
	terminal := map[SyncState]bool{
		StateSynced: true, StateCloudOnly: true, StateLocalOnly: true,
		StateConflict: true, StateFailed: true, StateIgnored: true,
	}
	for _, s := range AllStates() {
		if got := s.IsTerminal(); got != terminal[s] {
			t.Fatalf("IsTerminal(%s) = %v，期望 %v", s, got, terminal[s])
		}
	}
	for _, s := range []SyncState{StateDownloading, StateUploading} {
		if !s.IsActive() {
			t.Fatalf("%s 应为活动状态", s)
		}
		if s.IsTerminal() {
			t.Fatalf("%s 不应是终态", s)
		}
	}
	for _, s := range []SyncState{StatePendingDownload, StatePendingUpload, StatePendingDelete} {
		if !s.IsPending() {
			t.Fatalf("%s 应为等待状态", s)
		}
	}
}

// TestStatePriority 校验呈现优先级（SRS §7.1，数值越小越优先）。
func TestStatePriority(t *testing.T) {
	ordered := []SyncState{
		StateFailed, StateConflict, StateDownloading, StateUploading,
		StatePendingDownload, StatePendingUpload, StatePendingDelete,
		StateIgnored, StateSynced, StateCloudOnly, StateLocalOnly,
	}
	for i := 1; i < len(ordered); i++ {
		prev, cur := ordered[i-1], ordered[i]
		if prev.Priority() >= cur.Priority() {
			t.Fatalf("优先级顺序错误: %s(%d) 应优先于 %s(%d)",
				prev, prev.Priority(), cur, cur.Priority())
		}
	}
	if SyncState("bogus").Priority() != 99 {
		t.Fatal("未知状态的优先级应为 99")
	}
}

// TestTransitionsFrom 校验出边查询与转换表一致。
func TestTransitionsFrom(t *testing.T) {
	for _, s := range append([]SyncState{StateUnset}, AllStates()...) {
		got := TransitionsFrom(s)
		wantCount := 0
		for _, tr := range transitions {
			if tr.From == s {
				wantCount++
			}
		}
		if len(got) != wantCount {
			t.Fatalf("%s 的出边数 = %d，期望 %d", s, len(got), wantCount)
		}
		for _, tr := range got {
			if tr.From != s {
				t.Fatalf("TransitionsFrom(%s) 返回了源状态为 %s 的边", s, tr.From)
			}
		}
	}
	// cloud_only → pending_download 有三条边（本地访问 / 预取 / 云端变更），必须都保留。
	refs := 0
	for _, tr := range TransitionsFrom(StateCloudOnly) {
		if tr.To == StatePendingDownload {
			refs++
		}
	}
	if refs != 3 {
		t.Fatalf("cloud_only → pending_download 应有 3 条带不同 trigger 的边，实际 %d", refs)
	}
}

// triggersOfPair 返回某一对 (from,to) 上所有 trigger 的集合，用于多条同向边的断言。
func triggersOfPair(from, to SyncState) map[Trigger]bool {
	out := make(map[Trigger]bool, 2)
	for _, tr := range transitions {
		if tr.From == from && tr.To == to {
			out[tr.Trigger] = true
		}
	}
	return out
}
