// SPDX-License-Identifier: AGPL-3.0-or-later
// 网络类错误串 → NET_* 的映射契约（P0：天翼 189pc 直传超时被当成 unmapped 终态失败）。
package alistadapter

import (
	"errors"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/transport"
)

// s3TimeoutText 是 2026-12-07 线上 transfer_tasks.error_detail 的真实原文
// （任务 681b0c55-1e30-45f7-a908-db6b0f836883；天翼侧 S3 客户端连存储节点超时）。
const s3TimeoutText = `Upload: code: S3ClientException ,msg: sessionKey=5be0b771-4a3c-4a3c-9f3f-0a0e0a0e0a0e,` +
	`Unable to execute HTTP request: Connect to gdtelecom-gdgzch-fj-person.shusheng1.mini189.cn:80 timed out,` +
	`requestId=4e8727f7-0b7a-4c2a-9c67-2a1f0f0f0f0f`

// TestMapErrorNetworkTexts 网络症状词的表驱动映射（不命中即落 unmapped → 终态失败）。
func TestMapErrorNetworkTexts(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want model.Code
	}{
		{"线上原文S3直传超时", s3TimeoutText, model.CodeNetTimeout},
		// 2026-12-10：原文可能只报前缀 + "failed"/无 "timed out"（服务端 S3 客户端
		// 转述的形态不止一种）——"Unable to execute HTTP request" 单列一条兜住。
		{"S3直传无timed out片段", `code: S3ClientException ,msg: Unable to execute HTTP request: Connect to node.mini189.cn:80 failed`, model.CodeNetTimeout},
		// 前缀只是"传输失败"的固定壳，不表示方向：混有更具体症状词时必须由具体词判。
		// 旧的排序把前缀放在 connection reset 之前，会把下面这条吸成 NET_TIMEOUT。
		{"S3直传前缀+connection reset", `code: S3ClientException ,msg: Unable to execute HTTP request: read tcp 10.0.0.1:443: connection reset by peer`, model.CodeNetReset},
		{"S3直传前缀+timed out", `code: S3ClientException ,msg: Unable to execute HTTP request: Connect to node.mini189.cn:80 timed out`, model.CodeNetTimeout},
		{"S3直传只有前缀无具体症状", `Upload: code: S3ClientException ,msg: Unable to execute HTTP request, requestId=abc`, model.CodeNetTimeout},
		{"连接超时短文案", "Connect to storage.example:80 timed out", model.CodeNetTimeout},
		{"timeout", "net/http: request canceled (Client.Timeout exceeded while awaiting headers)", model.CodeNetTimeout},
		{"i/o timeout", "dial tcp 10.0.0.1:443: i/o timeout", model.CodeNetTimeout},
		{"tls handshake timeout", "net/http: TLS handshake timeout", model.CodeNetTimeout},
		{"connection reset", "read tcp 10.0.0.1:443: connection reset by peer", model.CodeNetReset},
		{"connection refused", "dial tcp 127.0.0.1:80: connect: connection refused", model.CodeNetReset},
		{"broken pipe", "write tcp 10.0.0.1:443: write: broken pipe", model.CodeNetReset},
		{"unexpected eof", "unexpected EOF", model.CodeNetReset},
		{"DNS 解析失败", "dial tcp: lookup gdtelecom.mini189.cn: no such host", model.CodeNetDNS},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ae, ok := model.AsAppError(mapError("Upload", errors.New(c.msg)))
			if !ok || ae == nil {
				t.Fatalf("应映射为 AppError, 得到 %v", ae)
			}
			if ae.Code != c.want {
				t.Errorf("code = %s, 期望 %s（原文: %s）", ae.Code, c.want, c.msg)
			}
			// 原文必须保留（诊断不能丢）。
			if !strings.Contains(ae.Error(), strings.TrimSpace(strings.SplitN(c.msg, ":", 2)[0])) {
				t.Errorf("映射后应保留原文: %s", ae.Error())
			}
		})
	}
}

