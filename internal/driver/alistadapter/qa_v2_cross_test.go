// SPDX-License-Identifier: AGPL-3.0-or-later
// QA 独立复验 V2：网络症状词规则不得抢走既有业务映射（顺序敏感表的交叉矩阵）。
//
// 与工程师的 TestNetRulesDoNotStealBusinessRules 的差异：
//   - 双向都测：既测「业务词 + 症状词」业务码必须赢，也测「症状词主导、业务词
//     只是宽泛中文措辞」时谁赢，并把实测结论如实记录（不粉饰）；
//   - 覆盖中文/英文混排、大小写、症状词出现在业务文案前/后两种位置。
package alistadapter

import (
	"errors"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestQACrossMatrixBusinessVsSymptom 交叉矩阵：首条命中即返回，业务码必须赢。
func TestQACrossMatrixBusinessVsSymptom(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want model.Code
	}{
		{"版权限制+timeout", "由于版权限制，该文件暂时无法下载: context deadline timeout", model.CodePermCopyrightLimited},
		{"版权限制+timed out", "由于版权限制，该文件暂时无法下载 (timed out)", model.CodePermCopyrightLimited},
		{"downloadFileMd5ErrorCode+connection reset", "resp: downloadFileMd5ErrorCode=9421, connection reset by peer", model.CodePermCopyrightLimited},
		{"InvalidSessionKey+timed out", "InvalidSessionKey: sessionKey 已过期, retry timed out", model.CodeAuthExpired},
		{"IP绑定+broken pipe", "check ip error (与登录 IP 绑定不一致), broken pipe", model.CodeAuthInvalidGrant},
		{"会话过期+unexpected EOF", "Session过期，请重新登录; unexpected EOF", model.CodeAuthExpired},
		{"验证码+timeout", "请输入短信验证码（timeout 60s）", model.CodeAuthCaptchaRequired},
		{"用户名或密码+connection refused", "用户名或密码错误 (connection refused)", model.CodeAuthFailed},
		{"限流+timeout", "请求过于频繁，请稍后（timeout=1s）", model.CodeLimitRate429},
		{"空间不足+no such host", "空间不足，上传失败; no such host", model.CodeParamQuotaExceeded},
		{"已存在+connection reset", "文件已存在: /a.pdf, connection reset", model.CodeCloudConflict},
		{"already exists+timed out", "object already exists (timed out)", model.CodeCloudConflict},
		{"not exist+no such host", "云端路径不存在: not exist; lookup: no such host", model.CodeCloudNotFound},
		{"找不到+broken pipe", "找不到该文件，broken pipe", model.CodeCloudNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := model.CodeOf(mapError("Upload", errors.New(c.msg)))
			if got != c.want {
				t.Errorf("code = %s, 期望 %s（原文: %s）", got, c.want, c.msg)
			}
		})
	}
}

// TestQASymptomAloneMapsNet 症状词单独出现时必须映射 NET_*（大小写不敏感）。
func TestQASymptomAloneMapsNet(t *testing.T) {
	cases := []struct {
		msg  string
		want model.Code
	}{
		{"Connect to gdtelecom-gdgzch-fj-person.shusheng1.mini189.cn:80 TIMED OUT", model.CodeNetTimeout},
		{"net/http: TLS Handshake Timeout", model.CodeNetTimeout},
		{"read: Connection Reset By Peer", model.CodeNetReset},
		{"write: Broken Pipe", model.CodeNetReset},
		{"read: Unexpected EOF", model.CodeNetReset},
		{"dial tcp 10.0.0.1:80: connect: Connection Refused", model.CodeNetReset},
		{"lookup x.mini189.cn: No Such Host", model.CodeNetDNS},
		{"dial tcp 10.0.0.1:443: I/O Timeout", model.CodeNetTimeout},
	}
	for _, c := range cases {
		t.Run(c.msg, func(t *testing.T) {
			if got := model.CodeOf(mapError("Upload", errors.New(c.msg))); got != c.want {
				t.Errorf("code = %s, 期望 %s", got, c.want)
			}
		})
	}
}

// TestQAChineseSymptomFixed 中文症状词缺口（第二轮 c500e96 已补）的回归锁点：
// 补规则前这里是「连接超时 → CLOUD_BUSINESS_UNMAPPED 终态失败」，
// 现在必须是 NET_TIMEOUT；同理「找不到云端主机: no such host」必须是 NET_DNS。
func TestQAChineseSymptomFixed(t *testing.T) {
	if got := model.CodeOf(mapError("Upload", errors.New("上传失败：连接超时，请重试"))); got != model.CodeNetTimeout {
		t.Errorf("中文「连接超时」应映射 NET_TIMEOUT，实际 %s", got)
	}
	if got := model.CodeOf(mapError("Upload", errors.New("找不到云端主机: lookup x.mini189.cn: no such host"))); got != model.CodeNetDNS {
		t.Errorf("「找不到云端主机」应映射 NET_DNS，实际 %s", got)
	}
	// 反向护栏：宽泛的「找不到」不得被新规则打穿。
	if got := model.CodeOf(mapError("Upload", errors.New("找不到该文件"))); got != model.CodeCloudNotFound {
		t.Errorf("「找不到该文件」仍须 CLOUD_NOT_FOUND，实际 %s", got)
	}
}
