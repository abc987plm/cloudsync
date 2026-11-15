package model

import "strings"

// ExcludeRules 是同步盘的排除规则集合（FR-38，SRS）。
//
// 文本格式（sync_roots.exclude_rules 列的存储口径，唯一约定）：
//   - 换行分隔；空行与 '#' 开头的注释行忽略；规则首尾空白裁剪；
//   - 不含 '/' 的规则：按「任意层级的路径段名」匹配（Go path.Match glob），
//     例：*.tmp、node_modules、Thumbs.db；
//   - 含 '/' 的规则：按「同步盘相对路径」匹配——路径整体 glob 命中，
//     或规则命中某级祖先目录（即整棵子树排除），例：build/output、docs/temp。
//
// `.cloudsync-trash` 不由本机制管理（SDD §9.5：回收站剪枝唯一定义点在
// local.SkipTrash，排除规则是用户配置的第二层剪枝）。
type ExcludeRules []string

// ParseExcludeRules 把规则文本解析为规则集；空文本返回 nil。
// \r\n（Windows 编辑器产物）与 \n 均可。
func ParseExcludeRules(s string) ExcludeRules {
	var out ExcludeRules
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// IsEmpty 判断规则集是否为空（空集时消费方可跳过匹配，零开销直通）。
func (r ExcludeRules) IsEmpty() bool { return len(r) == 0 }
