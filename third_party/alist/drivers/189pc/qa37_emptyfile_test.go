// qa37_emptyfile_test.go —— QA 独立回归（2026-12-10，0 字节上传 P0，#37）。
//
// 与 engineer 的 emptyfile_test.go 的分工（不是复跑）：
//   - 他的假服务器对 commitMultiUploadFile **一律返回成功**——这意味着"改回分片协议"
//     的变异在他的用例里只表现为计数不符，**不会**复现用户的症状；
//   - 本文件的分片提交返回**天翼真实错误**（IncompleteUpload + 原文），
//     所以"0 字节又走了分片"这件事会以**用户可见的失败**形态出现（变异 M1 的判据）；
//   - 额外覆盖他的用例没覆盖的两点：①家庭云（Type=family）走 createFamilyFile；
//     ②对**所有 PUT 请求**计数（不只 /put/part1），空文件在 v1 上传里若真发了 PUT
//     也会被抓到。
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

// qaFake189 是可注入"分片提交失败"的上传面假服务器。
type qaFake189 struct {
	srv *httptest.Server

	initMulti    atomic.Int32
	multiCommit  atomic.Int32
	createUpload atomic.Int32
	familyCreate atomic.Int32
	oldCommit    atomic.Int32
	anyPUT       atomic.Int32 // 任意 PUT（含分片、含 v1 上传的 ResumePolicy PUT）

	// failMultiCommit=true 时 commitMultiUploadFile 返回天翼真实错误原文。
	failMultiCommit bool
}

const qaIncompleteUploadBody = `{"code":"IncompleteUpload","msg":"uploaded part number less than total slice part number, please continue uploaded!"}`

func newQA189(t *testing.T, failMultiCommit bool) *qaFake189 {
	t.Helper()
	fs := &qaFake189{failMultiCommit: failMultiCommit}
	jsonHdr := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/person/initMultiUpload", func(w http.ResponseWriter, r *http.Request) {
		fs.initMulti.Add(1)
		jsonHdr(w)
		_, _ = w.Write([]byte(`{"data":{"uploadFileId":"uf-qa","fileDataExists":0}}`))
	})
	mux.HandleFunc("/person/getMultiUploadUrls", func(w http.ResponseWriter, r *http.Request) {
		jsonHdr(w)
		_, _ = fmt.Fprintf(w, `{"code":"SUCCESS","uploadUrls":{"partNumber_1":{"requestURL":%q,"requestHeader":"x-qa=1"}}}`,
			fs.srv.URL+"/put/part")
	})
	mux.HandleFunc("/put/part", func(w http.ResponseWriter, r *http.Request) {
		fs.anyPUT.Add(1)
		jsonHdr(w)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("/person/commitMultiUploadFile", func(w http.ResponseWriter, r *http.Request) {
		fs.multiCommit.Add(1)
		jsonHdr(w)
		if fs.failMultiCommit {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(qaIncompleteUploadBody))
			return
		}
		_, _ = w.Write([]byte(`{"file":{"userFileId":"9002","fileName":"one.bin","fileSize":1,` +
			`"fileMd5":"D41D8CD98F00B204E9800998ECF8427E","createDate":"2026-12-10 01:42:19"}}`))
	})
	// v1 简单上传（个人云）。
	mux.HandleFunc("/createUploadFile.action", func(w http.ResponseWriter, r *http.Request) {
		fs.createUpload.Add(1)
		jsonHdr(w)
		_, _ = fmt.Fprintf(w, `{"uploadFileId":7001,"fileCommitUrl":%q,"fileDataExists":0}`,
			fs.srv.URL+"/commitUploadFile.action")
	})
	mux.HandleFunc("/commitUploadFile.action", func(w http.ResponseWriter, r *http.Request) {
		fs.oldCommit.Add(1)
		w.Header().Set("Content-Type", "text/xml;charset=UTF-8")
		_, _ = w.Write([]byte(`<file><id>7001</id><name>empty.txt</name><size>0</size>` +
			`<md5>D41D8CD98F00B204E9800998ECF8427E</md5></file>`))
	})
	// v1 简单上传（家庭云）：同一函数，端点不同。
	mux.HandleFunc("/family/file/createFamilyFile.action", func(w http.ResponseWriter, r *http.Request) {
		fs.familyCreate.Add(1)
		jsonHdr(w)
		_, _ = fmt.Fprintf(w, `{"uploadFileId":8001,"fileCommitUrl":%q,"fileDataExists":0}`,
			fs.srv.URL+"/family/file/commitFamilyFile.action")
	})
	mux.HandleFunc("/family/file/commitFamilyFile.action", func(w http.ResponseWriter, r *http.Request) {
		fs.oldCommit.Add(1)
		w.Header().Set("Content-Type", "text/xml;charset=UTF-8")
		_, _ = w.Write([]byte(`<file><id>8001</id><name>empty.txt</name><size>0</size>` +
			`<md5>D41D8CD98F00B204E9800998ECF8427E</md5></file>`))
	})
	// 兜底：任何未登记请求都记账并 501（同时统计 PUT，防止漏网）。
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			fs.anyPUT.Add(1)
		}
		t.Logf("意外请求: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
	})

	fs.srv = httptest.NewServer(mux)
	t.Cleanup(fs.srv.Close)
	return fs
}

func qaPointAt(fs *qaFake189) func() {
	oldAPI, oldUp := API_URL, UPLOAD_URL
	API_URL, UPLOAD_URL = fs.srv.URL, fs.srv.URL
	return func() { API_URL, UPLOAD_URL = oldAPI, oldUp }
}

