package sync

// renamemap.go 实现 ⑤ 重命名配对（SDD §4.2.5）。
//
// 为什么必须配对：USN 里「改名」是两条记录（RENAME_OLD_NAME 与
// RENAME_NEW_NAME），但共享同一个 FRN（T-11 验收②已实测证明）。
// 若按「删除 + 新增」处理，100 个文件改名 = 100 次删除 + 100 次上传，
// 流量爆炸且云端历史丢失（SRS 验收「100 文件改名上传流量 < 2MB」）。
//
// 配对规则（SDD §4.2.5）：
//  1. 同一 FRN 的 OLD 与 NEW 在 30s 窗口内到达 → OpRename{From, To}；
//  2. 窗口内只有 OLD（可能是移到同步盘外）→ 窗口过期降级为 OpDelete；
//  3. 窗口内只有 NEW：FRN 在 DB 中存在（旧路径已知）→ 立即 OpRename（DB 补全
//     旧路径）；否则 → OpCreate。晚到的 OLD 与已处理的 NEW 静默抵消；
//  4. 仅大小写变更（SRS FR-25）：配对后 strings.EqualFold(from, to) →
//     CaseOnly 标记，下游走两步改名，不产生上传；
//  5. 跨卷移动（FRN 变了）：本层天然按 OpDelete+OpCreate 处理（无配对）。

import (
	"strings"
	"time"
)

// RenameWindow 是配对等待窗口（SDD §4.2.5：30s）。
const RenameWindow = 30 * time.Second

// RenameOptions 是配对参数（零值字段取 SDD 默认）。
type RenameOptions struct {
	// Window 覆盖配对窗口（<=0 用默认 30s）。
	Window time.Duration
	// LookupOldPath 是 NEW-only 时的 DB 兜底：按 FRN 查旧相对路径。
	// 可为 nil（此时 NEW-only 一律降级 OpCreate）。
	LookupOldPath func(frn uint64) (relPath string, ok bool)
	// Now 可注入时钟。
	Now func() time.Time
}

// renameHalf 是等待配对的半条记录。
type renameHalf struct {
	ev       NormEvent
	resolved bool // NEW-only 已按规则 3 处理（rename/create 已产出），晚到 OLD 静默抵消
	at       time.Time
}

// RenamePairer 是 FRN 重命名配对器。
type RenamePairer struct {
	opts       RenameOptions
	pendingOld map[uint64]*renameHalf
	pendingNew map[uint64]*renameHalf
}

// NewRenamePairer 构造配对器。
func NewRenamePairer(opts RenameOptions, now func() time.Time) *RenamePairer {
	if opts.Now == nil {
		opts.Now = now
	}
	if opts.Window <= 0 {
		opts.Window = RenameWindow
	}
	return &RenamePairer{
		opts:       opts,
		pendingOld: make(map[uint64]*renameHalf, 16),
		pendingNew: make(map[uint64]*renameHalf, 16),
	}
}

// Feed 输入一条重命名半条事件，返回立即产出的合成操作（可为空）。
//
// 事件要求：OpRenameOld 的 RelPath 是旧路径、OpRenameNew 的 RelPath 是新路径
// （两者分别来自 USN 记录自身的 parent+name，由归一化保证）。
func (p *RenamePairer) Feed(ev NormEvent) []NormEvent {
	now := p.opts.Now()
	switch ev.Op {
	case OpRenameOld:
		// 规则 1：NEW 已先到（异常顺序）→ 直接配对。
		if half, ok := p.pendingNew[ev.FRN]; ok && !half.resolved {
			delete(p.pendingNew, ev.FRN)
			return []NormEvent{p.paired(ev, half.ev)}
		}
		if half, ok := p.pendingNew[ev.FRN]; ok && half.resolved {
			// NEW 已被规则 3 处理（rename/create 已产出）：晚到的 OLD 抵消。
			delete(p.pendingNew, ev.FRN)
			return nil
		}
		p.pendingOld[ev.FRN] = &renameHalf{ev: ev, at: now}
		return nil
	case OpRenameNew:
		// 规则 1：正常顺序，OLD 在等。
		if half, ok := p.pendingOld[ev.FRN]; ok {
			delete(p.pendingOld, ev.FRN)
			return []NormEvent{p.paired(half.ev, ev)}
		}
		// 规则 3：NEW-only → DB 兜底。
		if p.opts.LookupOldPath != nil {
			if from, ok := p.opts.LookupOldPath(ev.FRN); ok {
				ne := ev
				ne.Op = OpRename
				ne.FromPath = from
				ne.CaseOnly = strings.EqualFold(from, ev.RelPath) && from != ev.RelPath
				// resolved 标记：晚到的 OLD 静默抵消。
				p.pendingNew[ev.FRN] = &renameHalf{ev: ne, resolved: true, at: now}
				return []NormEvent{ne}
			}
		}
		// 规则 3b：DB 无旧路径 → OpCreate（保守：文件存在即可传）。
		ne := ev
		ne.Op = OpCreate
		p.pendingNew[ev.FRN] = &renameHalf{ev: ne, resolved: true, at: now}
		return []NormEvent{ne}
	default:
		return nil // 只接受半条事件
	}
}

// paired 合成 OpRename（OLD 在前、NEW 在后）。
func (p *RenamePairer) paired(oldEv, newEv NormEvent) NormEvent {
	ne := newEv
	ne.Op = OpRename
	ne.FromPath = oldEv.RelPath
	ne.CaseOnly = strings.EqualFold(oldEv.RelPath, newEv.RelPath) &&
		oldEv.RelPath != newEv.RelPath
	return ne
}

// Expire 处理窗口过期：OLD-only → OpDelete（规则 2：可能移到同步盘外）。
func (p *RenamePairer) Expire(now time.Time) []NormEvent {
	var out []NormEvent
	for frn, half := range p.pendingOld {
		if now.Sub(half.at) >= p.opts.Window {
			delete(p.pendingOld, frn)
			ne := half.ev
			ne.Op = OpDelete
			out = append(out, ne)
		}
	}
	// pendingNew 的过期条目（resolved）直接清理，不产出。
	for frn, half := range p.pendingNew {
		if now.Sub(half.at) >= p.opts.Window {
			delete(p.pendingNew, frn)
		}
	}
	return out
}

// Len 返回等待配对的半条数（自检/测试用）。
func (p *RenamePairer) Len() int { return len(p.pendingOld) + len(p.pendingNew) }
