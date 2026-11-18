// SPDX-License-Identifier: AGPL-3.0-or-later
// obj/storage/conf 的单元测试与元数据桩首屏预算测试（§5.2 验收）。
package alistadapter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	alistop "github.com/cloudsync/drive/third_party/alist/core/op"
	alistutils "github.com/cloudsync/drive/third_party/alist/pkg/utils"
)

// ---- obj.go 转换 ----

func TestObjToEntryHashPriority(t *testing.T) {
	// md5 优先。
	o1 := &alistmodel.Object{
		Name: "a.txt", Size: 3, IsFolder: false,
		Modified: time.Unix(100, 0), Ctime: time.Unix(50, 0),
		HashInfo: alistutils.NewHashInfoByMap(map[*alistutils.HashType]string{
			alistutils.SHA1: "sha1value000000000000000000000",
			alistutils.MD5:  "md5value0000000000000000000000",
		}),
	}
	e1 := objToEntry(o1)
	if e1.HashAlgo != "md5" || e1.Hash != "md5value0000000000000000000000" {
		t.Errorf("md5 应优先: algo=%q", e1.HashAlgo)
	}
	// 只有 sha1。
	o2 := &alistmodel.Object{
		Name: "b.bin", Size: 3, IsFolder: false,
		Modified: time.Unix(100, 0),
		HashInfo: alistutils.NewHashInfo(alistutils.SHA1, "sha1value000000000000000000000"),
	}
	e2 := objToEntry(o2)
	if e2.HashAlgo != "sha1" {
		t.Errorf("回落 sha1: algo=%q", e2.HashAlgo)
	}
	// 无哈希。
	o3 := &alistmodel.Object{Name: "c", Size: 0, IsFolder: false, Modified: time.Unix(100, 0)}
	if e3 := objToEntry(o3); e3.Hash != "" || e3.HashAlgo != "" {
		t.Errorf("无哈希应为空: %+v", e3)
	}
	if e := objToEntry(nil); e.Name != "" || e.Hash != "" || e.HashAlgo != "" {
		t.Errorf("nil Obj 应返回零值语义: %+v", e)
	}
}

func TestDirObjNormalization(t *testing.T) {
	// P0 九轮：dirObj 的 ID 由解析层提供（ID 型驱动 != 路径）；空 ID 回落路径。
	root := dirObj("", "")
	if root.Path != "/" || root.Name != "/" || !root.IsFolder || root.ID != "/" {
		t.Errorf("根目录对象（空 ID 回落路径）: %+v", root)
	}
	if got := dirObj("", "-11"); got.ID != "-11" {
		t.Errorf("根目录对象（驱动 ID）: %+v", got)
	}
	sub := dirObj("docs/sub", "888")
	if sub.Path != "docs/sub" || sub.Name != "sub" || sub.ID != "888" {
		t.Errorf("子目录对象: %+v", sub)
	}
	if joinRel(dirObj("docs", "7"), "a.txt") != "docs/a.txt" {
		t.Errorf("joinRel 子目录: %q", joinRel(dirObj("docs", "7"), "a.txt"))
	}
	// 根目录（"/"） denormalize 后为空，拼接结果即子名本身（adapter 风格）。
	if joinRel(dirObj("", "-11"), "a.txt") != "a.txt" {
		t.Errorf("joinRel 根目录: %q", joinRel(dirObj("", "-11"), "a.txt"))
	}
	if joinRelStr("/", "a.txt") != "a.txt" || joinRelStr("docs", "b") != "docs/b" {
		t.Error("joinRelStr 拼接错误")
	}
}

func TestEntryToObjIdentityBridge(t *testing.T) {
	// CloudID 保真：有 CloudID 用 CloudID。
	e := model.CloudEntry{CloudID: "cloud-42", Name: "a.txt", IsDir: false, Size: 10}
	o := entryToObj(e, "docs/a.txt")
	if o.ID != "cloud-42" || o.Path != "docs/a.txt" {
		t.Errorf("身份桥接错误: %+v", o)
	}
	// CloudID 为空：回落到路径（路径型驱动的 ID 即路径）。
	e2 := model.CloudEntry{Name: "b.txt", IsDir: false}
	o2 := entryToObj(e2, "docs/b.txt")
	if o2.ID != "docs/b.txt" {
		t.Errorf("CloudID 缺失应回落到路径: %q", o2.ID)
	}
}

// ---- conf.go Freeze ----

func TestFreezeConfIdempotent(t *testing.T) {
	s1 := FreezeConf("D:\\tmp\\cs", false)
	s2 := FreezeConf("E:\\other", true) // 后续调用参数被忽略
	if s1 != s2 {
		t.Errorf("FreezeConf 应幂等: %v vs %v", s1, s2)
	}
	if FrozenConf().TempDir != s1.TempDir {
		t.Errorf("FrozenConf 应返回首帧快照")
	}
	if DefaultTempDir() == "" {
		t.Errorf("DefaultTempDir 不应为空")
	}
}

