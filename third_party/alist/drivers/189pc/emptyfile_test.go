// [CloudSync 本地补丁测试，2026-12-10，P0]
// emptyfile_test.go —— 0 字节文件上传路径回归（httptest，零真实网络）。
//
// 背景：上游把 0 字节文件导向 FastUpload/StreamUpload 的分片协议，而空文件
// 没有任何分片可传，commit 时云端回 `IncompleteUpload: uploaded part number
// less than total slice part number`（线上 2026-12-10 起 D:\script 下所有 0 字节
// 文件全灭，且落 CLOUD_BUSINESS_UNMAPPED 终态、attempt=1 不重试）。
//
// 本文件在 HTTP 层计数真实请求（不是驱动内计数桩），锁定三条不变量：
//  1. 0 字节 → **零次** /person/initMultiUpload、**零次** 分片 PUT、
//     **一次** /createUploadFile.action + **一次** commit（v1 简单上传）；
//  2. 空文件回包的大小必须是 0（云端确认的 0 字节文件，而不是"假装成功"）；
//  3. 非空文件仍走原分片链路（防"一刀切改道"的回归）。
package _189pc

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/cloudsync/drive/third_party/alist/core/conf"
	"github.com/cloudsync/drive/third_party/alist/core/model"
	"github.com/cloudsync/drive/third_party/alist/core/stream"
	"github.com/cloudsync/drive/third_party/alist/drivers/base"
	"github.com/go-resty/resty/v2"
)

// emptyFileMD5 是空内容的 MD5（云端对空文件回的就是这个值）。
const emptyFileMD5 = "D41D8CD98F00B204E9800998ECF8427E"

// fake189Upload 是上传面的假服务器：同时扮演 API 面（createUploadFile/commit）
// 与 UPLOAD 面（initMultiUpload/getMultiUploadUrls/commitMultiUploadFile/PUT）。
type fake189Upload struct {
	srv *httptest.Server

	initMulti    atomic.Int32 // /person/initMultiUpload
	getPartURLs  atomic.Int32 // /person/getMultiUploadUrls
	partPuts     atomic.Int32 // 分片 PUT
	multiCommit  atomic.Int32 // /person/commitMultiUploadFile
	createUpload atomic.Int32 // /createUploadFile.action
	oldCommit    atomic.Int32 // v1 commitUploadFile（由 createUploadFile 回包给出）
}

