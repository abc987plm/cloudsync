// SPDX-License-Identifier: AGPL-3.0-or-later
// mock 契约测试：用 fake alist 驱动实现验证 Adapter 的逐方法转译。
// 不发真实网络请求（下载用 httptest 本地服务器）。
package alistadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	alisterrs "github.com/cloudsync/drive/third_party/alist/core/errs"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	alistutils "github.com/cloudsync/drive/third_party/alist/pkg/utils"
)

// fakeAddition 是 fake 驱动的 Addition 模板（字段名对齐 189 系列的 json tag）。
type fakeAddition struct {
	Username string `json:"username"`
	Password string `json:"password"`
	RootID   string `json:"root_folder_id"`
	Type     string `json:"type"`
}

// fakeObj 构造 fake 驱动返回的条目（复用 alist Object；路径用适配器约定：
// 相对路径不带前导 /，根为 "/"）。
func fakeObj(id, p, name string, size int64, isDir bool) *alistmodel.Object {
	return &alistmodel.Object{
		ID: id, Path: p, Name: name, Size: size, IsFolder: isDir,
		Modified: time.Unix(1700000000, 0),
		Ctime:    time.Unix(1690000000, 0),
		HashInfo: alistutils.NewHashInfo(alistutils.MD5, "d41d8cd98f00b204e9800998ecf8427e"),
	}
}

// fakeAlistDriver 是 alist driver.Driver + Reader 的 fake 实现。
// 可选写接口（MakeDir/Rename/Move/Copy/Remove/Put/Get）在本类型上实现；
// 需要"无写接口"形态的测试用 readerOnly 包装剔除。
type fakeAlistDriver struct {
	alistmodel.Storage // SetStorage/GetStorage 由嵌入实现

	addition fakeAddition
	// files 是 adapter 风格 dirKey（"" 为根）→ entries。
	files map[string][]alistmodel.Obj
	// objs 是 adapter 风格 path → obj（Getter 用）。
	objs map[string]alistmodel.Obj
	// links 是 ID → Link 的响应表。
	links map[string]*alistmodel.Link
	// lastLinkFile 记录最后一次 Link 收到的文件对象（身份断言用）。
	lastLinkFile alistmodel.Obj
	lastPutDir   alistmodel.Obj
	lastPutData  []byte
	// events 记录方法调用轨迹。
	events []string
	// errOn 是 op 名 → 注入错误。
	errOn map[string]error
}

func newFakeDriver() *fakeAlistDriver {
	return &fakeAlistDriver{
		files: map[string][]alistmodel.Obj{},
		objs:  map[string]alistmodel.Obj{},
		links: map[string]*alistmodel.Link{},
		errOn: map[string]error{},
	}
}

// seed 按 adapter 风格路径（"docs/a.txt"）种入条目。
func (f *fakeAlistDriver) seed(path string, obj *alistmodel.Object) {
	f.objs[path] = obj
	f.files[parentOf(path)] = append(f.files[parentOf(path)], obj)
}

// parentOf 返回 adapter 风格父目录键（根为 ""）。
func parentOf(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	return p[:i]
}

// ---- Meta ----

func (f *fakeAlistDriver) Config() alistdriver.Config          { return alistdriver.Config{Name: "FakeCloud"} }
func (f *fakeAlistDriver) GetAddition() alistdriver.Additional { return &f.addition }
func (f *fakeAlistDriver) SetStorage(st alistmodel.Storage)    { f.Storage = st }
func (f *fakeAlistDriver) Init(_ context.Context) error {
	f.events = append(f.events, "Init")
	return f.errOn["Init"]
}
func (f *fakeAlistDriver) Drop(_ context.Context) error {
	f.events = append(f.events, "Drop")
	return f.errOn["Drop"]
}

// ---- Reader ----

func (f *fakeAlistDriver) List(_ context.Context, dir alistmodel.Obj, _ alistmodel.ListArgs) ([]alistmodel.Obj, error) {
	key := dir.GetPath()
	if key == "/" {
		key = ""
	}
	f.events = append(f.events, "List:"+dir.GetPath())
	if err := f.errOn["List"]; err != nil {
		return nil, err
	}
	return f.files[key], nil
}

