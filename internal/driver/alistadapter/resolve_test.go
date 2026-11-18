// SPDX-License-Identifier: AGPL-3.0-or-later
// resolve_test.go —— 路径 → 驱动 ID 解析（P0 九轮）。
//
// 用 ID 型 fake（DefaultRoot="-11"，List 按 GetID 查表）锁定：
//   - 根传 DefaultRoot；子路径逐级解析（先列祖先、按名匹配、下钻）；
//   - 缓存命中后不再调用驱动；List 成功自动缓存子项；
//   - 路径型驱动（DefaultRoot 为空）行为不变（ID=路径）。
package alistadapter

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
)

// idFakeDriver 是 ID 型 alist 驱动假实现：folderID → children。
type idFakeDriver struct {
	alistmodel.Storage
	addition fakeAddition
	children map[string][]alistmodel.Obj
	listIDs  []string // 每次 List 收到的 dir.GetID()
	removed  []string // Remove 收到的 obj.GetID()
}

func newIDFakeDriver() *idFakeDriver {
	return &idFakeDriver{children: map[string][]alistmodel.Obj{}}
}

func (f *idFakeDriver) Config() alistdriver.Config {
	return alistdriver.Config{Name: "IDCloud", DefaultRoot: "-11"}
}
func (f *idFakeDriver) GetAddition() alistdriver.Additional { return &f.addition }
func (f *idFakeDriver) SetStorage(st alistmodel.Storage)    { f.Storage = st }
func (f *idFakeDriver) Init(context.Context) error          { return nil }
func (f *idFakeDriver) Drop(context.Context) error          { return nil }
func (f *idFakeDriver) List(_ context.Context, dir alistmodel.Obj, _ alistmodel.ListArgs) ([]alistmodel.Obj, error) {
	f.listIDs = append(f.listIDs, dir.GetID())
	return f.children[dir.GetID()], nil
}
func (f *idFakeDriver) Remove(_ context.Context, obj alistmodel.Obj) error {
	f.removed = append(f.removed, obj.GetID())
	return nil
}
func (f *idFakeDriver) Link(_ context.Context, file alistmodel.Obj, _ alistmodel.LinkArgs) (*alistmodel.Link, error) {
	return &alistmodel.Link{URL: "https://example.com/" + file.GetID()}, nil
}

// newIDAdapter 直接构造已 Init 形态的 Adapter（同包可置内部字段）。
func newIDAdapter(drv alistdriver.Driver, rootID string) *Adapter {
	a := New(Options{Meta: driver.Meta{ID: "idcloud"}, Caps: model.Capability{}})
	a.now = time.Now
	a.drv = drv
	a.cfg = model.AccountConfig{DriveID: "idcloud", AccountID: "a"}
	a.rootID = rootID
	a.idByPath = map[string]string{}
	if rootID != "" {
		a.idByPath["/"] = rootID
	}
	return a
}

// seedID 种入父子目录结构：根(-11) → docs(101)/f0.txt(id-f0)；docs(101) → sub(202)/a.txt(id-a)。
func seedID(f *idFakeDriver) {
	f.children["-11"] = []alistmodel.Obj{
		fakeObj("101", "docs", "docs", 0, true),
		fakeObj("id-f0", "f0.txt", "f0.txt", 1, false),
	}
	f.children["101"] = []alistmodel.Obj{
		fakeObj("202", "docs/sub", "sub", 0, true),
		fakeObj("id-a", "docs/a.txt", "a.txt", 2, false),
	}
	f.children["202"] = []alistmodel.Obj{
		fakeObj("id-b", "docs/sub/b.txt", "b.txt", 3, false),
	}
}

