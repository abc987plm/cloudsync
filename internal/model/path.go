package model

import (
	"strings"
)

// 路径相关的常量（SRS §1.2 / SDD §6.1）。
const (
	// MaxPathBytes 是虚拟路径全长的字节上限。
	MaxPathBytes = 4096
	// MaxSegmentBytes 是单个路径段的字节上限。
	MaxSegmentBytes = 255
	// MaxAliasBytes 是账号别名的字节上限。
	MaxAliasBytes = 64
	// PathSeparator 是虚拟路径分隔符。
	PathSeparator = "/"
)

// illegalInEscape 是"云端允许、Windows 不允许"因而必须转义的字符集（SDD §6.2 规则 1）。
const illegalInEscape = `<>:"/\|?*`

// reservedNames 是 Windows 的保留设备名（不区分大小写，含带扩展名形式）。
var reservedNames = map[string]struct{}{
	"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
	"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {},
	"COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
	"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {},
	"LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
	// CLOCK$ 是 NT 时代的保留设备名，Win10/11 仍拒绝创建同名文件，一并列入。
	"CLOCK$": {},
}

// CloudPath 是统一虚拟路径的三段式表示（SDD §6.1、增量设计 §6.4）。
//
//	virtual_path := "/" drive_id "/" account "/" rel_path
//
// 为什么 RelPath 用 string 而不是 []string：
//   - 与 DDL 的 nodes.rel_path 列一一对应，避免"段数组 ↔ 字符串"两份真源不一致；
//   - 每个段进入 RelPath 前已用 EscapeSegment 转义，转义后的段内绝不含 "/"，
//     因此 "a/b" 的切分是唯一且无歧义的（空段由 ValidateCloudRelPath 拒绝）。
//
// 需要按段操作时用 Segments()，它是 RelPath 的派生视图，不持有独立状态。
type CloudPath struct {
	// Drive 是驱动 ID（如 "aliyun"），大小写敏感。
	Drive string
	// Account 是账号标识（内部 UUID 或别名），大小写敏感。
	Account string
	// RelPath 是账号内相对路径，'/' 分隔且已转义；"" 表示账号根。
	RelPath string
}

// ParseCloudPath 解析形如 "/aliyun/personal/个人盘/a/b.txt" 的虚拟路径。
//
// 规则（SDD §6.1）：
//   - 必须以 "/" 开头，段数 ≥ 2（drive + account），第 3 段起为 RelPath；
//   - 不允许空段（"//"）与 "."/".." 段；
//   - "/aliyun/personal" 等价于 "/aliyun/personal/" → RelPath 为空（账号根）。
//
// 注意：本函数**不做反转义**。虚拟路径是转义后的形态，RelPath 中的段保持转义，
// 需要真实文件名时用 UnescapePath。
func ParseCloudPath(s string) (CloudPath, error) {
	if s == "" {
		return CloudPath{}, E(CodeParamInvalid, "虚拟路径不得为空")
	}
	if len(s) > MaxPathBytes {
		return CloudPath{}, E(CodeParamPathTooLong,
			"虚拟路径长度 %d 超过 %d 字节", len(s), MaxPathBytes)
	}
	if s[0] != '/' {
		return CloudPath{}, E(CodeParamInvalid, "虚拟路径必须以 / 开头: %s", s)
	}
	pieces := strings.Split(s[1:], PathSeparator)
	// 允许尾部 "/"（"/aliyun/personal/"），去掉最后一个空段。
	if n := len(pieces); n > 0 && pieces[n-1] == "" {
		pieces = pieces[:n-1]
	}
	if len(pieces) < 2 {
		return CloudPath{}, E(CodeParamInvalid,
			"虚拟路径至少需要 2 段（驱动/账号），实际 %d 段: %s", len(pieces), s)
	}
	for _, seg := range pieces {
		if seg == "" {
			return CloudPath{}, E(CodeParamInvalid, "虚拟路径含空段（连续 //）: %s", s)
		}
		if seg == "." || seg == ".." {
			return CloudPath{}, E(CodeParamInvalid, "虚拟路径含相对段 %q: %s", seg, s)
		}
	}
	p := CloudPath{Drive: pieces[0], Account: pieces[1]}
	if len(pieces) > 2 {
		p.RelPath = strings.Join(pieces[2:], PathSeparator)
	}
	if err := ValidateCloudRelPath(p.RelPath); err != nil {
		return CloudPath{}, err
	}
	if err := ValidateAccountAlias(p.Account); err != nil {
		return CloudPath{}, err
	}
	return p, nil
}