func (f *fakeAlistDriver) Link(_ context.Context, file alistmodel.Obj, _ alistmodel.LinkArgs) (*alistmodel.Link, error) {
	f.events = append(f.events, "Link:"+file.GetID())
	f.lastLinkFile = file
	if err := f.errOn["Link"]; err != nil {
		return nil, err
	}
	return f.links[file.GetID()], nil
}

// ---- Getter（可选）----

func (f *fakeAlistDriver) Get(_ context.Context, path string) (alistmodel.Obj, error) {
	f.events = append(f.events, "Get:"+path)
	o, ok := f.objs[path]
	if !ok {
		return nil, alisterrs.ObjectNotFound
	}
	return o, nil
}

// ---- 写接口（可选）----

func (f *fakeAlistDriver) MakeDir(_ context.Context, parentDir alistmodel.Obj, dirName string) (alistmodel.Obj, error) {
	f.events = append(f.events, "MakeDir:"+parentDir.GetPath()+"/"+dirName)
	if err := f.errOn["MakeDir"]; err != nil {
		return nil, err
	}
	return fakeObj("new-dir-id", joinFake(parentDir.GetPath(), dirName), dirName, 0, true), nil
}

func (f *fakeAlistDriver) Rename(_ context.Context, srcObj alistmodel.Obj, newName string) (alistmodel.Obj, error) {
	f.events = append(f.events, "Rename:"+srcObj.GetPath()+"->"+newName)
	if err := f.errOn["Rename"]; err != nil {
		return nil, err
	}
	return fakeObj(srcObj.GetID(), joinFake(parentOf(srcObj.GetPath()), newName), newName, srcObj.GetSize(), srcObj.IsDir()), nil
}

func (f *fakeAlistDriver) Move(_ context.Context, srcObj, dstDir alistmodel.Obj) (alistmodel.Obj, error) {
	f.events = append(f.events, "Move:"+srcObj.GetPath()+"->"+dstDir.GetPath())
	if err := f.errOn["Move"]; err != nil {
		return nil, err
	}
	return fakeObj(srcObj.GetID(), joinFake(dstDir.GetPath(), srcObj.GetName()), srcObj.GetName(), srcObj.GetSize(), srcObj.IsDir()), nil
}

func (f *fakeAlistDriver) Copy(_ context.Context, srcObj, dstDir alistmodel.Obj) (alistmodel.Obj, error) {
	f.events = append(f.events, "Copy:"+srcObj.GetPath()+"->"+dstDir.GetPath())
	if err := f.errOn["Copy"]; err != nil {
		return nil, err
	}
	return fakeObj("copy-id", joinFake(dstDir.GetPath(), srcObj.GetName()), srcObj.GetName(), srcObj.GetSize(), srcObj.IsDir()), nil
}

func (f *fakeAlistDriver) Remove(_ context.Context, obj alistmodel.Obj) error {
	f.events = append(f.events, "Remove:"+obj.GetPath())
	return f.errOn["Remove"]
}

func (f *fakeAlistDriver) Put(_ context.Context, dstDir alistmodel.Obj, file alistmodel.FileStreamer, up alistdriver.UpdateProgress) (alistmodel.Obj, error) {
	f.events = append(f.events, "Put:"+dstDir.GetPath()+"/"+file.GetName())
	if err := f.errOn["Put"]; err != nil {
		return nil, err
	}
	data, rerr := io.ReadAll(file)
	if rerr != nil {
		return nil, rerr
	}
	f.lastPutDir = dstDir
	f.lastPutData = data
	if up != nil {
		up(1.0) // 成功即回报 100%
	}
	return fakeObj("put-id", joinFake(dstDir.GetPath(), file.GetName()), file.GetName(), int64(len(data)), false), nil
}

func joinFake(dir, name string) string {
	if dir == "/" || dir == "" {
		return name
	}
	return dir + "/" + name
}

// ---- readerOnly：剔除全部写接口的包装（能力探测/退化路径测试用）----

type readerOnly struct{ fake *fakeAlistDriver }

