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
		{"版权限制", "由于版权限制，该文件暂时无法下载", model.CodePermDenied},
		{"版权限制顺带超时词", "由于版权限制，该文件暂时无法下载 (timeout)", model.CodePermDenied},
		{"已存在", "文件已存在", model.CodeCloudConflict},
		{"already exists", "object already exists", model.CodeCloudConflict},
		{"未找到", "云端路径不存在: not exist", model.CodeCloudNotFound},
		{"限流", "Too Many Requests", model.CodeLimitRate429},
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
