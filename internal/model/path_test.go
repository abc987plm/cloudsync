package model

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// pathAlphabet 覆盖三类输入：普通字符、Windows 非法字符、需要转义的边界字符。
// 必须包含 '%'（转义前缀自身）、'.'、' '、控制字符与设备名片段。
var pathAlphabet = []string{
	"a", "b", "Z", "0", "9", "_", "-", "中", "文", "日", "한", "😀",
	"%", ".", " ", "%25", "%2E",
	"<", ">", ":", "\"", "/", "\\", "|", "?", "*",
	"\x01", "\x1f", "\x7f", "\t", "\n",
	"CON", "NUL", "COM1", "LPT9", "aux",
}

// randomSegment 生成一个随机段（长度 1~8），可能包含任意边界字符。
func randomSegment(r *rand.Rand) string {
	n := 1 + r.Intn(8)
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(pathAlphabet[r.Intn(len(pathAlphabet))])
	}
	return b.String()
}

// TestEscapeSegmentRoundTripRandom 对应 T-02 验收点③：1000 组随机段必须
// Escape→Unescape 完全幂等（含 '%'、控制字符、尾部点空格、保留名）。
func TestEscapeSegmentRoundTripRandom(t *testing.T) {
	r := rand.New(rand.NewSource(20240601))
	for i := 0; i < 1000; i++ {
		orig := randomSegment(r)
		esc := EscapeSegment(orig)
		back, err := UnescapeSegment(esc)
		if err != nil {
			t.Fatalf("第 %d 组 UnescapeSegment(%q → %q) 失败: %v", i, orig, esc, err)
		}
		if back != orig {
			t.Fatalf("第 %d 组往返不一致: %q → %q → %q", i, orig, esc, back)
		}
		// 转义结果自身不得包含分隔符与非法字符，否则拼进路径会断。
		if strings.Contains(esc, PathSeparator) {
			t.Fatalf("第 %d 组转义结果含分隔符: %q → %q", i, orig, esc)
		}
		for k := 0; k < len(esc); k++ {
			if strings.IndexByte(illegalInEscape, esc[k]) >= 0 {
				t.Fatalf("第 %d 组转义结果仍含非法字符 %q: %q", i, string(esc[k]), esc)
			}
			if esc[k] < 0x20 || esc[k] == 0x7F {
				t.Fatalf("第 %d 组转义结果仍含控制字符: %q", i, esc)
			}
		}
	}
}

// TestEscapeSegmentRoundTripMultiSegment 随机多段路径的整体往返。
func TestEscapeSegmentRoundTripMultiSegment(t *testing.T) {
	r := rand.New(rand.NewSource(20240602))
	for i := 0; i < 300; i++ {
		depth := 1 + r.Intn(5)
		segs := make([]string, depth)
		for j := range segs {
			segs[j] = randomSegment(r)
		}
		orig := strings.Join(segs, PathSeparator)
		esc := EscapePath(orig)
		back, err := UnescapePath(esc)
		if err != nil {
			t.Fatalf("第 %d 组整路径往返失败: %q → %q: %v", i, orig, esc, err)
		}
		if back != orig {
			t.Fatalf("第 %d 组整路径不一致: %q → %q → %q", i, orig, esc, back)
		}
	}
}

// TestEscapeSegmentManualCases 手工边界字符串（比随机更精准）。
func TestEscapeSegmentManualCases(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{".", "%2E"},
		{"..", "%2E%2E"},
		{"a", "a"},
		{"a.txt", "a.txt"},
		{"a:b.txt", "a%3Ab.txt"},
		{"a<b>c", "a%3Cb%3Ec"},
		{"a|b", "a%7Cb"},
		{"a?b", "a%3Fb"},
		{"a*b", "a%2Ab"},
		{`a\b`, "a%5Cb"},
		{`a"b`, "a%22b"},
		{"100%", "100%25"},
		{"%41", "%2541"}, // 原始的 "%41" 不能再被解释为 'A'
		{"a.", "a%2E"},
		{"a ", "a%20"},
		{"a. . ", "a%2E%20%2E%20"},
		{"中文名.docx", "中文名.docx"},
		{"CON", "CON"},         // 保留名不在转义层改名（见 Deviation D-01）
		{"CON.txt", "CON.txt"}, // 同上
		{"\x01x", "%01x"},
		{"\x7f", "%7F"},
	}
	for _, c := range cases {
		if got := EscapeSegment(c.in); got != c.want {
			t.Fatalf("EscapeSegment(%q) = %q，期望 %q", c.in, got, c.want)
		}
		back, err := UnescapeSegment(c.want)
		if err != nil {
			t.Fatalf("UnescapeSegment(%q) 失败: %v", c.want, err)
		}
		if back != c.in {
			t.Fatalf("UnescapeSegment(%q) = %q，期望 %q", c.want, back, c.in)
		}
	}
}

