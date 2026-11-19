package sync

// exclude.go：排除规则的匹配器（FR-38 消费面唯一入口）。
//
// 生产接线点（四个消费方共用同一匹配器，保证"排除即不上传、不下载、
// 状态标 ignored"的一致口径）：
//   - 对账：reconcile.go scanCloud（云端剪枝）/ diffAndApply（本地 ignored 行）；
//   - 增量对账：reconcile.go PollOnce（列举剪枝）；
//   - 预估：preview.go collectCloud（与 scanCloud 语义严格一致）；
//   - 状态引擎：engine.go recalc（ExcludedBy 输入，FR-71：排除 + 待任务 → ignored）。
//
// 纯函数匹配、无 IO 无时钟；匹配器不可变，可并发使用。

import (
	"path"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// ExcludeMatcher 是预编译的排除规则匹配器。
type ExcludeMatcher struct {
	rules model.ExcludeRules
}

// BuiltinExcludeRules 是内置默认排除项（用户规则不可取消，P0 十四轮）。
//
//   - *.part / *.tmp：传输临时文件（T-18 下载 .part 约定）——曾被当普通文件
//     同步，污染云端（实测 readme.txt.part → pending_upload）；
//   - .cloudsync-trash：删除落点目录（SDD §9.5）；
//   - ~$*：Office 打开锁文件，内容无意义且高频变动。
const BuiltinExcludeRules = "*.part\n*.tmp\n.cloudsync-trash\n~$*"

// NewExcludeMatcher 从规则文本构造匹配器（内置默认规则恒生效，与用户规则合并）。
func NewExcludeMatcher(raw string) *ExcludeMatcher {
	merged := BuiltinExcludeRules
	if strings.TrimSpace(raw) != "" {
		merged = merged + "\n" + raw
	}
	rules := model.ParseExcludeRules(merged)
	if rules.IsEmpty() {
		return nil
	}
	return &ExcludeMatcher{rules: rules}
}

// Match 返回命中的规则原文；未命中返回空串。
//
// rel 必须是 / 分隔的同步盘相对路径；rel == ""（同步盘根自身）恒不命中。
// 目录命中即整棵子树排除（由调用方剪枝：walk 不入队、BFS 不列举）。
func (m *ExcludeMatcher) Match(rel string) string {
	if m == nil || rel == "" {
		return ""
	}
	segs := strings.Split(rel, "/")
	for _, rule := range m.rules {
		if matchRule(rule, rel, segs) {
			return rule
		}
	}
	return ""
}

// matchRule 单条规则判定（格式约定见 model.ExcludeRules）。
func matchRule(rule, rel string, segs []string) bool {
	if !strings.Contains(rule, "/") {
		// 段名规则：任意层级命中即排除。
		for _, seg := range segs {
			if ok, err := path.Match(rule, seg); err == nil && ok {
				return true
			}
		}
		return false
	}
	// 路径规则：整体 glob 命中，或命中某级祖先目录（目录规则排除整棵子树）。
	rule = strings.Trim(rule, "/")
	if ok, err := path.Match(rule, rel); err == nil && ok {
		return true
	}
	for i := 1; i < len(segs); i++ {
		prefix := strings.Join(segs[:i], "/")
		if ok, err := path.Match(rule, prefix); err == nil && ok {
			return true
		}
	}
	return false
}

// IsBuiltinTempRel 判断路径是否为内置"临时/垃圾"项（P0 十四轮）：
// 传输临时文件（*.part / *.tmp）、Office 打开锁（~$*）、删除落点子树
// （.cloudsync-trash）。这类条目**连状态行都不应产生**（不进 sync_state），
// 否则 UI 会显示一堆无意义的"待上传"，USN 引擎也可能把它们传给云端。
func IsBuiltinTempRel(rel string) bool {
	if rel == "" {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".cloudsync-trash" {
			return true
		}
	}
	base := rel
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		base = rel[i+1:]
	}
	return strings.HasSuffix(base, ".part") || strings.HasSuffix(base, ".tmp") ||
		strings.HasPrefix(base, "~$")
}
