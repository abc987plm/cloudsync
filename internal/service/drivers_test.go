// SPDX-License-Identifier: AGPL-3.0-or-later
// drivers_test.go：T-40 service 层验收（强制点③④、空间视图、目录分页）。
//
// 强制点③ mount ro 与 ④ ValidateDirection 在 service 层独立钉死
// （mount API 尚未交付，见任务报告偏差清单；写路径 GuardWrite 是第四重兜底）。
package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/secret"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// newDriverTestSvc 构造带 mock 账号的独立服务（隔离注册表）。
func newDriverTestSvc(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets, err := secret.Open(filepath.Join(dir, "secrets.dat"))
	if err != nil {
		t.Fatalf("打开凭证库失败: %v", err)
	}
	reg := driver.NewRegistry()
	if err := reg.RegisterDescriptor(mock.Descriptor()); err != nil {
		t.Fatalf("注册 mock 失败: %v", err)
	}
	svc, err := New(Options{Store: db, Secrets: secrets, Registry: reg, SpoolDir: filepath.Join(dir, "spool")})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	acc, err := svc.CreateAccount(ctx, AccountRequest{
		DriveID: "mock", Alias: "svc1",
		Credentials: map[string]string{"user": "u", "pass": "p"},
	})
	if err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	return svc, acc.ID
}

// seedSpaces 预置个人云（可写）+ 家庭云（只读）两行空间（等价 189 双空间
// 探测后的持久化形态）。
func seedSpaces(t *testing.T, svc *Service, accountID string) {
	t.Helper()
	ctx := context.Background()
	now := nowFn()
	for _, sp := range []model.AccountSpace{
		{AccountID: accountID, SpaceID: "personal", Kind: model.SpacePersonal,
			DisplayName: "个人云", PathSegment: "personal",
			State: model.SpaceStateOK, CreatedAt: now, UpdatedAt: now},
		{AccountID: accountID, SpaceID: "family", Kind: model.SpaceFamily,
			DisplayName: "家庭云", PathSegment: "family", Readonly: true,
			State: model.SpaceStateReadonly, CreatedAt: now, UpdatedAt: now},
	} {
		if err := svc.Store().Spaces().Upsert(ctx, &sp); err != nil {
			t.Fatalf("预置空间失败: %v", err)
		}
	}
}

// TestMountModeForSpace 强制点③：readonly 空间 → "ro"，可写空间 → "rw"，
// 未知空间报错。
func TestMountModeForSpace(t *testing.T) {
	svc, accID := newDriverTestSvc(t)
	seedSpaces(t, svc, accID)
	ctx := context.Background()

	for _, tc := range []struct {
		spaceID string
		want    string
	}{
		{"family", "ro"},
		{"personal", "rw"},
	} {
		got, err := svc.MountModeForSpace(ctx, accID, tc.spaceID)
		if err != nil {
			t.Fatalf("MountModeForSpace(%s) 失败: %v", tc.spaceID, err)
		}
		if got != tc.want {
			t.Fatalf("MountModeForSpace(%s) = %s, 期望 %s", tc.spaceID, got, tc.want)
		}
	}
	if _, err := svc.MountModeForSpace(ctx, accID, "no-such"); err == nil {
		t.Fatal("未知空间应报错")
	}
}

// TestValidateDirectionForSpace 强制点④：只读空间拒绝 bidir/up_only
// （PARAM_FAMILY_RO），down_only 放行；可写空间方向不受限。
func TestValidateDirectionForSpace(t *testing.T) {
	svc, accID := newDriverTestSvc(t)
	seedSpaces(t, svc, accID)
	ctx := context.Background()

	for _, tc := range []struct {
		spaceID string
		dir     model.Direction
		wantErr bool
	}{
		{"family", model.DirBidir, true},
		{"family", model.DirUpOnly, true},
		{"family", model.DirDownOnly, false},
		{"personal", model.DirBidir, false},
		{"personal", model.DirUpOnly, false},
		{"personal", model.DirDownOnly, false},
	} {
		err := svc.ValidateDirectionForSpace(ctx, accID, tc.spaceID, tc.dir)
		if tc.wantErr && err == nil {
			t.Fatalf("空间 %s 方向 %s 应被拒绝", tc.spaceID, tc.dir)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("空间 %s 方向 %s 不应被拒绝: %v", tc.spaceID, tc.dir, err)
		}
		if tc.wantErr && model.CodeOf(err) != model.CodeParamFamilyRO {
			t.Fatalf("错误码 = %s, 期望 %s", model.CodeOf(err), model.CodeParamFamilyRO)
		}
	}
	// 非法方向 → PARAM_INVALID（不是 FAMILY_RO）。
	err := svc.ValidateDirectionForSpace(ctx, accID, "family", "sideways")
	if model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("非法方向错误码 = %s", model.CodeOf(err))
	}
}