func TestInjectSettingItems(t *testing.T) {
	InjectSettingItems([]alistmodel.SettingItem{
		{Key: "test_only_key", Value: "42", Type: "number"},
	})
	// 经 op_minimal 读取（指针返回语义对齐上游）。
	it, err := alistop.GetSettingItemByKey("test_only_key")
	if err != nil || it == nil || it.Value != "42" {
		t.Errorf("设置项注入失败: %v %v", it, err)
	}
}

// ---- storage.go ----

func TestBuildStorageCredentialPriority(t *testing.T) {
	cfg := model.AccountConfig{
		Settings:    map[string]string{"username": "from-settings", "type": "family"},
		Credentials: map[string]string{"user": "from-cred"},
	}
	add := &fakeAddition{Username: "default", Password: "p", RootID: "-11", Type: "personal"}
	st, err := BuildStorage("189CloudPC", "/189/acc-1", "acc-1", add, cfg)
	if err != nil {
		t.Fatalf("BuildStorage 失败: %v", err)
	}
	if st.MountPath != "/189/acc-1" || st.Driver != "189CloudPC" {
		t.Errorf("Storage 元字段错误: %+v", st)
	}
	var fields map[string]string
	if err := json.Unmarshal([]byte(st.Addition), &fields); err != nil {
		t.Fatalf("Addition 非法: %v", err)
	}
	// 凭证 > Settings > 默认。
	if fields["username"] != "from-cred" {
		t.Errorf("凭证应优先于 Settings: %q", fields["username"])
	}
	if fields["type"] != "family" {
		t.Errorf("Settings 注入错误: %q", fields["type"])
	}
	if fields["root_folder_id"] != "-11" {
		t.Errorf("Addition 默认值应保留: %q", fields["root_folder_id"])
	}
}

// ---- stub.go：元数据桩与首屏预算（§5.2 验收） ----

func TestStubDescriptorsValidate(t *testing.T) {
	for _, d := range []driver.Descriptor{Stub189(), Stub189PC()} {
		if d.MetadataOnly != true {
			t.Errorf("%s 桩必须 MetadataOnly", d.Meta.ID)
		}
		if d.Factory != nil {
			t.Errorf("%s 桩不得提供 Factory", d.Meta.ID)
		}
		if d.Meta.Provenance.License != driver.LicenseAGPL3 {
			t.Errorf("%s 许可证必须是 AGPL-3.0-or-later", d.Meta.ID)
		}
		if d.Meta.Provenance.Host != driver.HostAlistHost {
			t.Errorf("%s Host 必须是 alist_host", d.Meta.ID)
		}
		if d.Meta.Provenance.Origin != driver.OriginThirdParty || !d.Meta.Provenance.Derived {
			t.Errorf("%s provenance 必须是 third_party 派生", d.Meta.ID)
		}
		// 注册期强校验（能力自洽性）必须通过。
		reg := driver.NewRegistry()
		if err := reg.RegisterDescriptor(d); err != nil {
			t.Errorf("%s 注册校验失败: %v", d.Meta.ID, err)
		}
		// 元数据桩不得实例化。
		if _, err := reg.New(context.Background(), model.AccountConfig{DriveID: d.Meta.ID}); err == nil {
			t.Errorf("%s 元数据桩不应可实例化", d.Meta.ID)
		}
	}
}

func TestRegisterStubs(t *testing.T) {
	reg := driver.NewRegistry()
	if err := RegisterStubs(reg); err != nil {
		t.Fatalf("RegisterStubs 失败: %v", err)
	}
	// T-37 起 "189" 由真实驱动（alist189dual，含 Factory）注册，本包只注册
	// 189pc 展示桩（Stub189() 保留为可独立调用的声明，见 TestStubDescriptorsValidate）。
	if !reg.Has(DriverID189PC) {
		t.Errorf("189pc 桩未注册: %v", reg.List())
	}
	if reg.Has(DriverID189) {
		t.Errorf("189 桩不应再由本包注册（真实驱动在 alist189dual）")
	}
	// 重复注册必须报错（注册表防撞语义）。
	if err := RegisterStubs(reg); err == nil {
		t.Errorf("重复注册应报错")
	}
}

func TestStubFirstScreenBudget(t *testing.T) {
	// §5.2 验收：桩注册 + 能力矩阵导出 首屏 ≤8ms、矩阵 ≤80KB。
	start := time.Now()
	reg := driver.NewRegistry()
	if err := RegisterStubs(reg); err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	raw, err := reg.MatrixJSON()
	if err != nil {
		t.Fatalf("矩阵导出失败: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 8*time.Millisecond {
		t.Errorf("首屏注册耗时 %v 超过 8ms 预算", elapsed)
	}
	if len(raw) > 80*1024 {
		t.Errorf("矩阵体积 %d 字节超过 80KB 预算", len(raw))
	}
	if !strings.Contains(string(raw), `"id": "189pc"`) {
		t.Errorf("矩阵应包含 189pc 桩")
	}
}

func BenchmarkStubFirstScreen(b *testing.B) {
	for i := 0; i < b.N; i++ {
		reg := driver.NewRegistry()
		if err := RegisterStubs(reg); err != nil {
			b.Fatal(err)
		}
		if _, err := reg.MatrixJSON(); err != nil {
			b.Fatal(err)
		}
	}
}