func (r *readerOnly) Config() alistdriver.Config          { return r.fake.Config() }
func (r *readerOnly) GetStorage() *alistmodel.Storage     { return &r.fake.Storage }
func (r *readerOnly) SetStorage(st alistmodel.Storage)    { r.fake.SetStorage(st) }
func (r *readerOnly) GetAddition() alistdriver.Additional { return r.fake.GetAddition() }
func (r *readerOnly) Init(ctx context.Context) error      { return r.fake.Init(ctx) }
func (r *readerOnly) Drop(ctx context.Context) error      { return r.fake.Drop(ctx) }
func (r *readerOnly) List(ctx context.Context, d alistmodel.Obj, a alistmodel.ListArgs) ([]alistmodel.Obj, error) {
	return r.fake.List(ctx, d, a)
}
func (r *readerOnly) Link(ctx context.Context, f alistmodel.Obj, a alistmodel.LinkArgs) (*alistmodel.Link, error) {
	return r.fake.Link(ctx, f, a)
}

// ---- Adapter 构造 helper ----

func testMeta(id string) driver.Meta {
	return driver.Meta{
		ID: id, Name: "Fake", Version: "1.0.0",
		AuthKinds:  []model.AuthKind{model.AuthKindBasicAuth},
		Tier:       driver.TierOptional,
		Category:   driver.CategoryDomesticMain,
		RiskLevel:  model.RiskMedium,
		Credential: model.CredentialPolicy{Kind: model.CredSessionCookie, RequiresProbe: true},
	}
}

func testConfig() model.AccountConfig {
	return model.AccountConfig{
		AccountID: "acc-1",
		DriveID:   "fake",
		Alias:     "测试",
		Settings:  map[string]string{"type": "personal"},
		Credentials: map[string]string{
			"user": "13800000000",
			"pass": "s3cret",
		},
	}
}

// newAdapterWith 构造已 Init 的适配器。
func newAdapterWith(t *testing.T, d alistdriver.Driver) *Adapter {
	t.Helper()
	a := New(Options{
		Meta:     testMeta("fake"),
		Caps:     DefaultCapability(testMeta("fake")),
		NewAlist: func() alistdriver.Driver { return d },
		TempDir:  t.TempDir(),
	})
	if err := a.Init(context.Background(), testConfig()); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	return a
}

// cpath 构造 CloudPath。
func cpath(rel string) model.CloudPath {
	return model.CloudPath{Drive: "fake", Account: "acc-1", RelPath: rel}
}

// ---- ① Init：Storage 合成与凭证注入 ----

func TestAdapterInitSynthesizesStorage(t *testing.T) {
	fake := newFakeDriver()
	newAdapterWith(t, fake)

	if fake.Storage.Driver != "FakeCloud" {
		t.Errorf("Storage.Driver = %q, 期望 FakeCloud", fake.Storage.Driver)
	}
	if fake.Storage.MountPath != "/fake/acc-1" {
		t.Errorf("Storage.MountPath = %q, 期望 /fake/acc-1", fake.Storage.MountPath)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(fake.Storage.Addition), &fields); err != nil {
		t.Fatalf("Addition 非法 JSON: %v", err)
	}
	// 凭证别名注入：user→username、pass→password。
	if fields["username"] != "13800000000" {
		t.Errorf("username = %v, 期望 13800000000（凭证覆盖）", fields["username"])
	}
	if fields["password"] != "s3cret" {
		t.Errorf("password = %v, 期望 s3cret（凭证覆盖）", fields["password"])
	}
	// Settings 同名键注入：type → type。
	if fields["type"] != "personal" {
		t.Errorf("type = %v, 期望 personal（Settings 注入）", fields["type"])
	}
	// 未声明的 Settings 键不得注入（防 typo）。
	if _, ok := fields["nonexistent_key"]; ok {
		t.Errorf("未声明的 Settings 键被注入 Addition")
	}
}

// ---- ② List：条目转译 + 游标语义 ----

