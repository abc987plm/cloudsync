// SPDX-License-Identifier: AGPL-3.0-or-later
// space_test.go —— 双空间互不干扰（验收②）与家庭云 10 类写操作本地拦截（验收⑤）。
package alist189dual

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// routeFace 是「按空间段路由到不同 httptest 服务器」的假协议面：
// 个人云请求命中 personalSrv、家庭云请求命中 familySrv（验收② 的路径断言对象）。
type routeFace struct {
	dualFakeBase
	personalHits atomic.Int32
	familyHits   atomic.Int32
}

func (f *routeFace) route(rel string) *atomic.Int32 {
	sid, _, _ := spaceOfPath(rel)
	if sid == SpaceIDFamily {
		return &f.familyHits
	}
	return &f.personalHits
}

func (f *routeFace) List(_ context.Context, p model.CloudPath, _ model.Page) (*model.ListResult, error) {
	f.route(p.RelPath).Add(1)
	return &model.ListResult{}, nil
}

func (f *routeFace) Stat(_ context.Context, p model.CloudPath) (*model.CloudEntry, error) {
	f.route(p.RelPath).Add(1)
	return &model.CloudEntry{Name: segOf(p.RelPath)}, nil
}

func (f *routeFace) Mkdir(_ context.Context, p model.CloudPath, name string) (*model.CloudEntry, error) {
	f.route(p.RelPath).Add(1)
	return &model.CloudEntry{Name: name}, nil
}

func (f *routeFace) Move(context.Context, model.CloudPath, model.CloudPath) error {
	return nil
}

func (f *routeFace) Copy(context.Context, model.CloudPath, model.CloudPath) error {
	return nil
}

func (f *routeFace) Delete(_ context.Context, p model.CloudPath, _ driver.DeleteOptions) error {
	f.route(p.RelPath).Add(1)
	return nil
}

func (f *routeFace) Upload(_ context.Context, sess driver.UploadSession, _ io.ReaderAt) (*model.CloudEntry, error) {
	f.route(sess.Path.RelPath).Add(1)
	return &model.CloudEntry{}, nil
}

func (f *routeFace) CreateUploadSession(_ context.Context, p model.CloudPath, _ int64, _ model.Plan) (model.UploadSessionData, error) {
	f.route(p.RelPath).Add(1)
	return model.UploadSessionData{CloudPath: p.RelPath}, nil
}

func (f *routeFace) ResumeUploadSession(_ context.Context, _ model.UploadSessionData, p model.CloudPath, _ int64) (bool, error) {
	f.route(p.RelPath).Add(1)
	return true, nil
}

func (f *routeFace) PutPart(_ context.Context, d model.UploadSessionData, _ int32, _ int64, _ []byte) (string, error) {
	f.route(d.CloudPath).Add(1)
	return "etag", nil
}

func (f *routeFace) CompleteUpload(_ context.Context, d model.UploadSessionData) (*model.CloudEntry, error) {
	f.route(d.CloudPath).Add(1)
	return &model.CloudEntry{}, nil
}

func (f *routeFace) AbortUpload(_ context.Context, d model.UploadSessionData) error {
	f.route(d.CloudPath).Add(1)
	return nil
}

// newRoutingDriver 构造一个面为 routeFace 的门面（Init 落 PC_Ready）。
func newRoutingDriver(t *testing.T) (*DualDriver, *routeFace) {
	t.Helper()
	face := &routeFace{}
	dd := New(Options{
		PCFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return face, nil
		},
		WebFactory: func(context.Context, model.AccountConfig) (driver.Driver, error) {
			return &okFace{}, nil
		},
		Now: newClock().Now,
	})
	cfg := model.AccountConfig{AccountID: "acc-space", DriveID: DriveID, Alias: "双空间号"}
	if err := dd.Init(context.Background(), cfg); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	return dd, face
}

