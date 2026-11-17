// SPDX-License-Identifier: AGPL-3.0-or-later
// capability_test.go —— 降级矩阵（FR-1H：4 种组合 × 13 项能力逐项一致）表驱动测试。
package alist189dual

import (
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestDowngradeMatrix 遍历矩阵全表，与 spaceCapsFold 的输出逐项比对，
// 保证「矩阵声明 ↔ 代码行为」不漂移。
func TestDowngradeMatrix(t *testing.T) {
	pc, web := capsPC(), capsWeb()
	combo := []struct {
		name string
		caps model.Capability
		spc  string
	}{
		{"189pc×个人云", pc, SpaceIDPersonal},
		{"189pc×家庭云", spaceCapsFold(pc, SpaceIDFamily), SpaceIDFamily},
		{"189×个人云", web, SpaceIDPersonal},
		{"189×家庭云", spaceCapsFold(web, SpaceIDFamily), SpaceIDFamily},
	}
	for _, row := range downgradeMatrixRows() {
		for _, c := range combo {
			var want bool
			switch c.name {
			case "189pc×个人云":
				want = row.pcPC
			case "189pc×家庭云":
				want = row.pcFamily
			case "189×个人云":
				want = row.webPC
			case "189×家庭云":
				want = row.webFamily
			}
			got := extractMatrixItem(row.item, c.caps, c.spc)
			if got != want {
				t.Errorf("矩阵项 %s × %s: 代码=%v 声明=%v（FR-1H 漂移）",
					row.item, c.name, got, want)
			}
		}
	}
}

// TestCapsProtocolDiffers 验证两套协议的关键差异位（§5.3.4（6））。
func TestCapsProtocolDiffers(t *testing.T) {
	pc, web := capsPC(), capsWeb()
	// Range：pc 有 / web 无（§6.7 连锁的关键差异）。
	if !pc.SupportsRange || web.SupportsRange {
		t.Fatalf("Range: pc=%v web=%v, 期望 pc=true web=false", pc.SupportsRange, web.SupportsRange)
	}
	// 分片：pc 有 / web 无。
	if !pc.SupportsMultipart || web.SupportsMultipart {
		t.Fatalf("Multipart: pc=%v web=%v", pc.SupportsMultipart, web.SupportsMultipart)
	}
	// 秒传：pc 有 / web 无。
	if !pc.SupportsRapidUpload || web.SupportsRapidUpload {
		t.Fatalf("RapidUpload: pc=%v web=%v", pc.SupportsRapidUpload, web.SupportsRapidUpload)
	}
	// 哈希：pc md5 / web 无。
	if pc.HashAlgo != "md5" || web.SupportsHash {
		t.Fatalf("Hash: pc=%s web=%v", pc.HashAlgo, web.SupportsHash)
	}
	// 并发：4/4/4 vs 1/1/2。
	if pc.MaxConcurrentUpload != 4 || web.MaxConcurrentUpload != 1 {
		t.Fatalf("并发上限: pc=%d web=%d", pc.MaxConcurrentUpload, web.MaxConcurrentUpload)
	}
	// 接入方式：pc=private_client / web=cookie_web。
	if pc.AccessMode != model.AccessPrivateClient || web.AccessMode != model.AccessCookieWeb {
		t.Fatalf("AccessMode: pc=%s web=%s", pc.AccessMode, web.AccessMode)
	}
	// 契约与风险（两套一致：undocumented + high）。
	if pc.ProtocolContract != model.ContractUndocumented || web.ProtocolContract != model.ContractUndocumented {
		t.Fatalf("ProtocolContract 应为 undocumented")
	}
	if pc.RiskLevel != model.RiskHigh || web.RiskLevel != model.RiskHigh {
		t.Fatalf("RiskLevel 应为 high")
	}
	// 能力粒度：按空间（家庭云只读）。
	if pc.CapabilityScope != model.CapScopeSpace {
		t.Fatalf("CapabilityScope 应为 space")
	}
	// 会员徽标：不可探测 → UI 恒「未知」，禁止反推。
	if pc.MembershipProbeable || web.MembershipProbeable {
		t.Fatalf("MembershipProbeable 应为 false（无会员状态接口）")
	}
	// 限速分级声明（ExpectedSpeedBps 是告知量级，不是规避承诺）。
	if !pc.SpeedTieredByMembership || pc.ExpectedSpeedBps <= 0 {
		t.Fatalf("pc 限速分级声明缺失")
	}
}

// TestSpaceSpecsStable 三段式路径映射的稳定性（§5.3.4（4））：
// space_id 恒定、path_segment 恒定（不随 display_name 变化）、家庭云只读 + Optional。
func TestSpaceSpecsStable(t *testing.T) {
	specs := spaceSpecs()
	if len(specs) != 2 {
		t.Fatalf("双空间声明 = %d 个, 期望 2", len(specs))
	}
	personal, family := specs[0], specs[1]
	if personal.ID != SpaceIDPersonal || personal.PathSegment != SegmentPersonal ||
		personal.Kind != model.SpacePersonal || personal.Readonly || personal.Optional {
		t.Fatalf("个人云 spec 不符: %+v", personal)
	}
	if family.ID != SpaceIDFamily || family.PathSegment != SegmentFamily ||
		family.Kind != model.SpaceFamily || !family.Readonly || !family.Optional || !family.QuotaScoped {
		t.Fatalf("家庭云 spec 不符（P0 只读 + Optional + 独立配额）: %+v", family)
	}
	// display_name 模板：组名可变、绝不进路径段。
	if family.DisplayName != "家庭云（${group}）" {
		t.Fatalf("家庭云 display_name 模板不符: %s", family.DisplayName)
	}
	// RateScoped=false 初始值（限流是否账号级共享未知 → Spike-9 修正）。
	if family.RateScoped {
		t.Fatalf("RateScoped 初始应为 false（Spike-9 修正项）")
	}
}
