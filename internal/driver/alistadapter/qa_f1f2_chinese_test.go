// SPDX-License-Identifier: AGPL-3.0-or-later
// QA 第二轮聚焦复验 F1/F2：中文规则的顺序矩阵 + errorMessage 前缀去重行为面。
//
// 与工程师 c500e96 的用例差异：
//   - 全部自造文案，不复用 TestChineseNetRulesOrdering 的条目；
//   - 每条规则都断言「错误码 + Decide 裁决」两件事（码对了但策略错了等于没修）；
//   - 专门挑刺「DNS 症状词 + 文件语义」的混合文案，量化误判代价。
package alistadapter

import (
	"errors"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/transport"
)

// TestQAF1OrderingMatrix 顺序矩阵：认证侧「超时」与网络侧「超时」必须分得开。
func TestQAF1OrderingMatrix(t *testing.T) {
	cases := []struct {
		name   string
		msg    string
		want   model.Code
		policy transport.Policy
	}{
		{"会话超时→凭证过期", "会话超时，请重新登录", model.CodeAuthExpired, transport.PolicyAccountStop},
		{"登录超时→凭证过期", "登录超时，请稍后重试", model.CodeAuthExpired, transport.PolicyAccountStop},
		{"连接超时→可退避", "连接超时，请稍后重试", model.CodeNetTimeout, transport.PolicyBackoff},
		{"操作超时→可退避", "操作超时（timeout 30s）", model.CodeNetTimeout, transport.PolicyBackoff},
		{"请求超时→可退避", "云端请求超时", model.CodeNetTimeout, transport.PolicyBackoff},
		{"网络超时→可退避", "网络超时，上传失败", model.CodeNetTimeout, transport.PolicyBackoff},
		{"响应超时→可退避", "响应超时", model.CodeNetTimeout, transport.PolicyBackoff},

		{"验证码已超时→CAPTCHA", "验证码已超时，请稍后重试", model.CodeAuthCaptchaRequired, transport.PolicyAccountStop},
		{"验证码+连接超时→CAPTCHA", "验证码错误；连接超时", model.CodeAuthCaptchaRequired, transport.PolicyAccountStop},

		{"找不到云端主机→DNS", "找不到云端主机: no such host", model.CodeNetDNS, transport.PolicyBackoff},
		{"找不到主机→DNS", "找不到主机", model.CodeNetDNS, transport.PolicyBackoff},
		{"找不到域名→DNS", "找不到域名 x.mini189.cn", model.CodeNetDNS, transport.PolicyBackoff},
		{"找不到网络→DNS", "找不到网络路径", model.CodeNetDNS, transport.PolicyBackoff},
		{"找不到文件→未找到", "找不到文件: /a/b.pdf", model.CodeCloudNotFound, transport.PolicyFail},
		{"not exist→未找到", "云端路径不存在: not exist", model.CodeCloudNotFound, transport.PolicyFail},
		{"找不到+版权限制→版权码", "找不到下载链接：由于版权限制", model.CodePermCopyrightLimited, transport.PolicyFail},

		{"版权限制+连接超时→版权码", "版权限制，连接超时", model.CodePermCopyrightLimited, transport.PolicyFail},
		{"空间不足→配额", "空间不足，请稍后重试", model.CodeParamQuotaExceeded, transport.PolicyFail},
		{"文件已存在→冲突", "文件已存在", model.CodeCloudConflict, transport.PolicyFail},
		{"请求过于频繁→限流", "请求过于频繁，操作超时", model.CodeLimitRate429, transport.PolicyAccountStop},

		{"连接被重置→RESET", "连接被重置", model.CodeNetReset, transport.PolicyBackoff},
		{"连接已重置→RESET", "对端连接已重置", model.CodeNetReset, transport.PolicyBackoff},
		{"连接被拒绝→RESET", "连接被拒绝", model.CodeNetReset, transport.PolicyBackoff},
		{"域名解析失败→DNS", "域名解析失败", model.CodeNetDNS, transport.PolicyBackoff},
		{"无法解析域名→DNS", "无法解析域名 x.mini189.cn", model.CodeNetDNS, transport.PolicyBackoff},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := mapError("Upload", errors.New(c.msg))
			if got := model.CodeOf(err); got != c.want {
				t.Fatalf("code = %s，期望 %s（原文: %s）", got, c.want, c.msg)
			}
			if d := transport.Decide(err, 1); d.Policy != c.policy {
				t.Fatalf("裁决 = %s，期望 %s（code=%s，原文: %s）",
					d.Policy, c.policy, d.Code, c.msg)
			}
		})
	}
}