// TestValidateDirectionForCloudPath 云端路径解析空间后的方向校验：
// 首段命中空间段 → 只读判定；多空间未命中 → 放行（写路径兜底）；
// 单空间驱动 → 全路径按唯一空间判定。
func TestValidateDirectionForCloudPath(t *testing.T) {
	svc, accID := newDriverTestSvc(t)
	seedSpaces(t, svc, accID)
	ctx := context.Background()

	// 家庭云段命中 → bidir 拒绝。
	if err := svc.ValidateDirectionForCloudPath(ctx, accID, "family/docs", model.DirBidir); model.CodeOf(err) != model.CodeParamFamilyRO {
		t.Fatalf("family/docs bidir 错误码 = %v", err)
	}
	// 多空间且首段未命中 → 放行（不误伤）。
	if err := svc.ValidateDirectionForCloudPath(ctx, accID, "outside/docs", model.DirBidir); err != nil {
		t.Fatalf("未命中空间段不应拒绝: %v", err)
	}
}

// TestAccountSpacesDriverFallbackStoreWiring store 未命中 → driver.Spaces()
// 实时回填（source=driver），并落库使下一次命中 store（Spaces 持久化接线）。
func TestAccountSpacesDriverFallbackStoreWiring(t *testing.T) {
	svc, accID := newDriverTestSvc(t)
	ctx := context.Background()

	v1, err := svc.AccountSpaces(ctx, accID)
	if err != nil {
		t.Fatalf("空间视图失败: %v", err)
	}
	if v1.Source != "driver" || len(v1.Spaces) != 1 {
		t.Fatalf("首次视图 = source=%s len=%d, 期望 driver/1（mock 单空间 root）", v1.Source, len(v1.Spaces))
	}
	if v1.Spaces[0].MountMode != "rw" {
		t.Fatalf("root 空间 mount 模式 = %s", v1.Spaces[0].MountMode)
	}

	// 回填生效：第二次读命中 store。
	v2, err := svc.AccountSpaces(ctx, accID)
	if err != nil {
		t.Fatalf("二次读取失败: %v", err)
	}
	if v2.Source != "store" || len(v2.Spaces) != 1 {
		t.Fatalf("二次视图 = source=%s len=%d, 期望 store/1", v2.Source, len(v2.Spaces))
	}

	// 未知账号 → 404 面。
	if _, err := svc.AccountSpaces(ctx, "no-such"); err == nil {
		t.Fatal("未知账号应报错")
	}
}

// TestDriverCatalogPaging service 层分页钳制：默认 50 / 上限 200 / offset 越界。
func TestDriverCatalogPaging(t *testing.T) {
	svc, _ := newDriverTestSvc(t)
	ctx := context.Background()

	// 测试注册表只有 mock：总量 1。
	page, err := svc.DriverCatalog(ctx, "", "", 0, 0)
	if err != nil {
		t.Fatalf("目录失败: %v", err)
	}
	if page.Total != 1 || page.Limit != CatalogDefaultLimit {
		t.Fatalf("默认页 = %+v", page)
	}
	// limit 钳制到上限。
	if page, _ = svc.DriverCatalog(ctx, "", "", 0, 5000); page.Limit != CatalogMaxLimit {
		t.Fatalf("limit 未钳制: %d", page.Limit)
	}
	// offset 越界 → 空页。
	if page, _ = svc.DriverCatalog(ctx, "", "", 99, 10); len(page.Drivers) != 0 || page.HasMore {
		t.Fatalf("offset 越界页 = %+v", page)
	}
	// 非法分类 → 参数错误。
	if _, err := svc.DriverCatalog(ctx, "", "bogus", 0, 10); model.CodeOf(err) != model.CodeParamInvalid {
		t.Fatalf("非法分类错误码 = %v", err)
	}
}
