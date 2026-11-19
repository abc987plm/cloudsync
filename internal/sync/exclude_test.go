package sync

// exclude_test.go：排除规则解析与匹配（FR-38 纯函数面）。

import (
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

func TestParseExcludeRules(t *testing.T) {
	got := model.ParseExcludeRules(" *.tmp \n\n# 注释\nnode_modules\r\nbuild/output\n")
	want := []string{"*.tmp", "node_modules", "build/output"}
	if len(got) != len(want) {
		t.Fatalf("解析条数 %d != %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 条 = %q，期望 %q", i, got[i], want[i])
		}
	}
	if !model.ExcludeRules(nil).IsEmpty() || !model.ParseExcludeRules("").IsEmpty() {
		t.Fatal("空文本应解析为空集")
	}
}

func TestExcludeMatcherSegmentRule(t *testing.T) {
	m := NewExcludeMatcher("*.tmp\nnode_modules")
	cases := []struct {
		rel  string
		want string
	}{
		{"a.txt", ""},
		{"cache.tmp", "*.tmp"},
		{"sub/deep/cache.tmp", "*.tmp"},
		{"node_modules", "node_modules"},
		{"node_modules/lib/x.js", "node_modules"},
		{"vendor/node_modules/y.js", "node_modules"},
		{"docs/readme.md", ""},
	}
	for _, c := range cases {
		if got := m.Match(c.rel); got != c.want {
			t.Errorf("Match(%q) = %q，期望 %q", c.rel, got, c.want)
		}
	}
	// 根自身与 nil 匹配器直通。
	if m.Match("") != "" {
		t.Error("根路径不应命中")
	}
	var nilM *ExcludeMatcher
	if nilM.Match("a.tmp") != "" {
		t.Error("nil 匹配器应直通")
	}
}

func TestExcludeMatcherPathRule(t *testing.T) {
	m := NewExcludeMatcher("build/output\ndocs/*.draft")
	cases := []struct {
		rel  string
		want string
	}{
		{"build/output", "build/output"},
		{"build/output/bin/app.exe", "build/output"}, // 祖先目录命中 → 整棵子树
		{"build/other/x", ""},
		{"docs/a.draft", "docs/*.draft"},
		{"docs/sub/b.draft", ""}, // '*' 不跨目录
	}
	for _, c := range cases {
		if got := m.Match(c.rel); got != c.want {
			t.Errorf("Match(%q) = %q，期望 %q", c.rel, got, c.want)
		}
	}
}

// TestNewExcludeMatcherEmpty 空用户规则时仍保留内置默认项（P0 十四轮：
// *.part/*.tmp/.cloudsync-trash/~$* 恒生效，不可被用户规则取消）。
func TestNewExcludeMatcherEmpty(t *testing.T) {
	m := NewExcludeMatcher("")
	if m == nil {
		t.Fatal("内置默认规则应始终生效（不可返回 nil）")
	}
	for _, rel := range []string{"a.part", "dir/b.tmp", ".cloudsync-trash/x", "~$report.docx"} {
		if m.Match(rel) == "" {
			t.Fatalf("内置排除未命中: %s", rel)
		}
	}
	if m.Match("normal.txt") != "" {
		t.Fatal("普通文件不应被内置规则排除")
	}
}
