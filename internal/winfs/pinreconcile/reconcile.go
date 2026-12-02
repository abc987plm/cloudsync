// SPDX-License-Identifier: AGPL-3.0-or-later
// reconcile.go —— 引擎切换时 DB ↔ CfAPI pin 状态并集核对（M3 T-21，SDD:4233 ④）。
//
// 核心口径：DB 是唯一事实源；取「DB pinned ∪ CfAPI pinned」，冲突时 DB 胜并记 WARN。
// 只影响新会话，不把已存在占位符自动格式转换（SDD §4.1 ②）。本包只产出 Action，
// 不直接写系统侧或 DB——执行权在 hydrate.Manager，便于表驱动测试。
package pinreconcile

import (
	"log/slog"
	"sort"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// CFEntry 是系统侧（CfAPI）扫到的一条 pin。
type CFEntry struct {
	Ref   pinstate.PathRef
	State pinstate.State
}

// Action 是一条待执行的回填动作。
type Action struct {
	Ref    pinstate.PathRef
	Target string // "cfapi" | "db"
	Op     string // "set" | "clear" | "keep"
	State  pinstate.State
	Reason string
}

// Report 是核对结果（空集合必须 [] 不能 nil）。
type Report struct {
	Kept      int
	AddedDB   int
	AddedCF   int
	Conflicts int
	Applied   int // 实际回填成功数（由执行方 hydrate.Manager 累加）
	Failed    int // 回填失败数；失败不吞，记 WARN 供诊断
	Actions   []Action
	Paths     []string
}

// Reconcile 按并集归并两类 pin；db 为空等价于"切到 cfapi 后首次核对"。
func Reconcile(db []model.PinRecord, cf []CFEntry, nowMs int64) *Report {
	rep := &Report{Actions: make([]Action, 0), Paths: make([]string, 0)}
	byPath := make(map[string]*pair)
	addPair := func(path string) *pair {
		p := byPath[path]
		if p == nil {
			p = &pair{ref: pinstate.PathRef{AbsPath: path}}
			byPath[path] = p
		}
		return p
	}
	for _, rec := range db {
		if !rec.Pinned(nowMs) {
			continue
		}
		p := addPair(rec.FilePath)
		p.ref.KeyHash = rec.KeyHash
		p.db = pinstate.FromRecord(rec, nowMs)
		p.dbPresent = true
	}
	for _, e := range cf {
		if !e.State.Pinned {
			continue
		}
		p := addPair(e.Ref.AbsPath)
		if p.ref.KeyHash == "" {
			p.ref.KeyHash = e.Ref.KeyHash
		}
		p.cf = e.State
		p.cf.Source = "cfapi"
		p.cfPresent = true
	}

	paths := make([]string, 0, len(byPath))
	for path := range byPath {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		p := byPath[path]
		rep.Paths = append(rep.Paths, path)
		switch {
		case p.dbPresent && p.cfPresent:
			// 永久 vs 有到期 = 冲突：DB 胜（永久优先），记 WARN。
			// 只有"一方永久、另一方带明确到期时刻"才算冲突；
			// CfAPI 没有到期概念（ExpireAtMs=0）时不能误判为冲突。
			conflict := (p.db.Permanent && p.cf.ExpireAtMs > 0 && !p.cf.Permanent) ||
				(p.cf.Permanent && p.db.ExpireAtMs > 0 && !p.db.Permanent)
			if conflict {
				rep.Conflicts++
				slog.Warn("pin.reconcile_conflict", "path", path,
					"dbExpireAtMs", p.db.ExpireAtMs, "cfExpireAtMs", p.cf.ExpireAtMs,
					"decision", "db_wins")
			} else {
				rep.Kept++
			}
			// 以 DB 到期时刻回填系统侧（CfAPI 只认 pinned/unpinned，DB 仍是事实源）。
			rep.Actions = append(rep.Actions, Action{
				Ref: p.ref, Target: "cfapi", Op: "keep", State: p.db, Reason: "db_wins",
			})
		case p.dbPresent:
			rep.AddedCF++
			rep.Actions = append(rep.Actions, Action{
				Ref: p.ref, Target: "cfapi", Op: "set", State: p.db, Reason: "db_only",
			})
		case p.cfPresent:
			// 用户可能在 Explorer 里手工 pin 过；以系统侧为准写回 DB。
			rep.AddedDB++
			cfState := p.cf
			cfState.Source = "reconciled"
			rep.Actions = append(rep.Actions, Action{
				Ref: p.ref, Target: "db", Op: "set", State: cfState, Reason: "cf_only",
			})
		}
	}
	return rep
}

// pair 是同一路径两侧的归并态。
type pair struct {
	ref       pinstate.PathRef
	db        pinstate.State
	cf        pinstate.State
	dbPresent bool
	cfPresent bool
}