// String 返回展示用虚拟路径："/drive/account/relpath"。
func (p CloudPath) String() string {
	var b strings.Builder
	b.Grow(len(p.Drive) + len(p.Account) + len(p.RelPath) + 3)
	b.WriteByte('/')
	b.WriteString(p.Drive)
	b.WriteByte('/')
	b.WriteString(p.Account)
	if p.RelPath != "" {
		b.WriteByte('/')
		b.WriteString(p.RelPath)
	}
	return b.String()
}

// CloudString 返回发给云盘的相对路径（不做反转义，转义形态即云端名的编码形态）。
//
// 之所以不反转义：转义前后的差异只体现在**本地文件名**上（SDD §6.4 的 L1/L2 映射），
// 云端真实名由 nodes.name 承载，驱动拿到的 CloudPath.RelPath 是"云端原始名"的转义形态时，
// 调用方必须先用 UnescapePath 还原——这个选择权留在驱动，是因为部分驱动（WebDAV）
// 需要在 URL 里做二次百分号编码。
func (p CloudPath) CloudString() string { return p.RelPath }

// Segments 返回 RelPath 的段视图；账号根返回空切片。
func (p CloudPath) Segments() []string {
	if p.RelPath == "" {
		return nil
	}
	return strings.Split(p.RelPath, PathSeparator)
}

// Depth 返回 RelPath 的段数（账号根为 0）。
func (p CloudPath) Depth() int { return len(p.Segments()) }

// IsAccountRoot 判断是否为账号根（/drive/account）。
func (p CloudPath) IsAccountRoot() bool { return p.RelPath == "" }

// IsSpaceRoot 判断是否为空间根（RelPath 只有 1 段，即空间段）。
func (p CloudPath) IsSpaceRoot() bool { return p.Depth() == 1 }

// SpaceSegment 返回空间段（Segments[0]）；账号根返回空串。
func (p CloudPath) SpaceSegment() string {
	segs := p.Segments()
	if len(segs) == 0 {
		return ""
	}
	return segs[0]
}

// Base 返回最后一段；账号根返回空串。
func (p CloudPath) Base() string {
	segs := p.Segments()
	if len(segs) == 0 {
		return ""
	}
	return segs[len(segs)-1]
}

// Parent 返回父路径；账号根返回自身。
func (p CloudPath) Parent() CloudPath {
	segs := p.Segments()
	if len(segs) == 0 {
		return p
	}
	p.RelPath = strings.Join(segs[:len(segs)-1], PathSeparator)
	return p
}

// Join 返回拼接了若干段之后的新路径（调用方负责传入已转义的段）。
func (p CloudPath) Join(segs ...string) CloudPath {
	if len(segs) == 0 {
		return p
	}
	all := make([]string, 0, p.Depth()+len(segs))
	all = append(all, p.Segments()...)
	all = append(all, segs...)
	p.RelPath = strings.Join(all, PathSeparator)
	return p
}

// InSpace 返回去掉空间段后的"空间内路径"（增量设计 §6.4.1）。
func (p CloudPath) InSpace() CloudPath {
	segs := p.Segments()
	if len(segs) == 0 {
		return p
	}
	p.RelPath = strings.Join(segs[1:], PathSeparator)
	return p
}

// RootInSpace 返回同账号同空间的空间根路径（/drive/account/space）。
func (p CloudPath) RootInSpace() CloudPath {
	segs := p.Segments()
	if len(segs) == 0 {
		return p
	}
	p.RelPath = segs[0]
	return p
}