// TestUnescapeSegmentErrors 严格模式：残缺/非法转义必须报错而不是静默放过。
func TestUnescapeSegmentErrors(t *testing.T) {
	bad := []string{"%", "%4", "%zz", "a%", "a%4", "%G0", "%%20"}
	for _, s := range bad {
		if _, err := UnescapeSegment(s); err == nil {
			t.Fatalf("UnescapeSegment(%q) 应报错", s)
		} else if got := CodeOf(err); got != CodeParamNameInvalid {
			t.Fatalf("UnescapeSegment(%q) 错误码 = %s，期望 %s", s, got, CodeParamNameInvalid)
		}
	}
	// 小写十六进制必须接受（宽容读，严格写）。
	if v, err := UnescapeSegment("%2e"); err != nil || v != "." {
		t.Fatalf("小写转义应接受: %q %v", v, err)
	}
}

// TestParseCloudPath 覆盖三段式解析的成功与失败分支。
func TestParseCloudPath(t *testing.T) {
	ok := []struct {
		in   string
		want CloudPath
	}{
		{"/aliyun/personal", CloudPath{Drive: "aliyun", Account: "personal"}},
		{"/aliyun/personal/", CloudPath{Drive: "aliyun", Account: "personal"}},
		{"/aliyun/personal/a.txt", CloudPath{Drive: "aliyun", Account: "personal", RelPath: "a.txt"}},
		{"/189pc/工作 账号/个人盘/x", CloudPath{Drive: "189pc", Account: "工作 账号", RelPath: "个人盘/x"}},
		{"/mock/u1/a%3Ab", CloudPath{Drive: "mock", Account: "u1", RelPath: "a%3Ab"}},
	}
	for _, c := range ok {
		got, err := ParseCloudPath(c.in)
		if err != nil {
			t.Fatalf("ParseCloudPath(%q) 失败: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("ParseCloudPath(%q) = %+v，期望 %+v", c.in, got, c.want)
		}
		if s := got.String(); s != strings.TrimSuffix(c.in, "/") {
			t.Fatalf("String() 往返失败: %q → %q", c.in, s)
		}
	}

	bad := []struct {
		in   string
		code Code
	}{
		{"", CodeParamInvalid},
		{"aliyun/personal", CodeParamInvalid},
		{"/aliyun", CodeParamInvalid},
		{"/", CodeParamInvalid},
		{"/aliyun//a", CodeParamInvalid},
		{"/aliyun/personal/../etc", CodeParamInvalid},
		{"/aliyun/personal/./a", CodeParamInvalid},
		{"/aliyun/bad:alias/a", CodeParamNameInvalid},
		{"/aliyun/personal/" + strings.Repeat("x", MaxSegmentBytes+1), CodeParamPathTooLong},
		{"/aliyun/personal/a%zz", CodeParamNameInvalid},
	}
	for _, c := range bad {
		if _, err := ParseCloudPath(c.in); err == nil {
			t.Fatalf("ParseCloudPath(%q) 应报错", c.in)
		} else if got := CodeOf(err); got != c.code {
			t.Fatalf("ParseCloudPath(%q) 错误码 = %s，期望 %s", c.in, got, c.code)
		}
	}
}

// TestCloudPathNav 覆盖路径拼接/父级/空间根等导航方法。
func TestCloudPathNav(t *testing.T) {
	p := CloudPath{Drive: "aliyun", Account: "personal", RelPath: "个人盘/a/b.txt"}
	if got := p.Depth(); got != 3 {
		t.Fatalf("Depth = %d，期望 3", got)
	}
	if got := p.Base(); got != "b.txt" {
		t.Fatalf("Base = %q", got)
	}
	if got := p.SpaceSegment(); got != "个人盘" {
		t.Fatalf("SpaceSegment = %q", got)
	}
	if got := p.InSpace().RelPath; got != "a/b.txt" {
		t.Fatalf("InSpace 应剥掉空间段，实际 %q", got)
	}
	if got := p.RootInSpace().RelPath; got != "个人盘" || !p.RootInSpace().IsSpaceRoot() {
		t.Fatalf("RootInSpace = %q，应为空间根 个人盘", got)
	}
	if p.IsAccountRoot() || p.IsSpaceRoot() {
		t.Fatal("三段路径不应是根")
	}
	parent := p.Parent()
	if parent.RelPath != "个人盘/a" {
		t.Fatalf("Parent = %q", parent.RelPath)
	}
	if parent.Parent().Parent().RelPath != "" {
		t.Fatalf("三层父级应回到账号根，实际 %q", parent.Parent().Parent().RelPath)
	}
	if got := p.Join("c", "d.txt"); got.RelPath != "个人盘/a/b.txt/c/d.txt" {
		t.Fatalf("Join = %q", got.RelPath)
	}
	root := CloudPath{Drive: "mock", Account: "u1"}
	if !root.IsAccountRoot() {
		t.Fatal("空 RelPath 应为账号根")
	}
	if root.Base() != "" {
		t.Fatalf("账号根的 Base 应为空串（RelPath 为空），实际 %q", root.Base())
	}
	want := []string{"个人盘", "a", "b.txt"}
	if got := p.Segments(); len(got) != len(want) {
		t.Fatalf("Segments 长度 %d", len(got))
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("Segments[%d] = %q，期望 %q", i, got[i], want[i])
			}
		}
	}
}