// TestNetPrefixRuleIsLastSymptom 顺序不变式：
// "unable to execute http request" 只是 S3 转述的固定前缀、不含故障方向，
// 必须排在所有具体症状词**之后**且位于 bizRules 末尾——否则
// "…: connection reset by peer" 会被它吸成 NET_TIMEOUT（同为 Backoff，
// 但诊断文案指错方向，排障结论会从"连接被重置"漂成"网络超时"）。
func TestNetPrefixRuleIsLastSymptom(t *testing.T) {
	idx := func(sub string) int {
		for i, r := range bizRules {
			if r.substr == sub {
				return i
			}
		}
		return -1
	}
	prefix := idx("unable to execute http request")
	if prefix < 0 {
		t.Fatal("缺少规则 \"unable to execute http request\"（无具体症状的 S3 直传失败会落 unmapped 终态）")
	}
	for _, sub := range []string{
		"timed out", "i/o timeout", "tls handshake timeout", "timeout",
		"connection reset", "connection refused", "broken pipe", "unexpected eof",
		"no such host",
	} {
		i := idx(sub)
		if i < 0 {
			t.Fatalf("缺少具体症状规则 %q", sub)
		}
		if i > prefix {
			t.Errorf("规则 %q（index %d）必须排在前缀兜底 %q（index %d）之前",
				sub, i, "unable to execute http request", prefix)
		}
	}
	if want := len(bizRules) - 1; prefix != want {
		t.Errorf("前缀兜底规则应在 bizRules 末尾（index %d，末尾 %d）：放在中间会抢走后续更具体的症状词", prefix, want)
	}
}

// TestNetRulesDoNotStealBusinessRules 回归：网络词组不得抢走既有业务码。
//
// 锁两个方向：
//   - 纯业务文本不被网络规则误判（"已存在"/"not exist"/"找不到" 与
//     "no such host"/"connection reset" 无包含关系）；
//   - 业务文本里**顺带**出现网络词时，更具体、更可操作的业务码优先
//     （表里业务码规则在 NET_* 规则之前）。
func TestNetRulesDoNotStealBusinessRules(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want model.Code
	}{
		{"会话失效", "InvalidSessionKey: SessionKey已失效", model.CodeAuthExpired},
		{"IP绑定", "check ip error - curIp=1.1.1.1, cookiesIp=2.2.2.2", model.CodeAuthInvalidGrant},
		{"版权限制", "由于版权限制，该文件暂时无法下载", model.CodePermCopyrightLimited},
		{"版权限制顺带超时词", "由于版权限制，该文件暂时无法下载 (timeout)", model.CodePermCopyrightLimited},
		{"已存在", "文件已存在", model.CodeCloudConflict},
		{"already exists", "object already exists", model.CodeCloudConflict},
		{"未找到", "云端路径不存在: not exist", model.CodeCloudNotFound},
		{"限流", "Too Many Requests", model.CodeLimitRate429},
		// QA 复验回归：中文宽泛词「找不到」仍须覆盖"云端真的没这个文件"，
		// 不得被新加的「找不到主机/域名/服务器/网络」抢走；也不是网络症状。
		{"找不到文件", "找不到文件: a.pdf", model.CodeCloudNotFound},
		{"空间不足", "空间不足，配额已用尽", model.CodeParamQuotaExceeded},
		{"验证码", "需要输入验证码", model.CodeAuthCaptchaRequired},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := model.CodeOf(mapError("Upload", errors.New(c.msg))); got != c.want {
				t.Errorf("code = %s, 期望 %s（原文: %s）", got, c.want, c.msg)
			}
		})
	}

	// 反向：DNS 失败文本（含 "no such host"）不得被 "not exist" 抢成未找到。
	if got := model.CodeOf(mapError("Upload", errors.New(
		"dial tcp: lookup x.mini189.cn: no such host"))); got != model.CodeNetDNS {
		t.Errorf("no such host 应映射 NET_DNS，实际 %s", got)
	}
	// 方向性断言：兜底 unmapped 不许把网络文本吞掉（否则等于回到终态失败）。
	if got := model.CodeOf(mapError("Upload", errors.New(s3TimeoutText))); got == model.CodeCloudBusinessUnmapped {
		t.Errorf("网络超时不得落 CLOUD_BUSINESS_UNMAPPED")
	}
}