// EscapeSegment 把云盘真实文件名编码成虚拟路径的一段（SDD §6.2）。
//
// 规则（顺序不可调换，保证可逆）：
//  1. '%' 自身 → %25（必须先处理，否则无法区分"转义序列"与"原始百分号"）；
//  2. Windows 非法字符 <>:"/\|?* → %XX（hex 大写）；
//  3. 控制字符 0x00–0x1F 与 0x7F → %XX；
//  4. 段为 "." / ".." → %2E / %2E%2E；
//  5. 段尾的 '.' 与 ' ' → %2E / %20（Windows 会静默去掉，必须保住）。
//
// 与本项目早期草案的差异（已在交付报告登记）：**保留名（CON/NUL/COM1…）不在此转义**。
// 理由：改名前缀会让"云端名 ≠ 本地名"的映射扩散到所有含保留名的路径，
// 而保留名只在**本地落盘**时才是问题——因此把拒绝逻辑收敛到 ValidateLocalName，
// 在同步盘落盘前一次性拒绝并给出 PARAM_NAME_RESERVED，避免出现"能列出但打不开"的条目。
func EscapeSegment(s string) string {
	if s == "" {
		return ""
	}
	// "." 与 ".." 单独处理，避免与规则 5 的尾部点冲突。
	if s == "." {
		return "%2E"
	}
	if s == ".." {
		return "%2E%2E"
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '%':
			b.WriteString("%25")
		case ch < 0x20 || ch == 0x7F:
			writePctHex(&b, ch)
		case strings.IndexByte(illegalInEscape, ch) >= 0:
			writePctHex(&b, ch)
		default:
			b.WriteByte(ch)
		}
	}
	return escapeTrailing(b.String())
}

// escapeTrailing 把字符串末尾连续的 '.' 与 ' ' 转义为 %2E / %20。
func escapeTrailing(s string) string {
	i := len(s)
	for i > 0 && (s[i-1] == '.' || s[i-1] == ' ') {
		i--
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 3*(len(s)-i))
	b.WriteString(s[:i])
	for j := i; j < len(s); j++ {
		if s[j] == '.' {
			b.WriteString("%2E")
		} else {
			b.WriteString("%20")
		}
	}
	return b.String()
}

// writePctHex 以大写十六进制写入 %XX。
func writePctHex(b *strings.Builder, ch byte) {
	const hexDigits = "0123456789ABCDEF"
	b.WriteByte('%')
	b.WriteByte(hexDigits[ch>>4])
	b.WriteByte(hexDigits[ch&0x0F])
}

// UnescapeSegment 是 EscapeSegment 的逆运算。
//
// 严格模式：遇到不完整的 "%" 序列或非十六进制字符时报错，
// 因为这类输入只可能来自客户端拼错的路径，静默接受会掩盖缺陷（SDD §6.2）。
func UnescapeSegment(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if !strings.ContainsRune(s, '%') {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch != '%' {
			b.WriteByte(ch)
			continue
		}
		if i+2 >= len(s) {
			// 需要 i+1、i+2 两个字符，越界即非法。
			return "", E(CodeParamNameInvalid, "转义序列不完整: %q", s)
		}
		hi, ok1 := hexVal(s[i+1])
		lo, ok2 := hexVal(s[i+2])
		if !ok1 || !ok2 {
			return "", E(CodeParamNameInvalid, "非法转义序列 %q（位置 %d）", s[i:i+3], i)
		}
		b.WriteByte(hi<<4 | lo)
		i += 2
	}
	return b.String(), nil
}

// hexVal 把十六进制字符转成数值。
func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// EscapePath 对整条相对路径逐段转义（"" → ""）。
func EscapePath(rel string) string {
	if rel == "" {
		return ""
	}
	segs := strings.Split(rel, PathSeparator)
	for i, s := range segs {
		segs[i] = EscapeSegment(s)
	}
	return strings.Join(segs, PathSeparator)
}

// UnescapePath 对整条相对路径逐段反转义。
func UnescapePath(rel string) (string, error) {
	if rel == "" {
		return "", nil
	}
	segs := strings.Split(rel, PathSeparator)
	for i, s := range segs {
		v, err := UnescapeSegment(s)
		if err != nil {
			return "", err
		}
		segs[i] = v
	}
	return strings.Join(segs, PathSeparator), nil
}