// TestValidateCloudRelPath 覆盖相对路径校验的拒绝分支。
func TestValidateCloudRelPath(t *testing.T) {
	ok := []string{"", "a", "a/b", "a/b/c.txt", "个人盘/文档/报告.docx", "a%3Ab/c"}
	for _, s := range ok {
		if err := ValidateCloudRelPath(s); err != nil {
			t.Fatalf("ValidateCloudRelPath(%q) 应通过: %v", s, err)
		}
	}
	bad := []struct {
		in   string
		code Code
	}{
		{"/a", CodeParamInvalid},
		{`\a`, CodeParamInvalid},
		{"a//b", CodeParamInvalid},
		{"a/./b", CodeParamInvalid},
		{"../a", CodeParamInvalid},
		{"a/..", CodeParamInvalid},
		{"a/\x01", CodeParamNameInvalid},
		{"a%", CodeParamNameInvalid},
		{"a%zz", CodeParamNameInvalid},
		{strings.Repeat("a", MaxSegmentBytes+1), CodeParamPathTooLong},
	}
	for _, c := range bad {
		if err := ValidateCloudRelPath(c.in); err == nil {
			t.Fatalf("ValidateCloudRelPath(%q) 应报错", c.in)
		} else if got := CodeOf(err); got != c.code {
			t.Fatalf("ValidateCloudRelPath(%q) 错误码 = %s，期望 %s", c.in, got, c.code)
		}
	}
	// 全路径超长（多段拼起来超过 4096）。
	long := strings.Repeat("abcdefgh/", MaxPathBytes/9+10)
	if err := ValidateCloudRelPath(long); CodeOf(err) != CodeParamPathTooLong {
		t.Fatalf("超长路径应报 PARAM_PATH_TOO_LONG，实际 %v", err)
	}
}

// TestValidateAccountAlias 覆盖别名规则。
func TestValidateAccountAlias(t *testing.T) {
	ok := []string{"personal", "工作 账号", "a-b_c.d", strings.Repeat("x", MaxAliasBytes)}
	for _, s := range ok {
		if err := ValidateAccountAlias(s); err != nil {
			t.Fatalf("ValidateAccountAlias(%q) 应通过: %v", s, err)
		}
	}
	bad := []string{"", strings.Repeat("x", MaxAliasBytes+1), "a/b", `a\b`, "a:b", "a\x01b"}
	for _, s := range bad {
		if err := ValidateAccountAlias(s); err == nil {
			t.Fatalf("ValidateAccountAlias(%q) 应报错", s)
		}
	}
}