func TestAdapterListTranslation(t *testing.T) {
	fake := newFakeDriver()
	// seed 的父目录键按 adapter 风格："docs/a.txt" 的父键是 "docs"。
	fake.seed("docs/a.txt", fakeObj("file-1", "docs/a.txt", "a.txt", 42, false))
	fake.seed("docs/b.bin", fakeObj("file-2", "docs/b.bin", "b.bin", 7, false))
	a := newAdapterWith(t, fake)

	res, err := a.List(context.Background(), cpath("docs"), model.Page{})
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("条目数 = %d, 期望 2", len(res.Entries))
	}
	file := res.Entries[0]
	if file.IsDir || file.Name != "a.txt" || file.Size != 42 || !file.SizeKnown {
		t.Errorf("文件条目转译错误: %+v", file)
	}
	if file.IsDir || file.Name != "a.txt" || file.Size != 42 || !file.SizeKnown {
		t.Errorf("文件条目转译错误: %+v", file)
	}
	if file.Hash != "d41d8cd98f00b204e9800998ecf8427e" || file.HashAlgo != "md5" {
		t.Errorf("哈希转译错误: algo=%q hash=%q", file.HashAlgo, file.Hash)
	}
	// 单位契约：CloudEntry.Mtime 为 Unix **毫秒**（见 obj.go msOrZero 注释）。
	// 注意：此断言此前写死为秒值 1700000000，等于把驱动侧的秒/毫秒缺陷锁进
	// 了测试；按契约基准（model/selfwrite.go、reconcile.mtimeEqual 2000ms 容差）
	// 更正为毫秒值 —— 这是修正错误断言，不是迁就实现。
	if file.Mtime != 1700000000000 {
		t.Errorf("mtime = %d, 期望 1700000000000（毫秒）", file.Mtime)
	}
	if file.CreatedAt != 1690000000000 {
		t.Errorf("createdAt = %d, 期望 1690000000000（毫秒）", file.CreatedAt)
	}
	// 差异 1：无分页 —— HasMore=false 且非空游标返回空页。
	if res.HasMore || res.NextCursor != "" {
		t.Errorf("首页不应有游标: HasMore=%v cursor=%q", res.HasMore, res.NextCursor)
	}
	res2, err := a.List(context.Background(), cpath("docs"), model.Page{Cursor: "anything"})
	if err != nil {
		t.Fatalf("续页 List 失败: %v", err)
	}
	if len(res2.Entries) != 0 || res2.HasMore {
		t.Errorf("非空游标应返回空页")
	}
}

// ---- ③ Stat：Getter 直查与父目录扫描退化 ----

func TestAdapterStatGetter(t *testing.T) {
	fake := newFakeDriver()
	fake.seed("docs/a.txt", fakeObj("file-1", "docs/a.txt", "a.txt", 42, false))
	a := newAdapterWith(t, fake)

	e, err := a.Stat(context.Background(), cpath("docs/a.txt"))
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if e.Name != "a.txt" || e.CloudID != "file-1" {
		t.Errorf("Stat 结果错误: %+v", e)
	}
	// 根目录合成，零请求。
	root, err := a.Stat(context.Background(), cpath(""))
	if err != nil || !root.IsDir {
		t.Errorf("根 Stat 应合成目录条目: %v %+v", err, root)
	}
	// 未 seed 的路径 → CLOUD_NOT_FOUND。
	if _, err := a.Stat(context.Background(), cpath("nope.txt")); err == nil {
		t.Errorf("缺失路径应报错")
	}
}

func TestAdapterStatFallbackScan(t *testing.T) {
	fake := newFakeDriver()
	fake.seed("docs/a.txt", fakeObj("file-1", "docs/a.txt", "a.txt", 42, false))
	// readerOnly 无 Get：退化到父目录扫描。
	a := newAdapterWith(t, &readerOnly{fake: fake})

	e, err := a.Stat(context.Background(), cpath("docs/a.txt"))
	if err != nil {
		t.Fatalf("退化 Stat 失败: %v", err)
	}
	if e.Name != "a.txt" || e.CloudID != "file-1" {
		t.Errorf("退化 Stat 结果错误: %+v", e)
	}
}

// ---- ④ 写操作：接口断言分派 ----

func TestAdapterMkdirDispatch(t *testing.T) {
	fake := newFakeDriver()
	a := newAdapterWith(t, fake)
	e, err := a.Mkdir(context.Background(), cpath("docs"), "新建目录")
	if err != nil {
		t.Fatalf("Mkdir 失败: %v", err)
	}
	if !e.IsDir || e.Name != "新建目录" {
		t.Errorf("Mkdir 结果错误: %+v", e)
	}
	if fake.events[len(fake.events)-1] != "MakeDir:docs/新建目录" {
		t.Errorf("MakeDir 未按预期调用: %v", fake.events)
	}
}

