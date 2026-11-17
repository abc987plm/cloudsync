// SPDX-License-Identifier: AGPL-3.0-or-later
// t41_cross_test.go：T-41 验收① —— 4 驱动两两组合双账号双同步盘并发互不干扰（UAT-25）。
//
// 工程口径（M1.5）：4 个 P0 驱动（阿里/百度/WebDAV/天翼）在真机需真实账号，
// 本测试用 4 个「独立 driveID + 独立 mock 实例」等价替代，验证的隔离不变量与
// 真机一致：
//   - service.Driver 按 accountID 缓存实例，一个账号的实例不会被另一个账号接管；
//   - 每个实例的云端条目互相独立，A 账号看不到 B 账号的文件（无驱动 ID 硬编码错乱）；
//   - 4 个账号的 4 个同步盘（3 双向 + 1 盘符 engine）在 store 中归属正确。
//
// 6 组两两组合 = C(4,2)，每组双账号并发 List/Download/Upload 断言零串扰。
// 真机挂载（WinFsp 盘符可见、4 家真实云同时传输）见 docs/uat-m15-manual.md，
// 标注「账号未提供，留待后续」。
package service

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/driver/mock"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// t41DriveIDs 是 4 个 P0 驱动在工程测试中的替身 ID。
var t41DriveIDs = []string{"aliyun", "baidu", "webdav", "tianyi"}

// t41Marker 返回某驱动账号的初始种子文件名（内容 = driveID 本身）。
func t41Marker(driveID string) string { return "marker-" + driveID + ".txt" }

// t41Owned 返回账号自行上传的文件名（内容 = driveID 本身）。
func t41Owned(driveID string) string { return "own-" + driveID + ".txt" }

// newT41CrossService 构造 4 驱动账号 + 4 同步盘的服务层环境。
func newT41CrossService(t *testing.T) (*Service, storeHarness) {
	t.Helper()
	dir := t.TempDir()
	db, err := openTestStore(t, dir)
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	secrets := openTestSecrets(t, dir)
	reg := driver.NewRegistry()
	for _, id := range t41DriveIDs {
		caps := mock.DefaultCapability()
		caps.DriveID = id
		desc := driver.Descriptor{
			Meta: driver.Meta{
				ID: id, Name: id + "-mock", Version: "1.0.0",
				Tier: driver.TierCore, Category: driver.CategoryDomesticMain,
				AuthKinds: []model.AuthKind{model.AuthKindBasicAuth},
			},
			Caps: caps,
			Factory: func() driver.Driver {
				// 每账号独立实例：seed 只有本驱动的 marker 文件。
				return mock.New(mock.Options{
					Caps: caps,
					InitialFiles: []mock.SeedFile{
						{Path: t41Marker(id), Content: []byte(id)},
					},
				})
			},
		}
		if err := reg.RegisterDescriptor(desc); err != nil {
			t.Fatalf("注册驱动 %s 失败: %v", id, err)
		}
	}
	spool := filepath.Join(dir, "spool")
	svc, err := New(Options{Store: db, Secrets: secrets, Registry: reg, SpoolDir: spool})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}

	accIDs := make(map[string]string, len(t41DriveIDs))
	now := time.Now().UnixMilli()
	for _, id := range t41DriveIDs {
		accID := "acc-" + id
		accIDs[id] = accID
		if err := db.UpsertDrive(context.Background(), id, id+"-mock", "1.0.0", mock.DefaultCapability()); err != nil {
			t.Fatalf("写入驱动镜像 %s 失败: %v", id, err)
		}
		if err := db.Accounts().Create(context.Background(), &model.Account{
			ID: accID, DriveID: id, Alias: accID, Status: model.AccountNormal,
			Nickname: accID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("创建账号 %s 失败: %v", accID, err)
		}
		// service.Driver 走 loadSettings：缺行会 STORE_NOT_FOUND，需写空配置行。
		if err := db.Settings().Set(context.Background(), accID, settingsScope, "{}"); err != nil {
			t.Fatalf("写账号配置 %s 失败: %v", accID, err)
		}
	}

	// 4 个同步盘：3 个双向 + 1 个盘符（winfsp_junction）引擎。
	for i, id := range t41DriveIDs {
		engine := model.EngineCFAPI
		if i == 3 {
			engine = model.EngineWinFspJunction // 第 4 个模拟映射盘符
		}
		root := &model.SyncRoot{
			ID: "root-" + id, AccountID: accIDs[id], CloudRelPath: "",
			LocalPath: filepath.Join(dir, "local", id),
			Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
			ConflictPolicy: model.ConflictKeepBoth, State: model.SyncRootActive,
			Engine: engine, CreatedAt: now, UpdatedAt: now,
		}
		if err := db.SyncRoots().Create(context.Background(), root); err != nil {
			t.Fatalf("创建同步盘 %s 失败: %v", root.ID, err)
		}
	}
	return svc, storeHarness{db: db, accIDs: accIDs}
}

// storeHarness 持有断言所需的 store 与账号映射（避免与 authsession_test 的辅助命名冲突）。
type storeHarness struct {
	db     store.Store
	accIDs map[string]string
}

