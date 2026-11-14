package logx

import "strings"

// 敏感字段名清单（小写比较）。命中即脱敏，只留前 4 字符 + "***"。
//
// 为什么强制在 Handler 层做而不是调用点：调用点分散在 100+ 处，
// 只要有一处忘记就会泄凭证；Handler 层是唯一收口点（SDD §13.6）。
var sensitiveKeys = map[string]struct{}{
	"access_token":  {},
	"accesstoken":   {},
	"refresh_token": {},
	"refreshtoken":  {},
	"token":         {},
	"password":      {},
	"passwd":        {},
	"pass":          {},
	"cookie":        {},
	"set-cookie":    {},
	"app_secret":    {},
	"appsecret":     {},
	"client_secret": {},
	"clientsecret":  {},
	"secret":        {},
	"authorization": {},
	"credential":    {},
	"signature":     {},
	"sign":          {},
}

// pathKeys 是需要做"中间打码"的键（保留扩展名）。
var pathKeys = map[string]struct{}{
	"path":      {},
	"rel_path":  {},
	"file":      {},
	"src":       {},
	"dst":       {},
	"localpath": {},
	"cloudpath": {},
	"filepath":  {},
	"file_path": {},
}

// Redactor 实现日志脱敏规则（全库唯一实现）。
type Redactor struct {
	// PathPlaintext 为 true 时路径不打码（settings.log.pathPlaintext=true）。
	PathPlaintext bool
}

// NewRedactor 构造脱敏器。
func NewRedactor(pathPlaintext bool) *Redactor {
	return &Redactor{PathPlaintext: pathPlaintext}
}

// RedactValue 对单个字符串做脱敏：敏感键 → 前 4 字符 + ***；路径键 → 中间打码。
func (r *Redactor) RedactValue(key, val string) string {
	lower := strings.ToLower(key)
	if _, ok := sensitiveKeys[lower]; ok {
		return maskSecret(val)
	}
	if _, ok := pathKeys[lower]; ok && !r.PathPlaintext {
		return maskPath(val)
	}
	return val
}

// maskSecret 保留前 4 个字符，其余以 *** 替代；长度不足 8 时整体打码。
func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) < 8 {
		return "***"
	}
	return string(runes[:4]) + "***"
}

// maskPath 保留首段与扩展名，中间打码：a/b/c.docx → a/***/***.docx。
//
// 目的：既能在日志里区分"哪个文件"，又不泄露完整目录结构（可能含用户名）。
func maskPath(p string) string {
	if p == "" {
		return ""
	}
	norm := strings.ReplaceAll(p, `\`, "/")
	parts := strings.Split(norm, "/")
	// 去掉空段（前导 / 或盘符后的空串）
	clean := make([]string, 0, len(parts))
	for _, s := range parts {
		if s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return "/"
	}
	last := clean[len(clean)-1]
	last = maskMiddle(last)
	if len(clean) == 1 {
		return last
	}
	return clean[0] + "/***/" + last
}

// maskMiddle 保留文件名的扩展名，主体打码：a.docx → ***.docx。
func maskMiddle(name string) string {
	idx := strings.LastIndex(name, ".")
	if idx <= 0 || idx == len(name)-1 {
		return "***"
	}
	ext := name[idx:]
	if len(ext) > 12 { // 过长的"扩展名"多半不是扩展名，整体打码
		return "***"
	}
	return "***" + ext
}