// TestDualSpacesNoCrosstalk 验收②：个人云/家庭云两空间各自 List/Stat 无串扰
// （路径断言各命中各自资源面；Spaces() 声明两根并列）。
func TestDualSpacesNoCrosstalk(t *testing.T) {
	dd, face := newRoutingDriver(t)
	ctx := context.Background()

	// ① Spaces() 返回并列双根（家庭云只读徽标；家庭云可用性探测命中 family 面 1 次）。
	sps, err := dd.Spaces(ctx)
	if err != nil {
		t.Fatalf("Spaces 失败: %v", err)
	}
	if len(sps) != 2 {
		t.Fatalf("并列根 = %d, 期望 2", len(sps))
	}
	if sps[0].ID != SpaceIDPersonal || sps[1].ID != SpaceIDFamily {
		t.Fatalf("并列根顺序/ID 不符: %s,%s", sps[0].ID, sps[1].ID)
	}
	if sps[1].Readonly != true {
		t.Fatalf("家庭云应只读（P0 裁决）")
	}
	if n := face.familyHits.Load(); n != 1 {
		t.Fatalf("Spaces 家庭云可用性探测应命中 family 面 1 次, 实际 %d", n)
	}
	if n := face.personalHits.Load(); n != 0 {
		t.Fatalf("Spaces 不应触碰个人云面, 实际 %d", n)
	}

	// ② 个人云操作只命中个人云资源面（family 计数保持 1，无串扰）。
	for i := 0; i < 3; i++ {
		if _, err := dd.List(ctx, model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal + "/相册/" + string(rune('a'+i))}, model.Page{Limit: 1}); err != nil {
			t.Fatalf("个人云 List %d 失败: %v", i, err)
		}
	}
	if _, err := dd.Stat(ctx, model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal + "/账单.xlsx"}); err != nil {
		t.Fatalf("个人云 Stat 失败: %v", err)
	}
	if n := face.personalHits.Load(); n != 4 {
		t.Fatalf("个人云资源面命中 = %d, 期望 4", n)
	}
	if n := face.familyHits.Load(); n != 1 {
		t.Fatalf("个人云操作串扰到家庭云资源面 %d 次（验收②违反）", n-1)
	}

	// ③ 家庭云浏览操作（List/Stat 允许）只命中家庭云资源面。
	if _, err := dd.List(ctx, model.CloudPath{Drive: DriveID, RelPath: SegmentFamily + "/共享照片"}, model.Page{Limit: 1}); err != nil {
		t.Fatalf("家庭云 List 失败: %v", err)
	}
	if _, err := dd.Stat(ctx, model.CloudPath{Drive: DriveID, RelPath: SegmentFamily + "/全家福.jpg"}); err != nil {
		t.Fatalf("家庭云 Stat 失败: %v", err)
	}
	if n := face.familyHits.Load(); n != 3 {
		t.Fatalf("家庭云资源面命中 = %d, 期望 3（1 探测 + 2 浏览）", n)
	}
}