func qaDriver(t *testing.T, method, typ string) *Cloud189PC {
	t.Helper()
	if conf.Conf == nil {
		conf.Conf = &conf.Config{TempDir: os.TempDir()}
	}
	base.InitClient()
	y := &Cloud189PC{client: resty.New()}
	y.tokenInfo = &AppSessionResp{
		UserSessionResp: UserSessionResp{SessionKey: "sk-qa", SessionSecret: "0123456789abcdef"},
	}
	y.Addition.UploadMethod = method
	y.Addition.Type = typ
	y.Addition.FamilyID = "999"
	return y
}

func qaStream(ctx context.Context, name string, size int64) *stream.FileStream {
	return &stream.FileStream{
		Ctx:    ctx,
		Obj:    &model.Object{Name: name, Size: size},
		Reader: bytes.NewReader(make([]byte, size)),
	}
}

// TestQA37_ZeroByteNeverTouchesMultipart 0 字节 × 四种 method：一条分片都不许碰。
//
// 判据是**用户可见结果**：假服务器的分片提交返回天翼真实 IncompleteUpload，
// 所以一旦改回分片协议，这里不是"计数不符"而是"上传直接失败"。
func TestQA37_ZeroByteNeverTouchesMultipart(t *testing.T) {
	for _, method := range []string{"stream", "rapid", "old", ""} {
		method := method
		t.Run("method="+method, func(t *testing.T) {
			fs := newQA189(t, true)
			defer qaPointAt(fs)()
			y := qaDriver(t, method, "personal")

			dst := &model.Object{ID: "-11", Name: "个人云", IsFolder: true}
			f := qaStream(context.Background(), "empty.txt", 0)
			defer f.Close()
			obj, err := y.Put(context.Background(), dst, f, func(float64) {})
			if err != nil {
				t.Fatalf("0 字节必须上传成功，实际失败（这就是用户症状）: %v", err)
			}
			if obj == nil || obj.GetSize() != 0 {
				t.Fatalf("回包大小必须是 0，实际 %+v", obj)
			}
			if n := fs.initMulti.Load(); n != 0 {
				t.Fatalf("0 字节不得 initMultiUpload，实际 %d 次", n)
			}
			if n := fs.multiCommit.Load(); n != 0 {
				t.Fatalf("0 字节不得 commitMultiUploadFile，实际 %d 次", n)
			}
			if n := fs.anyPUT.Load(); n != 0 {
				t.Fatalf("0 字节不得发出任何 PUT（v1 路径应零次 PUT），实际 %d 次", n)
			}
			if n := fs.createUpload.Load(); n != 1 {
				t.Fatalf("v1 createUploadFile 应命中 1 次，实际 %d 次", n)
			}
			if n := fs.oldCommit.Load(); n != 1 {
				t.Fatalf("v1 commit 应命中 1 次，实际 %d 次", n)
			}
		})
	}
}

// TestQA37_ZeroByteFamilyCloud 家庭云：走 family 建会话端点，同样零分片零 PUT。
func TestQA37_ZeroByteFamilyCloud(t *testing.T) {
	fs := newQA189(t, true)
	defer qaPointAt(fs)()
	y := qaDriver(t, "stream", "family")

	dst := &model.Object{ID: "fam-1", Name: "家庭云", IsFolder: true}
	f := qaStream(context.Background(), "empty.txt", 0)
	defer f.Close()
	obj, err := y.Put(context.Background(), dst, f, func(float64) {})
	if err != nil {
		t.Fatalf("家庭云 0 字节必须成功: %v", err)
	}
	if obj == nil || obj.GetSize() != 0 {
		t.Fatalf("回包大小必须是 0，实际 %+v", obj)
	}
	if n := fs.familyCreate.Load(); n != 1 {
		t.Fatalf("家庭云应用 createFamilyFile.action 1 次，实际 %d 次", n)
	}
	if n := fs.createUpload.Load(); n != 0 {
		t.Fatalf("家庭云不得误用个人云 createUploadFile.action，实际 %d 次", n)
	}
	if n := fs.initMulti.Load(); n != 0 {
		t.Fatalf("家庭云 0 字节不得 initMultiUpload，实际 %d 次", n)
	}
	if n := fs.anyPUT.Load(); n != 0 {
		t.Fatalf("家庭云 0 字节不得发出 PUT，实际 %d 次", n)
	}
}

// TestQA37_OneByteNotMisrouted 1 字节：仍走分片，且**零次** v1 简单上传。
func TestQA37_OneByteNotMisrouted(t *testing.T) {
	fs := newQA189(t, false) // 本次允许分片提交成功
	defer qaPointAt(fs)()
	y := qaDriver(t, "stream", "personal")

	dst := &model.Object{ID: "-11", Name: "个人云", IsFolder: true}
	obj, err := y.Put(context.Background(), dst, qaStream(context.Background(), "one.bin", 1), func(float64) {})
	if err != nil {
		t.Fatalf("1 字节上传失败: %v", err)
	}
	if obj == nil || obj.GetSize() != 1 {
		t.Fatalf("回包大小 = %+v，期望 1", obj)
	}
	if n := fs.initMulti.Load(); n != 1 {
		t.Fatalf("1 字节应 initMultiUpload 1 次，实际 %d 次（改道被一刀切了？）", n)
	}
	if n := fs.multiCommit.Load(); n != 1 {
		t.Fatalf("1 字节应走 commitMultiUploadFile 1 次，实际 %d 次", n)
	}
	if n := fs.anyPUT.Load(); n != 1 {
		t.Fatalf("1 字节应恰好 1 次分片 PUT，实际 %d 次", n)
	}
	if n := fs.createUpload.Load(); n != 0 {
		t.Fatalf("1 字节不得走 v1 简单上传，实际 %d 次", n)
	}
	if n := fs.oldCommit.Load(); n != 0 {
		t.Fatalf("1 字节不得走 v1 commit，实际 %d 次", n)
	}
}
