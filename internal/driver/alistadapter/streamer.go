// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载上传通道：本项目的 UploadSession（ReaderAt + Size）→ alist
// 的 stream.FileStream（Put 接口消费的 FileStreamer）。
//
// 设计决策（SDD §3.8 差异 3）：
// alist 的 Put(ctx, dstDir, file model.FileStreamer, up UpdateProgress)
// 需要一个"可读、可取大小、可缓存到临时文件"的流对象。我们只有
// io.ReaderAt（引擎侧的分片读），因此：
//   - 用 io.NewSectionReader 包出顺序流（FileStream 内部用 GetSize 判断进度）；
//   - CacheFullInTempFile（慢盘驱动的兜底路径）由 alist 自己实现 ——
//     它需要临时目录，正好落在 conf.Freeze 注入的 TempDir；
//   - 进度：驱动通过 up(float64)（0~1）回报，我们折算成字节并透传给引擎的
//     sess.Progress —— 注意 alist 约定 up 不保证调用频率，引擎已有节流。
package alistadapter

import (
	"context"
	"io"
	"mime"
	"path/filepath"
	"time"

	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	aliststream "github.com/cloudsync/drive/third_party/alist/core/stream"
)

// buildFileStream 把引擎的上传数据源包成 alist FileStream。
//
// modTime 用本地上传文件的修改时间（云盘可比对 mtime 做增量识别）。
func buildFileStream(ctx context.Context, name string, size int64, r io.ReaderAt, modTime time.Time) *aliststream.FileStream {
	return &aliststream.FileStream{
		Ctx:      ctx,
		Obj:      &alistmodel.Object{Name: name, Size: size, IsFolder: false, Modified: modTime},
		Reader:   io.NewSectionReader(r, 0, size),
		Mimetype: mime.TypeByExtension(filepath.Ext(name)),
	}
}

// progressFn 把 alist 的 0~1 浮点进度折算成字节进度透传给引擎。
func progressFn(total int64, engine func(sent int64)) alistdriverProgress {
	if engine == nil {
		return nil
	}
	return func(f float64) {
		if f < 0 {
			f = 0
		}
		if f > 1 {
			f = 1
		}
		engine(int64(f * float64(total)))
	}
}

// alistdriverProgress 是 alist driver.UpdateProgress 的本地别名
// （避免直接暴露 alist 类型到本包签名之外）。
type alistdriverProgress = func(float64)