func newFake189Upload(t *testing.T) *fake189Upload {
	t.Helper()
	fs := &fake189Upload{}
	// resty 只在 Content-Type 为 JSON/XML 时才反序列化 Result（无头则静默不解析，
	// 表现为"回包空串"）——假服务器必须显式声明。
	jsonOK := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	}
	mux := http.NewServeMux()

	// ---- 分片链路（现代上传）----
	mux.HandleFunc("/person/initMultiUpload", func(w http.ResponseWriter, r *http.Request) {
		fs.initMulti.Add(1)
		jsonOK(w)
		_, _ = w.Write([]byte(`{"data":{"uploadFileId":"uf-1","fileDataExists":0}}`))
	})
	mux.HandleFunc("/person/getMultiUploadUrls", func(w http.ResponseWriter, r *http.Request) {
		fs.getPartURLs.Add(1)
		jsonOK(w)
		_, _ = fmt.Fprintf(w, `{"code":"SUCCESS","uploadUrls":{"partNumber_1":{"requestURL":%q,"requestHeader":"x-test=1"}}}`,
			fs.srv.URL+"/put/part1")
	})
	mux.HandleFunc("/put/part1", func(w http.ResponseWriter, r *http.Request) {
		fs.partPuts.Add(1)
		jsonOK(w)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("/person/commitMultiUploadFile", func(w http.ResponseWriter, r *http.Request) {
		fs.multiCommit.Add(1)
		jsonOK(w)
		_, _ = w.Write([]byte(`{"file":{"userFileId":"9002","fileName":"one.bin","fileSize":1,` +
			`"fileMd5":"` + emptyFileMD5 + `","createDate":"2026-12-10 01:42:19"}}`))
	})

	// ---- v1 简单上传（create + commit，无分片）----
	mux.HandleFunc("/createUploadFile.action", func(w http.ResponseWriter, r *http.Request) {
		fs.createUpload.Add(1)
		jsonOK(w)
		_, _ = fmt.Fprintf(w, `{"uploadFileId":7001,"fileCommitUrl":%q,"fileDataExists":0}`,
			fs.srv.URL+"/commitUploadFile.action")
	})
	mux.HandleFunc("/commitUploadFile.action", func(w http.ResponseWriter, r *http.Request) {
		fs.oldCommit.Add(1)
		w.Header().Set("Content-Type", "text/xml;charset=UTF-8")
		_, _ = w.Write([]byte(`<file><id>7001</id><name>empty.txt</name><size>0</size>` +
			`<md5>` + emptyFileMD5 + `</md5></file>`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Logf("意外请求: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
	})

	fs.srv = httptest.NewServer(mux)
	t.Cleanup(fs.srv.Close)
	return fs
}

// with189UploadBase 把 API 面与上传面同时指向假服务器。
func with189UploadBase(fs *fake189Upload) func() {
	oldAPI, oldUpload := API_URL, UPLOAD_URL
	API_URL, UPLOAD_URL = fs.srv.URL, fs.srv.URL
	return func() { API_URL, UPLOAD_URL = oldAPI, oldUpload }
}

// newTestDriver 构造一个只差网络的 189pc 实例（token 预置、client 就绪）。
func newTestDriver(t *testing.T, method string) *Cloud189PC {
	t.Helper()
	// 旧版上传会把整个文件落临时文件：TempDir 由 alistadapter.FreezeConf 注入，
	// 测试里直接给系统临时目录（nil *conf.Config 会 nil 解引用；不用 t.TempDir，
	// 因为它是**全局单例**，绑到某个子测试会在该子测试结束时失效）。
	if conf.Conf == nil {
		conf.Conf = &conf.Config{TempDir: os.TempDir()}
	}
	// 分片直传（put）走 base.HttpClient；它由 base.InitClient 装配（生产在
	// alistadapter.Init 里调用），测试必须自己装配，否则 nil 解引用。
	base.InitClient()
	y := &Cloud189PC{client: resty.New()}
	y.tokenInfo = &AppSessionResp{
		UserSessionResp: UserSessionResp{SessionKey: "sk-1", SessionSecret: "0123456789abcdef"},
	}
	y.Addition.UploadMethod = method
	y.Addition.FamilyID = "999"
	return y
}

// newFileStream 构造指定大小的 FileStreamer（构造方式与适配层一致）。
func newFileStream(ctx context.Context, name string, size int64) *stream.FileStream {
	payload := make([]byte, size)
	return &stream.FileStream{
		Ctx:    ctx,
		Obj:    &model.Object{Name: name, Size: size},
		Reader: bytes.NewReader(payload),
	}
}

func noopProgress(float64) {}

// TestPutEmptyFileUsesSimpleUpload 0 字节文件：**不得**进入分片会话。
//
//   - rapid / stream 两种 method 都覆盖（两者上游都会导向零分片的 Fast/Stream）；
//   - 断言零次 initMultiUpload、零次分片 PUT，一次 createUploadFile + 一次 commit；
//   - 回包大小必须为 0（云端确认的空文件，而不是本地假成功）。
func TestPutEmptyFileUsesSimpleUpload(t *testing.T) {
	for _, method := range []string{"stream", "rapid", "old", ""} {
		method := method
		t.Run("method="+method, func(t *testing.T) {
			fs := newFake189Upload(t)
			defer with189UploadBase(fs)()
			y := newTestDriver(t, method)

			dst := &model.Object{ID: "-11", Name: "个人云", IsFolder: true}
			fs1 := newFileStream(context.Background(), "empty.txt", 0)
			defer fs1.Close() // 旧版上传会落临时文件，Close 负责删除（否则 TempDir 清理失败）
			obj, err := y.Put(context.Background(), dst, fs1, noopProgress)
			if err != nil {
				t.Fatalf("0 字节文件上传必须成功，实际: %v", err)
			}
			if obj == nil || obj.GetSize() != 0 {
				t.Fatalf("回包大小必须是 0（云端确认的空文件），实际: %+v", obj)
			}
			if obj.GetName() != "empty.txt" {
				t.Fatalf("回包文件名 = %q，期望 empty.txt", obj.GetName())
			}
			// 关键断言：绝不能走分片协议（零分片的 commit 会被云端判 IncompleteUpload）。
			if n := fs.initMulti.Load(); n != 0 {
				t.Fatalf("0 字节文件不得调用 initMultiUpload，实际 %d 次", n)
			}
			if n := fs.partPuts.Load(); n != 0 {
				t.Fatalf("0 字节文件不得上传任何分片，实际 %d 次", n)
			}
			if n := fs.multiCommit.Load(); n != 0 {
				t.Fatalf("0 字节文件不得走 commitMultiUploadFile，实际 %d 次", n)
			}
			if n := fs.createUpload.Load(); n != 1 {
				t.Fatalf("应调用一次 createUploadFile.action，实际 %d 次", n)
			}
			if n := fs.oldCommit.Load(); n != 1 {
				t.Fatalf("应调用一次 commitUploadFile，实际 %d 次", n)
			}
		})
	}
}

// TestPutNonEmptyFileStillMultipart 回归：非空文件仍走原分片链路（防一刀切改道）。
func TestPutNonEmptyFileStillMultipart(t *testing.T) {
	fs := newFake189Upload(t)
	defer with189UploadBase(fs)()
	y := newTestDriver(t, "stream")

	dst := &model.Object{ID: "-11", Name: "个人云", IsFolder: true}
	obj, err := y.Put(context.Background(), dst, newFileStream(context.Background(), "one.bin", 1), noopProgress)
	if err != nil {
		t.Fatalf("1 字节文件上传失败: %v", err)
	}
	if obj == nil || obj.GetSize() != 1 {
		t.Fatalf("回包大小 = %+v，期望 1", obj)
	}
	if n := fs.initMulti.Load(); n != 1 {
		t.Fatalf("非空文件应调用一次 initMultiUpload，实际 %d 次", n)
	}
	if n := fs.partPuts.Load(); n != 1 {
		t.Fatalf("非空文件应上传一片，实际 %d 次", n)
	}
	if n := fs.multiCommit.Load(); n != 1 {
		t.Fatalf("非空文件应走 commitMultiUploadFile 一次，实际 %d 次", n)
	}
	if n := fs.createUpload.Load(); n != 0 {
		t.Fatalf("非空文件不应走 v1 简单上传，实际 %d 次", n)
	}
}