// ValidateCloudRelPath 校验账号内相对路径的合法性。
//
// 拒绝：绝对路径前缀、空段、"." / ".."、超长段、超长全路径、控制字符、
// 以及非法的 "%" 转义序列（转义形态必须自洽，否则反转义时会炸在更深处）。
func ValidateCloudRelPath(p string) error {
	if p == "" {
		return nil // 账号根
	}
	if len(p) > MaxPathBytes {
		return E(CodeParamPathTooLong, "相对路径长度 %d 超过 %d 字节", len(p), MaxPathBytes)
	}
	if strings.HasPrefix(p, PathSeparator) || strings.HasPrefix(p, `\`) {
		return E(CodeParamInvalid, "相对路径不得以分隔符开头: %s", p)
	}
	for _, seg := range strings.Split(p, PathSeparator) {
		if seg == "" {
			return E(CodeParamInvalid, "相对路径含空段（连续 //）: %s", p)
		}
		if seg == "." || seg == ".." {
			return E(CodeParamInvalid, "相对路径含相对段 %q: %s", seg, p)
		}
		if len(seg) > MaxSegmentBytes {
			return E(CodeParamPathTooLong, "路径段长度 %d 超过 %d 字节: %s",
				len(seg), MaxSegmentBytes, seg)
		}
		for i := 0; i < len(seg); i++ {
			if seg[i] < 0x20 || seg[i] == 0x7F {
				return E(CodeParamNameInvalid, "路径段含控制字符: %q", seg)
			}
		}
		if _, err := UnescapeSegment(seg); err != nil {
			return err
		}
	}
	return nil
}

// ValidateAccountAlias 校验账号别名（SRS FR-16 / SDD §6.1）。
//
// 允许中文、空格、'-'、'_'、'.'；不允许 '/'、'\'、':' 与控制字符；长度 1–64 字节。
func ValidateAccountAlias(alias string) error {
	if alias == "" {
		return E(CodeParamInvalid, "账号别名不得为空")
	}
	if len(alias) > MaxAliasBytes {
		return E(CodeParamInvalid, "账号别名长度 %d 超过 %d 字节", len(alias), MaxAliasBytes)
	}
	for i := 0; i < len(alias); i++ {
		ch := alias[i]
		if ch < 0x20 || ch == 0x7F {
			return E(CodeParamNameInvalid, "账号别名含控制字符")
		}
		if ch == '/' || ch == '\\' || ch == ':' {
			return E(CodeParamNameInvalid, "账号别名不得含 %q", string(ch))
		}
	}
	return nil
}

// ValidateLocalName 校验"能否作为本地文件名落盘"（SDD §6.4 的 L3/L4 层）。
//
// 与 ValidateCloudRelPath 的分工：云端允许的字符集比 Windows 宽，
// 因此**下载/建占位前**必须单独过这一关，把冲突收敛在一处，
// 而不是等 CreateFile 失败后再回滚（那会把半个目录留在磁盘上）。
func ValidateLocalName(name string) error {
	if name == "" {
		return E(CodeParamNameInvalid, "文件名不得为空")
	}
	if len(name) > MaxSegmentBytes {
		return E(CodeParamPathTooLong, "文件名长度 %d 超过 %d 字节", len(name), MaxSegmentBytes)
	}
	if name == "." || name == ".." {
		return E(CodeParamNameInvalid, "文件名不得为 %q", name)
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if ch < 0x20 || ch == 0x7F {
			return E(CodeParamIllegalName, "文件名含控制字符: %q", name)
		}
		if strings.IndexByte(`<>:"/\|?*`, ch) >= 0 {
			return E(CodeParamIllegalName, "文件名含非法字符 %q: %s", string(ch), name)
		}
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return E(CodeParamNameInvalid, "文件名不得以点或空格结尾: %q", name)
	}
	if IsReservedName(name) {
		return E(CodeParamNameReserved, "文件名为 Windows 保留名: %s", name)
	}
	return nil
}

// IsReservedName 判断是否为 Windows 保留设备名（含带扩展名形式，如 CON.txt）。
func IsReservedName(name string) bool {
	base := name
	if idx := strings.IndexByte(base, '.'); idx >= 0 {
		base = base[:idx]
	}
	base = strings.TrimRight(base, " ")
	if base == "" {
		return false
	}
	_, ok := reservedNames[strings.ToUpper(base)]
	return ok
}

// LocalNameOf 返回云端名落盘时应使用的本地名。
//
// 策略（SDD §6.4 L1 默认值 name_map_strategy=escape）：
// 先按 EscapeSegment 转义非法字符；若结果仍落在"Windows 不接受"的形态
// （保留名 / 尾部点空格已在转义里处理），则返回错误交给上层 skip 并告警。
func LocalNameOf(cloudName string) (string, error) {
	escaped := EscapeSegment(cloudName)
	if err := ValidateLocalName(escaped); err != nil {
		return "", err
	}
	return escaped, nil
}