// TestQAF1NotFoundServerFileMixed DNS 症状词 + 文件语义的混合文案（挑刺项）。
//
// TestQAF1NotFoundServerFileMixed 「DNS 症状词 + 文件语义」混合文案（第二轮挑刺项）。
//
// 历史：c500e96 收了裸「找不到服务器/找不到网络」→ 这两句被判 NET_DNS（码错 + 多耗
// 7.5s 退避）。cfd7477 收回这两条后，本用例改为**正向锁点**：混读文案必须落
// CLOUD_NOT_FOUND；一旦有人把裸短语加回去，这里立刻变红。
func TestQAF1NotFoundServerFileMixed(t *testing.T) {
	// 真·文件不存在（含"服务器/网络位置"字样）：必须是未找到，不得判 DNS。
	for _, m := range []string{
		"找不到服务器上的文件: qa.pdf",
		"找不到服务器上的文件",
		"找不到网络位置的该项目",
	} {
		err := mapError("Upload", errors.New(m))
		if got := model.CodeOf(err); got != model.CodeCloudNotFound {
			t.Errorf("混合文案 %q 应判 CLOUD_NOT_FOUND，实际 %s（policy=%s）",
				m, got, transport.Decide(err, 1).Policy)
		}
		if d := transport.Decide(err, 1); d.Policy != transport.PolicyFail {
			t.Errorf("混合文案 %q 不应重试，实际 %s", m, d.Policy)
		}
	}

	// 网络不可达（短语限定完整、不与"某路径下的文件不存在"混读）：仍须 NET_DNS。
	for _, m := range []string{
		"找不到网络路径",
		"无法连接服务器",
		"服务器无响应",
	} {
		if got := model.CodeOf(mapError("Upload", errors.New(m))); got != model.CodeNetDNS {
			t.Errorf("%q 应判 NET_DNS，实际 %s", m, got)
		}
	}

	// 对照：语义等价的本地缺失说法（含"文件"字样）落到未找到。
	if got := model.CodeOf(mapError("Upload", errors.New("找不到文件: qa.pdf"))); got != model.CodeCloudNotFound {
		t.Fatalf("「找不到文件」应为 CLOUD_NOT_FOUND，实际 %s", got)
	}

	// 已知残留（子串匹配不做词法切分，工程师已报备、待 lead 裁定）：
	// 「找不到网络路径上的文件」仍命中「找不到网络路径」→ NET_DNS。
	// 这里只记录不判红，避免拦下已裁定"可接受"的取舍；一旦收紧请改成断言 CLOUD_NOT_FOUND。
	if got := model.CodeOf(mapError("Upload", errors.New("找不到网络路径上的文件: a.pdf"))); got != model.CodeNetDNS {
		t.Logf("残留已变化：`找不到网络路径上的文件` → %s（现已非 NET_DNS）", got)
	} else {
		t.Logf("残留确认：`找不到网络路径上的文件` → NET_DNS（有界退避 5 次后 failed）")
	}

	// 正向锁点（docs 里"业务码先于症状词"的不变式）：`无法连接服务器 / 服务器无响应`
	// 已下移到中文症状词段、排在业务码「已存在」之后，故冲突语义必须被保住。
	// 一旦有人把这两条 DNS 规则挪回「已存在」之前，这里立刻变红（主理人授权的跨人改测试）。
	if got := model.CodeOf(mapError("Upload", errors.New("文件已存在；服务器无响应"))); got != model.CodeCloudConflict {
		t.Errorf("`文件已存在；服务器无响应` → %s，期望 CLOUD_CONFLICT（DNS 症状词必须在业务码之后）", got)
	}
	if d := transport.Decide(mapError("Upload", errors.New("文件已存在；服务器无响应")), 1); d.Policy != transport.PolicyFail {
		t.Errorf("`文件已存在；服务器无响应` 裁决 = %s，期望 PolicyFail", d.Policy)
	}
}