// TestFamilyWriteBlockedLocally 验收⑤：家庭云 10 类写操作本地拦截（云端请求数 = 0）。
func TestFamilyWriteBlockedLocally(t *testing.T) {
	dd, face := newRoutingDriver(t)
	ctx := context.Background()

	famFile := model.CloudPath{Drive: DriveID, RelPath: SegmentFamily + "/a.txt"}
	famDir := model.CloudPath{Drive: DriveID, RelPath: SegmentFamily + "/新建目录"}
	sessData := model.UploadSessionData{CloudPath: SegmentFamily + "/a.txt"}

	// 10 类写操作逐一触发（WriteOps 清单即验收清单）：
	writeResults := []error{
		guardErr2(dd.Upload(ctx, driver.UploadSession{Path: famFile}, nil)), // ①
		guardErr2(dd.CreateUploadSession(ctx, famFile, 100, model.Plan{})),  // ②
		guardErr2(dd.ResumeUploadSession(ctx, sessData, famFile, 100)),      // ③
		guardErr2(dd.PutPart(ctx, sessData, 1, 0, []byte("x"))),             // ④
		guardErr2(dd.CompleteUpload(ctx, sessData)),                         // ⑤
		guardErr1(dd.AbortUpload(ctx, sessData)),                            // ⑥
		guardErr2(dd.Mkdir(ctx, famDir, "x")),                               // ⑦
		guardErr1(dd.Move(ctx, famFile, famDir)),                            // ⑧
		guardErr1(dd.Copy(ctx, famFile, famDir)),                            // ⑨
		guardErr1(dd.Delete(ctx, famFile, driver.DeleteOptions{})),          // ⑩
	}
	for i, err := range writeResults {
		if err == nil {
			t.Fatalf("写操作 %d（%s）应被本地拦截", i+1, WriteOps[i])
		}
		ae, ok := model.AsAppError(err)
		if !ok || ae.Code != model.CodePermReadonly {
			t.Fatalf("写操作 %d 错误码 = %v, 期望 PERM_READONLY", i+1, err)
		}
	}

	// 云端请求数 = 0（验收⑤核心断言）：两个资源面的计数都是 0。
	if n := face.personalHits.Load() + face.familyHits.Load(); n != 0 {
		t.Fatalf("家庭云写操作产生 %d 次底层请求（验收⑤违反：应全部本地拦截）", n)
	}

	// 对照组：个人云写操作照常穿透到面（拦截只针对只读空间）。
	if _, err := dd.Mkdir(ctx, model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal + "/新建目录"}, "x"); err != nil {
		t.Fatalf("个人云 Mkdir 不应被拦截: %v", err)
	}
	if n := face.personalHits.Load(); n != 1 {
		t.Fatalf("个人云 Mkdir 应命中资源面 1 次, 实际 %d", n)
	}
}

// TestPersonalWriteAllowed 个人云 10 类写操作全部放行（拦截清单只含家庭云）。
func TestPersonalWriteAllowed(t *testing.T) {
	dd, face := newRoutingDriver(t)
	ctx := context.Background()

	pFile := model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal + "/a.txt"}
	pDir := model.CloudPath{Drive: DriveID, RelPath: SegmentPersonal + "/新建目录"}
	sessData := model.UploadSessionData{CloudPath: SegmentPersonal + "/a.txt"}

	if _, err := dd.Upload(ctx, driver.UploadSession{Path: pFile}, nil); err != nil {
		t.Fatalf("① Upload: %v", err)
	}
	if _, err := dd.CreateUploadSession(ctx, pFile, 100, model.Plan{}); err != nil {
		t.Fatalf("② CreateUploadSession: %v", err)
	}
	if ok, err := dd.ResumeUploadSession(ctx, sessData, pFile, 100); err != nil || !ok {
		t.Fatalf("③ ResumeUploadSession: %v", err)
	}
	if _, err := dd.PutPart(ctx, sessData, 1, 0, []byte("x")); err != nil {
		t.Fatalf("④ PutPart: %v", err)
	}
	if _, err := dd.CompleteUpload(ctx, sessData); err != nil {
		t.Fatalf("⑤ CompleteUpload: %v", err)
	}
	if err := dd.AbortUpload(ctx, sessData); err != nil {
		t.Fatalf("⑥ AbortUpload: %v", err)
	}
	if _, err := dd.Mkdir(ctx, pDir, "x"); err != nil {
		t.Fatalf("⑦ Mkdir: %v", err)
	}
	if err := dd.Move(ctx, pFile, pDir); err != nil {
		t.Fatalf("⑧ Move: %v", err)
	}
	if err := dd.Copy(ctx, pFile, pDir); err != nil {
		t.Fatalf("⑨ Copy: %v", err)
	}
	if err := dd.Delete(ctx, pFile, driver.DeleteOptions{}); err != nil {
		t.Fatalf("⑩ Delete: %v", err)
	}
	if n := face.familyHits.Load(); n != 0 {
		t.Fatalf("个人云操作串扰到家庭云: %d", n)
	}
}

// ---- 小适配（error 返回面统一为单值，便于表驱动断言）----

func guardErr2(_ any, err error) error { return err }

func guardErr1(err error) error { return err }
