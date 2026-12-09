// qa_v37_errmap_order_test.go —— QA 独立验收（2026-12-10，0 字节上传 P0，#37）。
//
// engineer 的三条用例逐条验的是"我这三条规则能命中"。本文件验的是**表级不变式**——
// 新规则插进 bizRules 会不会偷走既有规则的文案、会不会被症状词抢走：
//
//  1. 顺序不变式（全表）：对 bizRules 里**每一条**规则，拿它自己的 substr 去映射，
//     结果必须还是它自己的码。任何新插入的规则只要"包含/被包含"了别人的文案，
//     这条不变式立刻红——这是唯一能一次性覆盖 60+ 条顺序关系的写法，
//     手写样本必然漏（历史踩过「版权限制 + timeout」被判成 NET_TIMEOUT 的坑）。
//  2. 真实原文：天翼 IncompleteUpload 的三段真实文案（含 sessionKey/requestId）→
//     CLOUD_UPLOAD_INCOMPLETE + Decide=Backoff；同一层的兜底码仍是 Fail
//     （证明用例确实打在修复点上，而不是"兜底本来就能重试"）。
//  3. 复合串：窄业务码必须赢过任何顺带出现的网络症状词。
package alistadapter

import (
	"errors"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/transport"
)

// qa37RealIncompleteUpload 是线上真实串（transfer_tasks.error_detail 原文）：
// 会话键与 requestId 都在，这正是它容易被"sessionKey"类认证规则抢走的原因。
const qa37RealIncompleteUpload = `Upload: code: IncompleteUpload ,msg: sessionKey=9a7e355d-698b-495f-958d-261e8d98f3db, ` +
	`uploaded part number less than total slice part number, please continue uploaded! ` +
	`requestId=0f5a2b16-1b1b-4d3c-9a4e-1f0f0f0f0f0f`

// TestQA_V37_EveryRuleWinsItsOwnText 顺序不变式（全表，逐条自匹配）。
func TestQA_V37_EveryRuleWinsItsOwnText(t *testing.T) {
	if len(bizRules) < 50 {
		t.Fatalf("bizRules 只有 %d 条，抽取/编译异常会让本不变式失去意义", len(bizRules))
	}
	for _, r := range bizRules {
		got := model.CodeOf(mapError("QA", errors.New(r.substr)))
		if got != r.code {
			t.Errorf("规则 %q 期望 %s，实际 %s —— 说明有更靠前的规则偷走了这段文案（顺序不变式被破坏）",
				r.substr, r.code, got)
		}
	}
}

// TestQA_V37_RealIncompleteUploadIsRetryable 真实原文 → 可续传业务码 → 退避重试。
func TestQA_V37_RealIncompleteUploadIsRetryable(t *testing.T) {
	cases := []struct{ name, text string }{
		{"线上原文（含 sessionKey/requestId）", qa37RealIncompleteUpload},
		{"仅 msg 片段", "uploaded part number less than total slice part number, please continue uploaded!"},
		{"仅错误码", "code: IncompleteUpload"},
		// 中文混合：天翼有时把中文说明拼在同一个串里，不能因此掉回兜底。
		{"中英混合", "上传失败：code: IncompleteUpload ,msg: 已上传分片数小于总分片数"},
	}
	for _, c := range cases {
		err := mapError("Upload", errors.New(c.text))
		if got := model.CodeOf(err); got != model.CodeCloudUploadIncomplete {
			t.Errorf("%s: code = %s，期望 %s（原文: %s）", c.name, got, model.CodeCloudUploadIncomplete, c.text)
			continue
		}
		if d := transport.Decide(err, 1); d.Policy != transport.PolicyBackoff {
			t.Errorf("%s: 裁决 = %s，期望 PolicyBackoff（会话不完整属可续传中间态，attempt=1 判死是本次修复的原始缺陷）",
				c.name, d.Policy)
		}
		// 原文必须保留供诊断：取输入串的一段特征子串做包含断言（不能要求
		// "IncompleteUpload" 字样——"仅 msg 片段"那组本来就没有这个码）。
		probe := c.text
		if len(probe) > 24 {
			probe = probe[:24]
		}
		if !strings.Contains(err.Error(), probe) {
			t.Errorf("%s: 原文必须保留供诊断，实际 %q", c.name, err.Error())
		}
	}
	// 反证：兜底码必须仍然是 PolicyFail，否则上面"Backoff"的断言没有说服力
	// （若有人把兜底一起改活了，用户看到的仍是终态失败，症状没修复）。
	if d := transport.Decide(model.E(model.CodeCloudBusinessUnmapped, "x"), 1); d.Policy != transport.PolicyFail {
		t.Fatalf("兜底码 CLOUD_BUSINESS_UNMAPPED 的裁决被改成了 %s（本 Bug 的原始症状必须保持可复现）", d.Policy)
	}
}

