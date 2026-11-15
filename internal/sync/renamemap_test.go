package sync

// renamemap_test.go：⑤ 重命名配对的全规则测试（SDD §4.2.5）。

import (
	"testing"
	"time"
)

// renameEv 构造重命名半条事件。
func renameEv(op OpKind, frn uint64, rel string, usn int64) NormEvent {
	return NormEvent{SyncRootID: "r1", RelPath: rel, Op: op, FRN: frn, USN: usn,
		Size: -1, Mtime: -1}
}

// TestRenamePairedNormalOrder 正常顺序：OLD 先到、NEW 后到 → 合成 OpRename。
//
// 这是验收③的机制基础（同 FRN 配对 → 判定为重命名而非删+传）。
func TestRenamePairedNormalOrder(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	p := NewRenamePairer(RenameOptions{}, clock.Now)

	ops := p.Feed(renameEv(OpRenameOld, 42, "旧名.docx", 100))
	if len(ops) != 0 {
		t.Fatalf("OLD 到达时不应立即产出: %+v", ops)
	}
	ops = p.Feed(renameEv(OpRenameNew, 42, "新名.docx", 101))
	if len(ops) != 1 {
		t.Fatalf("NEW 到达应立即配对: %+v", ops)
	}
	ne := ops[0]
	if ne.Op != OpRename || ne.FromPath != "旧名.docx" || ne.RelPath != "新名.docx" {
		t.Fatalf("配对结果错误: %+v", ne)
	}
	if p.Len() != 0 {
		t.Fatalf("配对后应清空等待队列: %d", p.Len())
	}
}

// TestRenameOldOnlyExpiresToDelete 规则 2：窗口内只有 OLD → 过期降级 OpDelete。
func TestRenameOldOnlyExpiresToDelete(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	p := NewRenamePairer(RenameOptions{}, clock.Now)

	if ops := p.Feed(renameEv(OpRenameOld, 43, "移走的.txt", 100)); len(ops) != 0 {
		t.Fatalf("OLD 到达不应产出: %+v", ops)
	}
	// 窗口内 Expire：不产出。
	if ops := p.Expire(clock.Now().Add(RenameWindow - time.Second)); len(ops) != 0 {
		t.Fatalf("窗口内过期不应产出: %+v", ops)
	}
	// 窗口外 Expire：降级为 OpDelete。
	ops := p.Expire(clock.Now().Add(RenameWindow + time.Second))
	if len(ops) != 1 || ops[0].Op != OpDelete || ops[0].RelPath != "移走的.txt" {
		t.Fatalf("过期应产出 OpDelete: %+v", ops)
	}
}

// TestRenameNewOnlyWithDBFallback 规则 3：只有 NEW 且 DB 有旧路径 → 立即 OpRename。
func TestRenameNewOnlyWithDBFallback(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	p := NewRenamePairer(RenameOptions{
		LookupOldPath: func(frn uint64) (string, bool) {
			if frn == 44 {
				return "db旧路径.txt", true
			}
			return "", false
		},
	}, clock.Now)

	ops := p.Feed(renameEv(OpRenameNew, 44, "新路径.txt", 200))
	if len(ops) != 1 || ops[0].Op != OpRename ||
		ops[0].FromPath != "db旧路径.txt" || ops[0].RelPath != "新路径.txt" {
		t.Fatalf("NEW-only + DB 兜底应产出 OpRename: %+v", ops)
	}
	// 晚到的 OLD 与已处理的 NEW 静默抵消（不产生删除）。
	if ops := p.Feed(renameEv(OpRenameOld, 44, "db旧路径.txt", 199)); len(ops) != 0 {
		t.Fatalf("晚到 OLD 应静默抵消: %+v", ops)
	}
	if p.Len() != 0 {
		t.Fatalf("抵消后应清空: %d", p.Len())
	}
}

// TestRenameNewOnlyWithoutDB 规则 3b：NEW-only 且 DB 无旧路径 → OpCreate。
func TestRenameNewOnlyWithoutDB(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	p := NewRenamePairer(RenameOptions{}, clock.Now)

	ops := p.Feed(renameEv(OpRenameNew, 45, "新文件.txt", 300))
	if len(ops) != 1 || ops[0].Op != OpCreate || ops[0].RelPath != "新文件.txt" {
		t.Fatalf("NEW-only 无 DB 应产出 OpCreate: %+v", ops)
	}
}

// TestRenameCaseOnly 仅大小写变更（SRS FR-25）→ CaseOnly 标记。
func TestRenameCaseOnly(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	p := NewRenamePairer(RenameOptions{}, clock.Now)

	_ = p.Feed(renameEv(OpRenameOld, 46, "report.docx", 400))
	ops := p.Feed(renameEv(OpRenameNew, 46, "Report.docx", 401))
	if len(ops) != 1 || !ops[0].CaseOnly {
		t.Fatalf("仅大小写变更应标记 CaseOnly: %+v", ops)
	}
	// 非 EqualFold（如中文名改英文名）不标记。
	_ = p.Feed(renameEv(OpRenameOld, 47, "报告.docx", 402))
	ops = p.Feed(renameEv(OpRenameNew, 47, "Report.docx", 403))
	if len(ops) != 1 || ops[0].CaseOnly {
		t.Fatalf("语义重命名不应标记 CaseOnly: %+v", ops)
	}
}

// TestRenameReverseOrder NEW 先到、OLD 后到（journal 重放边界切开的异常顺序）。
func TestRenameReverseOrder(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	p := NewRenamePairer(RenameOptions{}, clock.Now)

	// NEW 先到：无 DB 兜底 → OpCreate（保守产出）。
	ops := p.Feed(renameEv(OpRenameNew, 48, "x.txt", 500))
	if len(ops) != 1 || ops[0].Op != OpCreate {
		t.Fatalf("NEW 先到应产出 OpCreate: %+v", ops)
	}
	// 晚到的 OLD：与 resolved 的 NEW 抵消，不产生 OpDelete。
	if ops := p.Feed(renameEv(OpRenameOld, 48, "旧x.txt", 499)); len(ops) != 0 {
		t.Fatalf("晚到 OLD 应抵消: %+v", ops)
	}
}
