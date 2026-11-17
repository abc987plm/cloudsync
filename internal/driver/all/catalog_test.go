// SPDX-License-Identifier: AGPL-3.0-or-later
package all

import (
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// TestCatalogPoolCount 钉死候选池规模（§5.2 P1-10 口径漏斗：候选 = 76，
// 80 = 4 真实 + 76 候选）。调整 catalogPool 必须同步更新 catalogCount 与
// 口径文档（「40+」禁止进工程断言）。
func TestCatalogPoolCount(t *testing.T) {
	if got := len(catalogPool); got != catalogCount {
		t.Fatalf("候选池数量漂移: catalogPool=%d catalogCount=%d", got, catalogCount)
	}
	if got := CatalogCount(); got != 76 {
		t.Fatalf("CatalogCount() = %d, want 76", got)
	}
}

// TestCatalogRegisterIntoFreshRegistry 在独立注册表上全量注册并校验：
// 1) 总量 = 76；2) 全部 MetadataOnly 且无 Factory；3) 全部可用驱动 ID 与
// 真实驱动（mock/webdav/189/189pc）不重名；4) 每行 ID 唯一。
func TestCatalogRegisterIntoFreshRegistry(t *testing.T) {
	// 唯一性（编译期切片内在重名会被 RegisterDescriptor 拦截，这里先行显式断言以便报错可读）。
	seen := map[string]bool{}
	for _, e := range catalogPool {
		if seen[e.ID] {
			t.Fatalf("候选池内部重名: %s", e.ID)
		}
		seen[e.ID] = true
	}

	reg := driver.NewRegistry()
	if err := RegisterCatalog(reg); err != nil {
		t.Fatalf("注册候选池失败: %v", err)
	}
	if got := reg.Count(); got != 76 {
		t.Fatalf("注册后总量 = %d, want 76", got)
	}
	for _, e := range catalogPool {
		d, ok := reg.Get(e.ID)
		if !ok {
			t.Fatalf("候选 %s 未注册", e.ID)
		}
		if !d.MetadataOnly || d.Factory != nil {
			t.Fatalf("候选 %s 必须是元数据桩（MetadataOnly 且无 Factory）", e.ID)
		}
		if d.Meta.Tier != e.Tier || d.Meta.Category != e.Category {
			t.Fatalf("候选 %s 元数据漂移: tier=%s cat=%s", e.ID, d.Meta.Tier, d.Meta.Category)
		}
		// 注册期已 Normalize；能力声明的协议契约三件套必须逐字落表值。
		if d.Caps.RiskLevel != e.Risk {
			t.Fatalf("候选 %s RiskLevel 漂移: got=%s want=%s", e.ID, d.Caps.RiskLevel, e.Risk)
		}
	}
}

// TestCatalogNoCollisionWithRealDrivers 校验候选 ID 与真实驱动（all 包
// init 全量注册后的全局注册表）不重名——重名会让"随机一个驱动接管请求"。
func TestCatalogNoCollisionWithRealDrivers(t *testing.T) {
	reg := driver.Default()
	for _, real := range []string{"mock", "webdav", "189", "189pc"} {
		if !reg.Has(real) {
			t.Fatalf("全局注册表缺少真实驱动 %s（all.init 装配漂移）", real)
		}
	}
	for _, e := range catalogPool {
		d, ok := reg.Get(e.ID)
		if !ok {
			t.Fatalf("候选 ID %s 被真实驱动占用（重名跳过语义生效）", e.ID)
		}
		if !d.MetadataOnly {
			t.Fatalf("候选 ID %s 与带 Factory 的真实驱动冲突", e.ID)
		}
	}
}

// TestCatalogHighRiskContract 校验 V5 规则同源：未公开契约候选不得标 low。
func TestCatalogHighRiskContract(t *testing.T) {
	for _, e := range catalogPool {
		if e.Contract == model.ContractUndocumented && e.Risk == model.RiskLow {
			t.Fatalf("候选 %s: 未公开契约不得标 low", e.ID)
		}
	}
}

// TestCatalogSearchKeysHitWeiyun 验收①的检索面：q=微云 必须命中 weiyun
// （SearchKeys 由 service 层驱动目录检索使用）。
func TestCatalogSearchKeysHitWeiyun(t *testing.T) {
	for _, e := range catalogPool {
		if e.ID == "weiyun" {
			for _, k := range e.SearchKeys {
				if strings.Contains(k, "微云") {
					return
				}
			}
			t.Fatalf("weiyun 的 SearchKeys 未包含「微云」: %v", e.SearchKeys)
		}
	}
	t.Fatal("候选池缺少 weiyun")
}

// TestCatalogRegistryCount80 钉住总量口径：真实 4 + 候选 76 = 80。
func TestCatalogRegistryCount80(t *testing.T) {
	reg := driver.Default()
	if got := reg.Count(); got != 80 {
		t.Fatalf("全局注册表总量 = %d, want 80（4 真实 + 76 候选）", got)
	}
	// 首屏预算（≈8ms/≤80KB）：元数据桩数量级不变即视为达标；
	// 这里只断言目录规模，序列化体积由 service 层测试钉住。
}