// TestAdapterUploadTimeoutChainsToBackoff 链路用例（锁调用点，不只测纯函数）：
//
//	alist 驱动 Put 返回超时文本 → Adapter.Upload → mapError → NET_TIMEOUT
//	→ transport.Decide → PolicyBackoff（可退避，而不是终态失败）。
//
// 只改 mapError 而把 adapter.Upload 的调用点改回旧逻辑时，本用例必须变红。
func TestAdapterUploadTimeoutChainsToBackoff(t *testing.T) {
	fake := newFakeDriver()
	fake.errOn["Put"] = errors.New(s3TimeoutText)
	a := newAdapterWith(t, fake)

	payload := []byte("payload")
	sess := driver.UploadSession{
		Path: cpath("docs/a.pdf"),
		Size: int64(len(payload)),
		Plan: model.Plan{Mode: model.PlanSingleShot},
	}
	_, err := a.Upload(t.Context(), sess, &fakeReaderAt{data: payload})
	if err == nil {
		t.Fatalf("Put 注入超时后 Upload 应失败")
	}
	ae, ok := model.AsAppError(err)
	if !ok || ae == nil {
		t.Fatalf("Upload 错误应是 AppError, 得到 %v", err)
	}
	if ae.Code != model.CodeNetTimeout {
		t.Fatalf("Upload 超时映射 code = %s, 期望 %s", ae.Code, model.CodeNetTimeout)
	}
	if !strings.Contains(ae.Error(), "minii189.cn") && !strings.Contains(ae.Error(), "mini189.cn") {
		t.Errorf("错误原文应透出存储节点信息: %s", ae.Error())
	}
	d := transport.Decide(err, 1)
	if d.Policy != transport.PolicyBackoff {
		t.Fatalf("NET_TIMEOUT 的裁决应为 PolicyBackoff，实际 %s（code=%s）", d.Policy, d.Code)
	}
	if d.Code != model.CodeNetTimeout {
		t.Errorf("裁决回带的错误码 = %s, 期望 %s", d.Code, model.CodeNetTimeout)
	}
}

// TestMapErrorChineseNetworkTexts 中文网络症状词（QA 复验 P1）：
// 中文文案此前一条规则都没有，全部落 CLOUD_BUSINESS_UNMAPPED 终态失败。
func TestMapErrorChineseNetworkTexts(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want model.Code
	}{
		{"连接超时", "上传失败：连接超时，请稍后重试", model.CodeNetTimeout},
		{"操作超时", "操作超时（耗時 30000ms）", model.CodeNetTimeout},
		{"请求超时", "请求超时，服务端未响应", model.CodeNetTimeout},
		{"网络超时", "网络超时", model.CodeNetTimeout},
		{"响应超时", "响应超时：等待 60s 未收到数据", model.CodeNetTimeout},
		{"连接被重置", "连接被重置 (connection reset)", model.CodeNetReset},
		{"连接已重置", "连接已重置", model.CodeNetReset},
		{"连接被拒绝", "连接被拒绝：目标端口未监听", model.CodeNetReset},
		{"域名解析失败", "域名解析失败: mini189.cn", model.CodeNetDNS},
		{"无法解析域名", "无法解析域名", model.CodeNetDNS},
		// P2：宽泛的「找不到」抢走 DNS 症状的真实文案。
		{"找不到云端主机", "找不到云端主机: no such host", model.CodeNetDNS},
		{"找不到主机", "找不到主机", model.CodeNetDNS},
		{"找不到域名", "找不到域名", model.CodeNetDNS},
		// QA 第二轮实证：「找不到服务器/网络」是**文件不存在**，不是 DNS。
		// 判成 NET_DNS 会多耗 7.5s 退避才报错，而且码是错的。
		{"找不到服务器上的文件", "找不到服务器上的文件: qa.pdf", model.CodeCloudNotFound},
		{"找不到网络位置的该项目", "找不到网络位置的该项目", model.CodeCloudNotFound},
		// 但要覆盖「路径本身不可达」：用限定词完整的 找不到网络路径。
		{"找不到网络路径", "找不到网络路径", model.CodeNetDNS},
		// 服务器不可达用不含「找不到」的短语表达，不会与"文件不存在"混淆。
		{"无法连接服务器", "无法连接服务器: 10.0.0.9:443", model.CodeNetDNS},
		{"服务器无响应", "服务器无响应", model.CodeNetDNS},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := model.CodeOf(mapError("Upload", errors.New(c.msg)))
			if got != c.want {
				t.Fatalf("code = %s, 期望 %s（原文: %s）", got, c.want, c.msg)
			}
		})
	}
}

