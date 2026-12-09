// qa_v37_tmpfile_test.go —— QA 独立验收（2026-12-10，#37 改动 ⑦：`defer fs.Close()`）。
//
// 背景：0 字节文件改走 v1 简单上传后，189pc 的 OldUpload 必须把整文件缓存成临时文件
// （stream.CacheFullInTempFileAndHash → FileStream.SetTmpFile）。alist 的
// FileStream.Close() 才是唯一删除这个临时文件的地方；适配层若不关，每次上传都会在
// TempDir 留下一个孤儿文件（engineer 声称加了 defer fs.Close()）。
//
// 本用例不复跑他的实现细节，而是**自己造一个会落临时文件的驱动**（模拟 OldUpload
// 的缓存行为），断言"Upload 返回时临时文件已被删除"。把 defer fs.Close() 删掉，
// 本用例必红（见变异验证 M4）。
package alistadapter

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
	alistdriver "github.com/cloudsync/drive/third_party/alist/core/driver"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
)

// tmpCachingDriver 在 Put 里模拟 alist 的"整文件落临时文件"路径
// （等同于 189pc OldUpload 的 CacheFullInTempFileAndHash）。
type tmpCachingDriver struct {
	*fakeAlistDriver
	tmpDir string

	mu      sync.Mutex
	tmpPath string
	putSeen int
}

func (d *tmpCachingDriver) Put(_ context.Context, dstDir alistmodel.Obj,
	file alistmodel.FileStreamer, up alistdriver.UpdateProgress) (alistmodel.Obj, error) {

	f, err := os.CreateTemp(d.tmpDir, "qa37-upload-*.tmp")
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(f, file); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	// 与 alist 一致：把临时文件的所有权交给 FileStream（Close 时由它删除）。
	file.SetTmpFile(f)

	d.mu.Lock()
	d.tmpPath = f.Name()
	d.putSeen++
	d.mu.Unlock()
	if up != nil {
		up(1.0)
	}
	return fakeObj("put-id", file.GetName(), file.GetName(), file.GetSize(), false), nil
}

func (d *tmpCachingDriver) lastTmp() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.tmpPath
}

// TestQA_V37_UploadReleasesDriverTempFile 上传结束后不得残留临时文件。
func TestQA_V37_UploadReleasesDriverTempFile(t *testing.T) {
	tmpDir := t.TempDir()
	drv := &tmpCachingDriver{fakeAlistDriver: newFakeDriver(), tmpDir: tmpDir}
	a := newAdapterWith(t, drv)

	// 0 字节（本次 Bug 的主角）与非空各跑一遍：两条路径都不能漏。
	for _, size := range []int64{0, 64} {
		payload := make([]byte, size)
		sess := driver.UploadSession{
			Path: cpath("docs/qa.txt"),
			Size: size,
			Plan: model.Plan{Mode: model.PlanSingleShot},
		}
		if _, err := a.Upload(context.Background(), sess, &fakeReaderAt{data: payload}); err != nil {
			t.Fatalf("size=%d Upload 失败: %v", size, err)
		}
		tmp := drv.lastTmp()
		if tmp == "" {
			t.Fatalf("size=%d 驱动未走临时文件路径，本用例失效", size)
		}
		if _, err := os.Stat(tmp); !os.IsNotExist(err) {
			t.Fatalf("size=%d 上传结束后仍残留临时文件 %s（adapter.Upload 必须 defer fs.Close()）: err=%v",
				size, tmp, err)
		}
	}

	// 再兜一层：目录里不应剩下任何 "qa37-upload-*" 残留。
	left, _ := filepath.Glob(filepath.Join(tmpDir, "qa37-upload-*.tmp"))
	if len(left) != 0 {
		t.Fatalf("临时目录仍有残留: %v", left)
	}
}
