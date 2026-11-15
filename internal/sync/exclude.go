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

// NewExcludeMatcher 从规则文本构造匹配器；空文本返回 nil（调用方零开销直通）。
func NewExcludeMatcher(raw string) *ExcludeMatcher {
	rules := model.ParseExcludeRules(raw)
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