// TestResolveRootUsesDefaultRoot 根路径 → DefaultRoot；子路径逐级解析。
func TestResolveRootUsesDefaultRoot(t *testing.T) {
	f := newIDFakeDriver()
	seedID(f)
	a := newIDAdapter(f, "-11")
	ctx := context.Background()

	id, err := a.resolveObjID(ctx, "")
	if err != nil || id != "-11" {
		t.Fatalf("根 ID 应为 DefaultRoot: id=%q err=%v", id, err)
	}
	// 根命中缓存，不应 List。
	if len(f.listIDs) != 0 {
		t.Fatalf("根不应触发 List: %v", f.listIDs)
	}

	// /docs：从根列一次，按名匹配 → 101。
	id, err = a.resolveObjID(ctx, "docs")
	if err != nil || id != "101" {
		t.Fatalf("docs ID 解析错误: id=%q err=%v", id, err)
	}
	if len(f.listIDs) != 1 || f.listIDs[0] != "-11" {
		t.Fatalf("应以根 ID 列目录: %v", f.listIDs)
	}
	// 再解析命中缓存，零新请求。
	if id, _ := a.resolveObjID(ctx, "docs"); id != "101" || len(f.listIDs) != 1 {
		t.Fatalf("缓存未命中: id=%q lists=%v", id, f.listIDs)
	}

	// /docs/sub：根已缓存 → 只需列 docs(101) → 202。
	id, err = a.resolveObjID(ctx, "docs/sub")
	if err != nil || id != "202" {
		t.Fatalf("docs/sub ID 解析错误: id=%q err=%v", id, err)
	}
	// 逐级：根(-11) 已缓存仍会按需列一次以刷新子项，再以 docs(101) 下钻。
	if last := f.listIDs[len(f.listIDs)-1]; last != "101" {
		t.Fatalf("第二阶段应用 101 列目录: %v", f.listIDs)
	}
}

// TestResolveMissingPath 路径不存在 → CLOUD_NOT_FOUND。
func TestResolveMissingPath(t *testing.T) {
	f := newIDFakeDriver()
	seedID(f)
	a := newIDAdapter(f, "-11")
	_, err := a.resolveObjID(context.Background(), "nope/deep")
	if model.CodeOf(err) != model.CodeCloudNotFound {
		t.Fatalf("不存在路径应 CLOUD_NOT_FOUND: %v", err)
	}
}

// TestListPassesResolvedID List 必须把解析后的 ID 传给驱动（P0 九轮核心断言）。
func TestListPassesResolvedID(t *testing.T) {
	f := newIDFakeDriver()
	seedID(f)
	a := newIDAdapter(f, "-11")
	ctx := context.Background()

	// List 根：驱动应收到 -11（而非 "/"）。
	res, err := a.List(ctx, model.CloudPath{}, model.Page{})
	if err != nil {
		t.Fatalf("List 根失败: %v", err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("根条目数: %d", len(res.Entries))
	}
	if f.listIDs[0] != "-11" {
		t.Fatalf("List 根应传 DefaultRoot，实际 %q", f.listIDs[0])
	}
	// List 子目录：先解析（缓存命中）再传 101。
	if _, err := a.List(ctx, model.CloudPath{Drive: "idcloud", Account: "a", RelPath: "docs"}, model.Page{}); err != nil {
		t.Fatalf("List docs 失败: %v", err)
	}
	if last := f.listIDs[len(f.listIDs)-1]; last != "101" {
		t.Fatalf("List docs 应传 101，实际 %q", last)
	}
	// 子项已被 List 缓存：直接解析文件 ID。
	id, err := a.resolveObjID(ctx, "docs/a.txt")
	if err != nil || id != "id-a" {
		t.Fatalf("文件 ID 缓存未生效: id=%q err=%v", id, err)
	}
}

// TestDeletePassesResolvedID Delete 用真实 ID（此前传路径）。
func TestDeletePassesResolvedID(t *testing.T) {
	f := newIDFakeDriver()
	seedID(f)
	a := newIDAdapter(f, "-11")
	ctx := context.Background()

	if err := a.Delete(ctx, model.CloudPath{Drive: "idcloud", Account: "a", RelPath: "docs/a.txt"}, driver.DeleteOptions{}); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	if len(f.removed) != 1 || f.removed[0] != "id-a" {
		t.Fatalf("Remove 应收到真实 ID: %v", f.removed)
	}
	// 删除后缓存条目移除：再解析需重新 List（缓存不再命中 id-a）。
	if _, ok := a.cachedID("docs/a.txt"); ok {
		t.Fatal("删除后缓存条目应清除")
	}
}

// TestPathDriverUnchanged 路径型驱动（DefaultRoot 为空）行为不变：ID=路径。
func TestPathDriverUnchanged(t *testing.T) {
	f := newIDFakeDriver()
	seedID(f)
	a := newIDAdapter(f, "") // 无 DefaultRoot

	id, err := a.resolveObjID(context.Background(), "docs/a.txt")
	if err != nil || id != "docs/a.txt" {
		t.Fatalf("路径型驱动应回落路径: id=%q err=%v", id, err)
	}
	if len(f.listIDs) != 0 {
		t.Fatalf("路径型驱动不应触发解析 List: %v", f.listIDs)
	}
}