// TestQA_V37_CompositeBusinessBeatsNetSymptom 复合串：窄业务码优先于症状词。
//
// 历史坑：`版权限制 (timeout)` 曾被判成 NET_TIMEOUT → 无限退避重试一个永久拒绝。
func TestQA_V37_CompositeBusinessBeatsNetSymptom(t *testing.T) {
	cases := []struct {
		text string
		want model.Code
	}{
		{"由于版权限制，该文件暂时无法下载；服务器无响应", model.CodePermCopyrightLimited},
		{"由于版权限制，该文件暂时无法下载 (timeout)", model.CodePermCopyrightLimited},
		{"由于版权限制，该文件暂时无法下载; Unable to execute HTTP request: Connect to node:80 failed",
			model.CodePermCopyrightLimited},
		{"Link: res_code: DownloadFileMD5ErrorCode ,res_msg: 由于版权限制 , timed out",
			model.CodePermCopyrightLimited},
		// 上传会话不完整 + 顺带网络症状词：会话不完整更窄、更可操作。
		{"code: IncompleteUpload ,msg: uploaded part number less than total slice part number, server timed out",
			model.CodeCloudUploadIncomplete},
		{"Upload: code: IncompleteUpload ,msg: sessionKey=x, failed to connect: 无法连接服务器",
			model.CodeCloudUploadIncomplete},
	}
	for _, c := range cases {
		if got := model.CodeOf(mapError("QA", errors.New(c.text))); got != c.want {
			t.Errorf("复合串被判成 %s，期望 %s（原文: %s）", got, c.want, c.text)
		}
	}
}

// TestQA_V37_NetPrefixRuleIsNotOverBroad 新增的 "unable to execute http request"
// 不能把业务码吞掉，也不能吞掉更具体的 RESET 语义。
func TestQA_V37_NetPrefixRuleIsNotOverBroad(t *testing.T) {
	// 纯症状：必须落网络抖动（否则一次 S3 节点超时就是终态失败）。
	if got := model.CodeOf(mapError("Put", errors.New(
		"code: S3ClientException ,msg: Unable to execute HTTP request: Connect to node.mini189.cn:80 failed"))); got != model.CodeNetTimeout {
		t.Fatalf("纯 S3 症状串应落 NET_TIMEOUT，实际 %s", got)
	}
	// 业务码 + 症状：业务码赢。
	if got := model.CodeOf(mapError("Put", errors.New(
		"文件名已存在; Unable to execute HTTP request"))); got != model.CodeCloudConflict {
		t.Fatalf("复合串应保留 CLOUD_CONFLICT，实际 %s", got)
	}
	// 前缀 + 具体症状：**具体症状词必须赢**（engineer 已把前缀规则移到 bizRules 末尾）。
	// 为什么这是硬断言而不是观察项：`Unable to execute HTTP request: … connection
	// reset by peer` 的故障方向是 reset，报成 NET_TIMEOUT 会让诊断文案指错方向
	// （两者同为 Backoff，但用户看到的建议不同）。本用例用**行为**锁这条，
	// 不依赖"规则第几条"这种结构断言（结构断言在表被重排时会失效）。
	for _, c := range []struct {
		text string
		want model.Code
	}{
		{"Unable to execute HTTP request: read tcp: connection reset by peer", model.CodeNetReset},
		{"Unable to execute HTTP request: dial tcp: lookup x: no such host", model.CodeNetDNS},
		{"Unable to execute HTTP request: Connect to node:80 timed out", model.CodeNetTimeout},
	} {
		got := model.CodeOf(mapError("Put", errors.New(c.text)))
		if got != c.want {
			t.Fatalf("前缀复合串应命中更具体的 %s，实际 %s（原文: %s）", c.want, got, c.text)
		}
		if d := transport.Decide(model.E(got, "x"), 1); d.Policy != transport.PolicyBackoff {
			t.Fatalf("%s 必须仍可退避重试，实际 %s", got, d.Policy)
		}
	}
	// 最后一条必须就是该前缀规则：它不是"具体症状"，只能是症状段的兜底。
	// 位置错（排到 timed out/reset 之前）会让上面三条全部退化成 NET_TIMEOUT。
	if last := bizRules[len(bizRules)-1]; last.substr != "unable to execute http request" {
		t.Fatalf("症状段末条应为前缀规则，实际 %q（前缀排在具体症状词之前会吞掉 RESET/DNS 语义）", last.substr)
	}
}

// TestQA_V37_NewCodesDecideSemantics 三码的裁决落点（一次核完，含族检查）。
func TestQA_V37_NewCodesDecideSemantics(t *testing.T) {
	cases := []struct {
		code model.Code
		want transport.Policy
	}{
		{model.CodeCloudUploadIncomplete, transport.PolicyBackoff},
		{model.CodePermCopyrightLimited, transport.PolicyFail},
		{model.CodeParamEmptyFileUnsupported, transport.PolicyFail},
	}
	for _, c := range cases {
		if d := transport.Decide(model.E(c.code, "x"), 1); d.Policy != c.want {
			t.Errorf("%s 裁决 = %s，期望 %s", c.code, d.Policy, c.want)
		}
	}
}