func TestAdapterMoveRenameVsMove(t *testing.T) {
	fake := newFakeDriver()
	a := newAdapterWith(t, fake)
	// 同目录：走 Rename。
	if err := a.Move(context.Background(), cpath("docs/a.txt"), cpath("docs/b.txt")); err != nil {
		t.Fatalf("同目录 Move 失败: %v", err)
	}
	if fake.events[len(fake.events)-1] != "Rename:docs/a.txt->b.txt" {
		t.Errorf("同目录应走 Rename: %v", fake.events)
	}
	// 跨目录：走 Move。
	if err := a.Move(context.Background(), cpath("docs/b.txt"), cpath("backup/b.txt")); err != nil {
		t.Fatalf("跨目录 Move 失败: %v", err)
	}
	if fake.events[len(fake.events)-1] != "Move:docs/b.txt->backup" {
		t.Errorf("跨目录应走 Move: %v", fake.events)
	}
	// 幂等：from == to。
	if err := a.Move(context.Background(), cpath("docs"), cpath("docs")); err != nil {
		t.Errorf("自移动应成功: %v", err)
	}
}

func TestAdapterCopyAndDelete(t *testing.T) {
	fake := newFakeDriver()
	a := newAdapterWith(t, fake)
	if err := a.Copy(context.Background(), cpath("docs/a.txt"), cpath("backup/a.txt")); err != nil {
		t.Fatalf("Copy 失败: %v", err)
	}
	if fake.events[len(fake.events)-1] != "Copy:docs/a.txt->backup" {
		t.Errorf("Copy 未按预期调用: %v", fake.events)
	}
	if err := a.Delete(context.Background(), cpath("docs/a.txt"), driver.DeleteOptions{Trash: true}); err != nil {
		t.Fatalf("Delete 失败: %v", err)
	}
	if fake.events[len(fake.events)-1] != "Remove:docs/a.txt" {
		t.Errorf("Remove 未按预期调用: %v", fake.events)
	}
	// 根目录删除必须拒绝。
	if err := a.Delete(context.Background(), cpath(""), driver.DeleteOptions{}); err == nil {
		t.Errorf("删除账号根应被拒绝")
	}
}

func TestAdapterUnsupportedWrites(t *testing.T) {
	fake := newFakeDriver()
	a := newAdapterWith(t, &readerOnly{fake: fake})
	if _, err := a.Mkdir(context.Background(), cpath("docs"), "x"); err == nil {
		t.Errorf("无写接口的驱动 Mkdir 应返回 ErrUnsupported")
	}
	if err := a.Move(context.Background(), cpath("a"), cpath("b")); err == nil {
		t.Errorf("无写接口的驱动 Move 应返回 ErrUnsupported")
	}
	if err := a.Copy(context.Background(), cpath("a"), cpath("b")); err == nil {
		t.Errorf("无写接口的驱动 Copy 应返回 ErrUnsupported")
	}
	if err := a.Delete(context.Background(), cpath("a"), driver.DeleteOptions{}); err == nil {
		t.Errorf("无写接口的驱动 Delete 应返回 ErrUnsupported")
	}
	if _, err := a.Upload(context.Background(), driver.UploadSession{Path: cpath("a"), Size: 1}, &fakeReaderAt{data: []byte("x")}); err == nil {
		t.Errorf("无写接口的驱动 Upload 应返回 ErrUnsupported")
	}
	_ = fake
}

// ---- ⑤ 下载：URL Range 重放（httptest，无真实网络） ----