// exerciseT41Account 对一个账号执行「列根 + 下载 marker + 上传 own + 再列根」，
// 断言云端只出现本账号的文件（零串扰）。并发安全：只读共享 store、写各自独立实例。
func exerciseT41Account(t *testing.T, svc *Service, accID, driveID string) error {
	t.Helper()
	ctx := context.Background()
	d, err := svc.Driver(ctx, accID)
	if err != nil {
		return fmt.Errorf("取驱动实例失败: %w", err)
	}

	// 1) 下载 marker，内容必须等于本 driveID。
	var buf bytes.Buffer
	marker := model.CloudPath{RelPath: t41Marker(driveID)}
	if err := d.Download(ctx, marker, &buf, driver.DownloadOptions{}); err != nil {
		return fmt.Errorf("下载 marker 失败: %w", err)
	}
	if got := buf.String(); got != driveID {
		return fmt.Errorf("marker 内容串号: got=%q want=%q", got, driveID)
	}

	// 2) 上传本账号专属文件。
	payload := []byte(driveID)
	sess := driver.UploadSession{
		Path: model.CloudPath{RelPath: t41Owned(driveID)}, Size: int64(len(payload)),
	}
	if _, err := d.Upload(ctx, sess, bytes.NewReader(payload)); err != nil {
		return fmt.Errorf("上传 own 失败: %w", err)
	}

	// 3) 再列根：必须恰好看到本账号的 marker + own，绝无其他账号文件。
	res, err := d.List(ctx, model.CloudPath{}, model.Page{})
	if err != nil {
		return fmt.Errorf("列根失败: %w", err)
	}
	seen := make(map[string]bool, len(res.Entries))
	for _, e := range res.Entries {
		seen[e.Name] = true
	}
	if !seen[t41Marker(driveID)] || !seen[t41Owned(driveID)] {
		return fmt.Errorf("本账号文件缺失: seen=%v", seen)
	}
	for _, other := range t41DriveIDs {
		if other == driveID {
			continue
		}
		if seen[t41Marker(other)] || seen[t41Owned(other)] {
			return fmt.Errorf("串号：账号 %s 看到了 %s 的文件: seen=%v", driveID, other, seen)
		}
	}
	return nil
}

// TestT41FourDriverPairwiseIsolation 覆盖 6 组两两组合，每组双账号并发互不干扰。
func TestT41FourDriverPairwiseIsolation(t *testing.T) {
	type pair struct{ a, b int }
	pairs := []pair{{0, 1}, {0, 2}, {0, 3}, {1, 2}, {1, 3}, {2, 3}}
	for _, p := range pairs {
		idA, idB := t41DriveIDs[p.a], t41DriveIDs[p.b]
		t.Run(idA+"_x_"+idB, func(t *testing.T) {
			svc, h := newT41CrossService(t)
			accA, accB := h.accIDs[idA], h.accIDs[idB]

			// 双账号并发：用 errCh 收集，避免 t.Fatal 在 goroutine 中误用。
			errCh := make(chan error, 2)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				errCh <- exerciseT41Account(t, svc, accA, idA)
			}()
			go func() {
				defer wg.Done()
				errCh <- exerciseT41Account(t, svc, accB, idB)
			}()
			wg.Wait()
			close(errCh)
			for err := range errCh {
				if err != nil {
					t.Fatalf("并发交叉失败: %v", err)
				}
			}

			// 同步盘归属：4 个 root 的 AccountID 必须与 driveID 一一对应。
			ctx := context.Background()
			for _, id := range t41DriveIDs {
				root, err := h.db.SyncRoots().Get(ctx, "root-"+id)
				if err != nil {
					t.Fatalf("读同步盘 %s 失败: %v", id, err)
				}
				if root.AccountID != h.accIDs[id] {
					t.Fatalf("同步盘 %s 归属错误: %s != %s", id, root.AccountID, h.accIDs[id])
				}
			}
		})
	}
}

// TestT41MockMultiSpaceScenario 覆盖 UAT-22 前半的工程可证部分：
// mock 驱动声明个人云 + 家庭云（只读）双根，路径段稳定、跨空间种子不串。
func TestT41MockMultiSpaceScenario(t *testing.T) {
	ctx := context.Background()
	multi := mock.New(mock.Options{
		Spaces: []model.SpaceSpec{
			{ID: "personal", Kind: model.SpacePersonal, DisplayName: "个人云", PathSegment: "个人云", QuotaScoped: true},
			{ID: "family", Kind: model.SpaceFamily, DisplayName: "幸福家庭", PathSegment: "家庭云", Readonly: true, QuotaScoped: true},
		},
		InitialFiles: []mock.SeedFile{
			{Path: "个人云/shared.txt", Content: []byte("personal-content")},
			{Path: "家庭云/shared.txt", Content: []byte("family-content")},
		},
	})
	spaces, err := multi.Spaces(ctx)
	if err != nil {
		t.Fatalf("Spaces 失败: %v", err)
	}
	if len(spaces) != 2 {
		t.Fatalf("期望双空间，实际 %d", len(spaces))
	}
	readonly := map[string]bool{}
	for _, s := range spaces {
		readonly[s.ID] = s.Readonly || s.State == model.SpaceStateReadonly
		if s.ID == "family" && s.PathSegment != "家庭云" {
			t.Fatalf("家庭云路径段漂移: %q", s.PathSegment)
		}
	}
	if !readonly["family"] || readonly["personal"] {
		t.Fatalf("只读态错误: %v", readonly)
	}

	// 两个空间各有一份 shared.txt，内容各自独立（等价 UAT-22「两处各建同名文件」）。
	for space, want := range map[string]string{"个人云": "personal-content", "家庭云": "family-content"} {
		var buf bytes.Buffer
		if err := multi.Download(ctx, model.CloudPath{RelPath: space + "/shared.txt"}, &buf, driver.DownloadOptions{}); err != nil {
			t.Fatalf("下载 %s/shared.txt 失败: %v", space, err)
		}
		if got := buf.String(); got != want {
			t.Fatalf("%s/shared.txt 内容串号: got=%q want=%q", space, got, want)
		}
	}
}