// TestChineseNetRulesOrdering 顺序自检（本轮最容易踩的坑）。
//
// 「超时」两个字在中文文案里有两种语义，落错的代价完全不同：
//   - 会话超时 / 登录超时 → AUTH_EXPIRED（停账号、等用户重新授权）；
//   - 连接超时 / 网络超时 → NET_TIMEOUT（可退避重试）。
//
// 「验证码」规则在认证段更靠前，故「验证码超时」必须仍归 CAPTCHA，
// 不能被后面的中文网络规则抢走。
func TestChineseNetRulesOrdering(t *testing.T) {
	cases := []struct {
		name   string
		msg    string
		want   model.Code
		policy transport.Policy
	}{
		{"会话超时→凭证过期", "会话超时，请重新登录", model.CodeAuthExpired, transport.PolicyAccountStop},
		{"登录超时→凭证过期", "登录超时", model.CodeAuthExpired, transport.PolicyAccountStop},
		{"验证码超时→验证码", "验证码超时，请重新获取", model.CodeAuthCaptchaRequired, transport.PolicyAccountStop},
		{"连接超时→网络", "连接超时", model.CodeNetTimeout, transport.PolicyBackoff},
		{"网络超时→网络", "网络超时", model.CodeNetTimeout, transport.PolicyBackoff},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := mapError("Upload", errors.New(c.msg))
			if got := model.CodeOf(err); got != c.want {
				t.Fatalf("code = %s, 期望 %s（原文: %s）", got, c.want, c.msg)
			}
			if d := transport.Decide(err, 1); d.Policy != c.policy {
				t.Fatalf("裁决 = %s, 期望 %s（code=%s）", d.Policy, c.policy, d.Code)
			}
		})
	}
}

// TestMapErrorMessageNoDuplicateOpPrefix 诊断文案不得出现 "Upload: Upload: …"
// （线上 error_detail 原文的双前缀）。
func TestMapErrorMessageNoDuplicateOpPrefix(t *testing.T) {
	// 189pc 的 RespErr.Error() 自带 "Upload: " 前缀。
	ae, ok := model.AsAppError(mapError("Upload", errors.New(s3TimeoutText)))
	if !ok || ae == nil {
		t.Fatalf("应映射为 AppError")
	}
	msg := ae.Msg
	if strings.Contains(msg, "Upload: Upload:") {
		t.Fatalf("op 前缀重复: %s", msg)
	}
	if !strings.HasPrefix(msg, "Upload: code: S3ClientException") {
		t.Fatalf("文案应保留一次 op 前缀 + 原始错误: %s", msg)
	}
	if strings.Count(ae.Error(), "Upload:") != 1 {
		t.Fatalf("完整文案只应出现一次 op: %s", ae.Error())
	}
	// 非前缀情形仍按 "<op>: <err>" 拼接（不改变其它调用点的文案形态）。
	plainAE, _ := model.AsAppError(mapError("List", errors.New("连接超时")))
	if plainAE == nil || !strings.HasPrefix(plainAE.Msg, "List: 连接超时") {
		t.Fatalf("普通错误应带 op 前缀: %v", plainAE)
	}
	// 前缀不是 op 而是别的词（如 "Uploads"）时不得误判为已带前缀。
	otherAE, _ := model.AsAppError(mapError("Upload", errors.New("Uploads failed")))
	if otherAE == nil || !strings.HasPrefix(otherAE.Msg, "Upload: Uploads failed") {
		t.Fatalf("非 \"<op>:\" 前缀应照常拼接: %v", otherAE)
	}
}
