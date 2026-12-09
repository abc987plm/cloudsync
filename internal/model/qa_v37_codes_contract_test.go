// qa_v37_codes_contract_test.go —— QA 独立验收（2026-12-10，0 字节上传 P0，#37）。
//
// 与 engineer 的 errors_test.go 断言**不重复**，本文件只锁"闭包型"不变式：
//  1. openapi 的 Envelope.code「全库唯一清单」必须真的收录三个新码，
//     且清单里出现的每个码都必须在 codeTable 里（双向闭包，防"文档写了代码没有"）；
//  2. IsPermanentCloudReject 对**全部** 68 个码逐个判定，必须恰好 == 「族为 PERM」，
//     而不是手挑几个样本（漏登记新 PERM 码时手挑样本永远测不出来）；
//  3. 新码的 HTTP/retryable 语义与 openapi description 的文字口径一致。
//
// 为什么值得单独写：engineer 的用例是按名单挑的（yes/no 两个切片）。新增第 4 个
// PERM 码时它不会红；本文件会。这是"闭包 vs 样本"的差别，不是重复劳动。
package model

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// openapiEnvelopeCodeBlock 返回 docs/openapi.yaml 里 Envelope.code 的 description 段。
//
// 不解析 YAML（避免为一条断言引入依赖）：该段是缩进固定的文本块，
// 从 `code:` 的 description 起，到下一个同级 `properties` 键（`message:`）止。
func openapiEnvelopeCodeBlock(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", "docs", "openapi.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	text := string(raw)
	const marker = "0 表示成功；否则为 SRS §7.3 的九族错误码"
	start := strings.Index(text, marker)
	if start < 0 {
		t.Fatalf("openapi Envelope.code 描述锚点丢失（文档结构已变？）")
	}
	rest := text[start:]
	if end := strings.Index(rest, "\n        message: { type: string }"); end > 0 {
		rest = rest[:end]
	}
	return rest
}

// TestQA_V37_OpenAPIEnvelopeCodeListClosed openapi 唯一清单 ↔ codeTable 双向闭包。
func TestQA_V37_OpenAPIEnvelopeCodeListClosed(t *testing.T) {
	block := openapiEnvelopeCodeBlock(t)

	// ① 三个新码必须真的在对外清单里（用户/前端只认这份清单）。
	for _, code := range []Code{
		CodeCloudUploadIncomplete, CodePermCopyrightLimited, CodeParamEmptyFileUnsupported,
	} {
		if !strings.Contains(block, string(code)) {
			t.Fatalf("openapi Envelope.code 清单缺新码 %s（前端与诊断工具按此清单解释 code）", code)
		}
	}

	// ② 清单里出现的每一个码都必须在 codeTable 中登记（防"文档先行"）。
	known := map[string]bool{}
	for _, c := range AllCodes() {
		known[string(c)] = true
	}
	toks := codeTokens(block)
	if len(toks) < 40 {
		t.Fatalf("抽出的码只有 %d 个（%v）——抽取逻辑失效会让本用例变成空断言", len(toks), toks)
	}
	for _, tok := range toks {
		if !known[tok] {
			t.Fatalf("openapi 声明了 %s，但 codeTable 未登记（文档与实现不一致）", tok)
		}
	}

	// ③ 反向：新码在 codeTable 中的语义必须与 openapi 文字一致。
	if http, retry, class, ok := MetaOf(CodeCloudUploadIncomplete); !ok || http != 502 || !retry || class != ClassCloudBusiness {
		t.Fatalf("CLOUD_UPLOAD_INCOMPLETE 元数据 = (%d,%v,%v,%v)，openapi 口径是 502/retryable/cloud_business",
			http, retry, class, ok)
	}
	if http, retry, class, _ := MetaOf(CodeParamEmptyFileUnsupported); http != 400 || retry || class != ClassParam {
		t.Fatalf("PARAM_EMPTY_FILE_UNSUPPORTED 元数据 = (%d,%v,%v)，期望 400/false/param", http, retry, class)
	}
	if http, retry, class, _ := MetaOf(CodePermCopyrightLimited); http != 403 || retry || class != ClassPerm {
		t.Fatalf("PERM_COPYRIGHT_LIMITED 元数据 = (%d,%v,%v)，期望 403/false/perm", http, retry, class)
	}
}

// codeTokens 从文本块里抽出形如 NET_TIMEOUT / PARAM_EMPTY_FILE_UNSUPPORTED 的码。
func codeTokens(block string) []string {
	families := []string{"NET_", "AUTH_", "LIMIT_", "PERM_", "PARAM_", "CLOUD_", "LOCAL_", "DRIVER_", "SYS_", "STORE_", "SYNC_"}
	seen := map[string]bool{}
	var out []string
	for _, f := range strings.FieldsFunc(block, func(r rune) bool {
		return !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) {
		for _, fam := range families {
			if strings.HasPrefix(f, fam) && len(f) > len(fam) && !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// TestQA_V37_PermanentRejectIsExactlyPermFamily 全量码闭包：
// 永久拒绝判定必须**恰好**覆盖 PERM 族，多一个少一个都是缺陷。
func TestQA_V37_PermanentRejectIsExactlyPermFamily(t *testing.T) {
	var perms, rejects []Code
	for _, c := range AllCodes() {
		_, _, class, _ := MetaOf(c)
		if class == ClassPerm {
			perms = append(perms, c)
		}
		if IsPermanentCloudReject(c) {
			rejects = append(rejects, c)
		}
	}
	if len(perms) < 3 {
		t.Fatalf("PERM 族应至少 3 个码，实际 %v", perms)
	}
	if len(perms) != len(rejects) {
		t.Fatalf("永久拒绝集合 %v 与 PERM 族 %v 不等（漏登记会让该码的文件无限重排）", rejects, perms)
	}
	rej := map[Code]bool{}
	for _, c := range rejects {
		rej[c] = true
	}
	for _, c := range perms {
		if !rej[c] {
			t.Fatalf("%s 属 PERM 族但未判为永久拒绝（会无限重排 pending_download）", c)
		}
	}
	// 三个新码里的"可重试/可自愈"两个绝不能被吞进永久拒绝。
	for _, c := range []Code{CodeCloudUploadIncomplete, CodeNetTimeout, CodeNetDNS, CodeSysBusy} {
		if IsPermanentCloudReject(c) {
			t.Fatalf("%s 可重试，不得判为永久拒绝（会掐掉退避重试）", c)
		}
	}
}