// TestQAF2ErrorMessage 前缀去重行为面。
func TestQAF2ErrorMessage(t *testing.T) {
	cases := []struct {
		name, op, text, want string
	}{
		{"已带同名前缀→不再叠加", "Upload", "Upload: code: S3ClientException ,msg: timed out", "Upload: code: S3ClientException ,msg: timed out"},
		{"前缀大小写不同也去重", "Upload", "upload: code: X", "upload: code: X"},
		{"Uploads 不是 Upload:→仍加前缀", "Upload", "Uploads failed", "Upload: Uploads failed"},
		{"前缀后不是冒号→仍加前缀", "Upload", "UploadX: code: Y", "Upload: UploadX: code: Y"},
		{"文本恰等于 op 且无冒号→仍加前缀", "Upload", "Upload", "Upload: Upload"},
		{"op 为空→不加 \": \"", "", "连接超时", "连接超时"},
		{"op 为空且文本为空串", "", "", ""},
		{"普通文本→加前缀", "List", "连接超时", "List: 连接超时"},
		{"op 出现在中段→仍加前缀", "Put", "retry Put: again", "Put: retry Put: again"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := errorMessage(c.op, errors.New(c.text)); got != c.want {
				t.Fatalf("errorMessage(%q,%q) = %q，期望 %q", c.op, c.text, got, c.want)
			}
			if strings.Contains(c.want, ": :") {
				t.Fatalf("出现空 op 拼接")
			}
		})
	}

	// 线上原文经 mapError 后不得再有双前缀，且原文完整保留。
	ae, _ := model.AsAppError(mapError("Upload", errors.New(s3TimeoutText)))
	if ae == nil {
		t.Fatalf("应为 AppError")
	}
	if strings.Contains(ae.Error(), "Upload: Upload:") {
		t.Fatalf("仍有双前缀: %s", ae.Error())
	}
	if !strings.Contains(ae.Error(), "gdtelecom-gdgzch-fj-person.shusheng1.mini189.cn:80 timed out") {
		t.Fatalf("原文被截断: %s", ae.Error())
	}
}

// TestQAF2DedupDoesNotChangeCode 去重只动文案，不动任何错误码判定。
func TestQAF2DedupDoesNotChangeCode(t *testing.T) {
	texts := []string{
		s3TimeoutText,
		"Upload: 会话超时，请重新登录",
		"Upload: connection reset by peer",
		"Upload: no such host",
		"Upload: 找不到服务器上的文件",
		"Upload: unknown biz code",
		"上传失败：连接超时，请重试",
	}
	for _, s := range texts {
		// 同一文本，op 有无不影响码。
		c1 := model.CodeOf(mapError("Upload", errors.New(s)))
		c2 := model.CodeOf(mapError("", errors.New(s)))
		c3 := model.CodeOf(mapError("Put", errors.New(s)))
		if c1 != c2 || c1 != c3 {
			t.Errorf("op 影响判定：%q → %s / %s / %s", s, c1, c2, c3)
		}
		// 去掉上游自带前缀后，码必须一致（证明前缀对判定无贡献）。
		stripped := strings.TrimPrefix(s, "Upload: ")
		if c4 := model.CodeOf(mapError("Upload", errors.New(stripped))); c4 != c1 {
			t.Errorf("前缀影响判定：%q → %s（剥前缀后 %s）", s, c1, c4)
		}
	}
}