// TestValidateLocalName 覆盖"能否落盘为本地文件名"的判定（Deviation D-01 的收敛点）。
func TestValidateLocalName(t *testing.T) {
	ok := []string{"a.txt", "中文名.docx", "a%3Ab.txt", "CONSOLE", "aux2.log"}
	for _, s := range ok {
		if err := ValidateLocalName(s); err != nil {
			t.Fatalf("ValidateLocalName(%q) 应通过: %v", s, err)
		}
	}
	bad := []struct {
		in   string
		code Code
	}{
		{"", CodeParamNameInvalid},
		{".", CodeParamNameInvalid},
		{"..", CodeParamNameInvalid},
		{"a:b", CodeParamIllegalName},
		{"a<b", CodeParamIllegalName},
		{`a\b`, CodeParamIllegalName},
		{"a|b", CodeParamIllegalName},
		{"a?b", CodeParamIllegalName},
		{"a*b", CodeParamIllegalName},
		{"a\"b", CodeParamIllegalName},
		{"a/b", CodeParamIllegalName},
		{"a\x01", CodeParamIllegalName},
		{"a.", CodeParamNameInvalid},
		{"a ", CodeParamNameInvalid},
		{"CON", CodeParamNameReserved},
		{"con.txt", CodeParamNameReserved},
		{"NUL", CodeParamNameReserved},
		{"COM1.log", CodeParamNameReserved},
		{"LPT9", CodeParamNameReserved},
		{strings.Repeat("a", MaxSegmentBytes+1), CodeParamPathTooLong},
	}
	for _, c := range bad {
		if err := ValidateLocalName(c.in); err == nil {
			t.Fatalf("ValidateLocalName(%q) 应报错", c.in)
		} else if got := CodeOf(err); got != c.code {
			t.Fatalf("ValidateLocalName(%q) 错误码 = %s，期望 %s", c.in, got, c.code)
		}
	}
}

// TestIsReservedName 覆盖保留名判定（含带扩展名与尾随空格）。
func TestIsReservedName(t *testing.T) {
	reserved := []string{"CON", "con", "Con", "CON.txt", "con.tar.gz", "NUL", "PRN", "AUX",
		"COM1", "COM9", "LPT1", "LPT9", "con ", "CLOCK$"}
	for _, s := range reserved {
		if !IsReservedName(s) {
			t.Fatalf("IsReservedName(%q) 应为 true", s)
		}
	}
	notReserved := []string{"", " ", "CONSOLE", "COM0", "COM10", "LPT0", "aux2", "a.con", "nula"}
	for _, s := range notReserved {
		if IsReservedName(s) {
			t.Fatalf("IsReservedName(%q) 应为 false", s)
		}
	}
}

// TestLocalNameOf 断言"转义后仍不可落盘"的情形被显式拒绝（而不是静默改名）。
func TestLocalNameOf(t *testing.T) {
	okCases := []struct{ in, want string }{
		{"a.txt", "a.txt"},
		{"a:b.txt", "a%3Ab.txt"},
		{"a.", "a%2E"},
		{"中文名.docx", "中文名.docx"},
	}
	for _, c := range okCases {
		got, err := LocalNameOf(c.in)
		if err != nil {
			t.Fatalf("LocalNameOf(%q) 失败: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("LocalNameOf(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
	if _, err := LocalNameOf("CON"); CodeOf(err) != CodeParamNameReserved {
		t.Fatalf("保留名应报 PARAM_NAME_RESERVED，实际 %v", err)
	}
}

// TestParseCloudPathFuzzLike 用 200 条随机拼装路径验证解析/格式化互逆。
func TestParseCloudPathFuzzLike(t *testing.T) {
	r := rand.New(rand.NewSource(20240603))
	for i := 0; i < 200; i++ {
		drive := fmt.Sprintf("drv%d", r.Intn(10))
		account := fmt.Sprintf("acc%d", r.Intn(10))
		depth := r.Intn(4)
		segs := make([]string, depth)
		for j := range segs {
			segs[j] = EscapeSegment(randomSegment(r))
		}
		rel := strings.Join(segs, PathSeparator)
		in := "/" + drive + "/" + account
		if rel != "" {
			in += "/" + rel
		}
		p, err := ParseCloudPath(in)
		if err != nil {
			t.Fatalf("第 %d 条解析失败 %q: %v", i, in, err)
		}
		if p.String() != in {
			t.Fatalf("第 %d 条往返失败: %q → %q", i, in, p.String())
		}
		back, err := UnescapePath(p.RelPath)
		if err != nil {
			t.Fatalf("第 %d 条反转义失败: %v", i, err)
		}
		if depth == 0 && back != "" {
			t.Fatalf("第 %d 条空路径应得到空反转义: %q", i, back)
		}
	}
}