func TestAdapterDownloadURL(t *testing.T) {
	content := []byte("0123456789ABCDEF")
	var gotRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		if rng := r.Header.Get("Range"); rng != "" {
			// 简化 Range 处理：只支持 bytes=start-end。
			var start, end int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err == nil {
				w.Header().Set("Content-Range",
					fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content[start : end+1])
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
	defer srv.Close()

	fake := newFakeDriver()
	fake.seed("docs/a.txt", fakeObj("file-1", "docs/a.txt", "a.txt", int64(len(content)), false))
	fake.links["file-1"] = &alistmodel.Link{URL: srv.URL + "/file"}
	a := newAdapterWith(t, fake)

	// 整文件下载。
	var buf strings.Builder
	if err := a.Download(context.Background(), cpath("docs/a.txt"), &buf, driver.DownloadOptions{}); err != nil {
		t.Fatalf("Download 失败: %v", err)
	}
	if buf.String() != string(content) {
		t.Errorf("整文件下载内容不符: %q", buf.String())
	}
	if gotRange != "" {
		t.Errorf("整文件下载不应带 Range 头: %q", gotRange)
	}

	// 区间下载 [4,8)。
	dst := make([]byte, 4)
	n, err := a.DownloadRange(context.Background(), cpath("docs/a.txt"), 4, 4, dst)
	if err != nil {
		t.Fatalf("DownloadRange 失败: %v", err)
	}
	if n != 4 || string(dst) != "4567" {
		t.Errorf("区间下载结果 n=%d data=%q, 期望 4 字节 4567", n, dst)
	}
	if gotRange != "bytes=4-7" {
		t.Errorf("Range 头 = %q, 期望 bytes=4-7", gotRange)
	}

	// Link 身份桥接：Link 收到的应是 CloudID 重建的对象。
	if fake.lastLinkFile == nil || fake.lastLinkFile.GetID() != "file-1" {
		t.Errorf("Link 未收到 CloudID 对象: %+v", fake.lastLinkFile)
	}
}

// ---- ⑥ 上传：单流 Put ----

func TestAdapterUploadPut(t *testing.T) {
	fake := newFakeDriver()
	a := newAdapterWith(t, fake)

	payload := []byte("hello cloudsync")
	reader := &fakeReaderAt{data: payload}
	var progress int64
	sess := driver.UploadSession{
		Path:     cpath("docs/a.txt"),
		Size:     int64(len(payload)),
		Plan:     model.Plan{Mode: model.PlanSingleShot},
		Progress: func(sent int64) { progress = sent },
	}
	e, err := a.Upload(context.Background(), sess, reader)
	if err != nil {
		t.Fatalf("Upload 失败: %v", err)
	}
	if e.Name != "a.txt" || e.Size != int64(len(payload)) {
		t.Errorf("Upload 结果错误: %+v", e)
	}
	if string(fake.lastPutData) != string(payload) {
		t.Errorf("Put 收到的数据不符: %q", fake.lastPutData)
	}
	if fake.lastPutDir.GetPath() != "docs" {
		t.Errorf("Put 目标目录错误: %q", fake.lastPutDir.GetPath())
	}
	// fake Put 回报 up(1.0) → 进度应透传到 Size。
	if progress != int64(len(payload)) {
		t.Errorf("进度 = %d, 期望 %d", progress, len(payload))
	}
}

// fakeReaderAt 是 io.ReaderAt 的内存实现。
type fakeReaderAt struct {
	data []byte
}

func (r *fakeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if off+int64(n) >= int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

// ---- ⑦ 不支持的操作与错误映射 ----

func TestAdapterUnsupportedOps(t *testing.T) {
	a := newAdapterWith(t, newFakeDriver())
	if _, err := a.Quota(context.Background(), "root"); err == nil {
		t.Errorf("Quota 应返回 ErrUnsupported")
	}
	if _, err := a.Delta(context.Background(), model.DeltaCursor{}, model.DeltaBudget{}); err == nil {
		t.Errorf("Delta 应返回 ErrUnsupported")
	}
	if _, err := a.CreateUploadSession(context.Background(), cpath("x"), 1, model.Plan{}); err == nil {
		t.Errorf("CreateUploadSession 应返回 ErrUnsupported")
	}
	if _, err := a.ResumeUploadSession(context.Background(), model.UploadSessionData{}, cpath("x"), 1); err == nil {
		t.Errorf("ResumeUploadSession 应返回 ErrUnsupported")
	}
	if _, err := a.CompleteUpload(context.Background(), model.UploadSessionData{}); err == nil {
		t.Errorf("CompleteUpload 应返回 ErrUnsupported")
	}
}

func TestAdapterAuthProbeVerdicts(t *testing.T) {
	// 探活成功。
	ok := newFakeDriver()
	ok.seed("x", fakeObj("x", "x", "x", 0, false))
	a := newAdapterWith(t, ok)
	res, err := a.AuthProbe(context.Background())
	if err != nil || res.Verdict != model.ProbeOK {
		t.Errorf("探活应 OK: %v %+v", err, res)
	}
	// List 报 ObjectNotFound → 映射为 CLOUD_NOT_FOUND → ProbeNetError。
	bad := newFakeDriver()
	bad.errOn["List"] = alisterrs.ObjectNotFound
	a2 := newAdapterWith(t, bad)
	res2, err := a2.AuthProbe(context.Background())
	if err != nil {
		t.Fatalf("AuthProbe 不应向驱动外传错误: %v", err)
	}
	if res2.Verdict != model.ProbeNetError {
		t.Errorf("CLOUD_NOT_FOUND 应归为 ProbeNetError, 得到 %s", res2.Verdict)
	}
	// List 报 NotSupport → ProbeNetError（会话没过期，只是服务端异常）。
	ns := newFakeDriver()
	ns.errOn["List"] = alisterrs.NotSupport
	a3 := newAdapterWith(t, ns)
	res3, _ := a3.AuthProbe(context.Background())
	if res3.Verdict != model.ProbeNetError {
		t.Errorf("NotSupport 应归为 ProbeNetError, 得到 %s", res3.Verdict)
	}
}

func TestAdapterInitFailureMapping(t *testing.T) {
	fake := newFakeDriver()
	fake.errOn["Init"] = alisterrs.NewErr(fmt.Errorf("InvalidSessionKey: 会话失效"), "login")
	a := New(Options{Meta: testMeta("fake"), Caps: DefaultCapability(testMeta("fake")),
		NewAlist: func() alistdriver.Driver { return fake }})
	err := a.Init(context.Background(), testConfig())
	if err == nil {
		t.Fatalf("Init 应失败")
	}
	ae, ok := model.AsAppError(err)
	if !ok || ae.Code != model.CodeAuthExpired {
		t.Errorf("InvalidSessionKey 应映射 AUTH_EXPIRED, 得到 %v", err)
	}
}

func TestAdapterProbeCapabilityFlip(t *testing.T) {
	// 全接口 fake：写能力全 true。
	full := newFakeDriver()
	full.seed("x", fakeObj("x", "x", "x", 0, false))
	a := newAdapterWith(t, full)
	caps, err := a.Probe(context.Background(), "root")
	if err != nil {
		t.Fatalf("Probe 失败: %v", err)
	}
	if !caps.SupportsMkdir || !caps.SupportsMove || !caps.SupportsRename || !caps.SupportsCopy {
		t.Errorf("全接口驱动写能力应全 true: mkdir=%v move=%v rename=%v copy=%v",
			caps.SupportsMkdir, caps.SupportsMove, caps.SupportsRename, caps.SupportsCopy)
	}
	// TTL 内第二次 Probe 走缓存（fake 事件数不再增长）。
	n := len(full.events)
	if _, err := a.Probe(context.Background(), "root"); err != nil {
		t.Fatalf("缓存 Probe 失败: %v", err)
	}
	if len(full.events) != n {
		t.Errorf("TTL 内不应重复探测")
	}
}

func TestAdapterProbeCapabilityConservative(t *testing.T) {
	// readerOnly：写接口全部缺失 → 能力位翻转为 false。
	fake := newFakeDriver()
	fake.seed("x", fakeObj("x", "x", "x", 0, false))
	a := newAdapterWith(t, &readerOnly{fake: fake})
	caps, err := a.Probe(context.Background(), "root")
	if err != nil {
		t.Fatalf("Probe 失败: %v", err)
	}
	if caps.SupportsMkdir || caps.SupportsMove || caps.SupportsRename || caps.SupportsCopy {
		t.Errorf("无写接口驱动写能力应全 false: %+v", caps)
	}
	// 单流驱动恒不分片。
	if caps.SupportsMultipart {
		t.Errorf("alist 派生驱动不应声明分片")
	}
}

func TestAdapterCloseDropsDriver(t *testing.T) {
	fake := newFakeDriver()
	a := newAdapterWith(t, fake)
	if err := a.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	found := false
	for _, e := range fake.events {
		if e == "Drop" {
			found = true
		}
	}
	if !found {
		t.Errorf("Close 应触发 Drop")
	}
	// 关闭后的调用必须报 SYS_INVALID_STATE。
	if _, err := a.List(context.Background(), cpath(""), model.Page{}); err == nil {
		t.Errorf("Close 后调用应报错")
	}
}
