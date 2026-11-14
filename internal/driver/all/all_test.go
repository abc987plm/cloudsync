package all_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	_ "github.com/cloudsync/drive/internal/driver/all" // 唯一的注册点
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
)

// TestAggregatorRegistersMock 断言"导入 all 即可获得全部内置驱动"。
//
// 这是 FR-11「新增驱动只改 1 个文件」的机制验证：
// 驱动目录里放一个 register.go（init 里 driver.Register），
// 再在 all.go 加一行空白导入，全局注册表就有了它。
func TestAggregatorRegistersMock(t *testing.T) {
	reg := driver.Default()
	if !reg.Has(mock.DriverID) {
		t.Fatalf("导入 all 后全局注册表应包含 %q，实际 %v", mock.DriverID, ids(reg.List()))
	}
	d, ok := reg.Get(mock.DriverID)
	if !ok {
		t.Fatal("Get(mock) 失败")
	}
	if d.MetadataOnly {
		t.Fatal("mock 驱动不应是仅元数据桩")
	}
	if err := d.Caps.Validate(); err != nil {
		t.Fatalf("mock 的能力声明未通过校验: %v", err)
	}
	if reg.Count() < 1 {
		t.Fatalf("注册表为空")
	}
}

// TestGlobalRegistryCanInstantiate 断言注册表实例化路径可用且被 Guard 包装。
func TestGlobalRegistryCanInstantiate(t *testing.T) {
	reg := driver.Default()
	inst, err := reg.New(context.Background(), model.AccountConfig{
		AccountID: "acc-agg", DriveID: mock.DriverID,
	})
	if err != nil {
		t.Fatalf("实例化 mock 失败: %v", err)
	}
	defer func() { _ = inst.Close() }()
	if _, guarded := driver.GuardedMeta(inst); !guarded {
		t.Fatal("注册表返回的实例必须已被 Guard 包装")
	}
	if inst.Meta().ID != mock.DriverID {
		t.Fatalf("实例元信息错误: %s", inst.Meta().ID)
	}
}

// TestGlobalMatrixJSON 断言能力矩阵可导出为合法 JSON（API 直接透传）。
func TestGlobalMatrixJSON(t *testing.T) {
	raw, err := driver.Default().MatrixJSON()
	if err != nil {
		t.Fatalf("MatrixJSON 失败: %v", err)
	}
	var parsed struct {
		Drivers []struct {
			ID   string `json:"id"`
			Tier string `json:"tier"`
			Caps struct {
				DriveID    string `json:"driveId"`
				MaxChunks  int32  `json:"maxChunks"`
				AccessMode string `json:"accessMode"`
			} `json:"caps"`
		} `json:"drivers"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("矩阵 JSON 解析失败: %v", err)
	}
	if parsed.Count != len(parsed.Drivers) || parsed.Count == 0 {
		t.Fatalf("count 与数组长度不一致: %d/%d", parsed.Count, len(parsed.Drivers))
	}
	found := false
	for _, row := range parsed.Drivers {
		if row.ID == mock.DriverID {
			found = true
			if row.Caps.DriveID != mock.DriverID {
				t.Fatalf("矩阵能力块未带 driveId: %+v", row)
			}
			if row.Tier != string(driver.TierExperimental) {
				t.Fatalf("mock 应登记为 experimental，实际 %s", row.Tier)
			}
			if row.Caps.AccessMode == "" {
				t.Fatal("矩阵缺少 accessMode（v1.1 字段）")
			}
		}
	}
	if !found {
		t.Fatalf("矩阵里没有 mock 驱动: %s", raw)
	}
}

// ids 提取元信息 ID 列表（断言失败时便于定位）。
func ids(metas []driver.Meta) []string {
	out := make([]string, 0, len(metas))
	for _, m := range metas {
		out = append(out, m.ID)
	}
	return out
}
