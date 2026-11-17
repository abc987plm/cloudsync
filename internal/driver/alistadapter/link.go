// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载下载通道：alist Link → 本项目 Download/DownloadRange。
//
// 设计决策（SDD §3.8 差异 2"不接管 alist 重定向链"）：
// alist 驱动的 Link(ctx) 可能返回三种形态：
//  1. URL（最常见，可能带 302 链与自定义 Header）；
//  2. RangeReadCloser（驱动内部实现的区间读取器）；
//  3. MFile（本地文件句柄，本地盘/SMB 类驱动）。
//
// 我们的策略：
//   - 形态 1：用**自家 httpclient**（三态代理 + 指纹固定 + 指标）直接 GET
//     该 URL，Range 请求原样下推 —— 不解析也不追踪 302 链里的业务语义，
//     交给 net/http 的默认重定向（最多 10 跳）；
//   - 形态 2/3：驱动自带的读取器按 io.ReadCloser 透传，区间语义由驱动保证。
//
// 这保证了账号的代理/证书策略在所有下载路径上一致（alist 内部的 resty
// 客户端只服务元数据调用）。
package alistadapter

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/cloudsync/drive/internal/driver/httpclient"
	"github.com/cloudsync/drive/internal/model"
	alistmodel "github.com/cloudsync/drive/third_party/alist/core/model"
	alistrange "github.com/cloudsync/drive/third_party/alist/pkg/http_range"
)

// openLink 打开一个 Link 的读取流。
//
// rng 为 nil 表示整文件下载；否则请求 [Start, Start+Length) 区间。
// 返回的 ReadCloser 由调用方负责关闭。
func openLink(ctx context.Context, hc *httpclient.Client, lk *alistmodel.Link, rng *model.ByteRange) (io.ReadCloser, error) {
	if lk == nil {
		return nil, model.E(model.CodeSysInternal, "驱动返回了空 Link")
	}
	// 形态 3：本地文件句柄。
	if lk.MFile != nil {
		if rc, ok := lk.MFile.(io.ReadCloser); ok {
			// 需要 Seek 的区间由调用方处理（MFile 通常也是 Seeker）。
			return rc, nil
		}
		return nil, model.E(model.CodeDriverUnsupported, "Link 的 MFile 不支持流式读取")
	}
	// 形态 2：驱动自带区间读取器。
	if lk.RangeReadCloser != nil && rng != nil {
		rc, err := lk.RangeReadCloser.RangeRead(ctx, alistrange.Range{Start: rng.Start, Length: rng.Length})
		if err != nil {
			return nil, mapError("RangeRead", err)
		}
		return rc, nil
	}
	if lk.RangeReadCloser != nil && rng == nil {
		rc, err := lk.RangeReadCloser.RangeRead(ctx, alistrange.Range{Start: 0, Length: -1})
		if err != nil {
			return nil, mapError("RangeRead", err)
		}
		return rc, nil
	}
	// 形态 1：URL 直接 GET（自家 httpclient 承载代理/指纹/指标）。
	if lk.URL == "" {
		return nil, model.E(model.CodeDriverUnsupported, "Link 无 URL/读取器，无法下载")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, lk.URL, nil)
	if err != nil {
		return nil, model.Wrap(model.CodeParamInvalid, err, "构造下载请求失败")
	}
	for k, vs := range lk.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if rng != nil {
		// 标准 Range 头：bytes=start-end（区间闭区间）。
		req.Header.Set("Range",
			fmt.Sprintf("bytes=%d-%d", rng.Start, rng.End()-1))
	}
	resp, err := hc.Do(ctx, req, nil)
	if err != nil {
		return nil, err // httpclient.Do 已做网络错误分类
	}
	// 区间请求必须 206；整文件请求接受 200。
	if rng != nil && resp.StatusCode != http.StatusPartialContent {
		_ = resp.Body.Close()
		return nil, model.E(model.CodeParamOutOfRange,
			"下载区间返回 HTTP %d（期望 206）", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		_ = resp.Body.Close()
		return nil, model.E(mapStatusToCode(resp.StatusCode),
			"下载请求返回 HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// mapStatusToCode 是下载通道的 HTTP 状态码映射（简化版，只覆盖下载路径
// 会出现的语义；完整九族映射在 webdav/errmap 与上层网关）。
func mapStatusToCode(status int) model.Code {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return model.CodeAuthFailed
	case http.StatusNotFound:
		return model.CodeCloudNotFound
	case http.StatusTooManyRequests:
		return model.CodeLimitRate429
	case http.StatusRequestedRangeNotSatisfiable:
		return model.CodeParamOutOfRange
	case http.StatusInsufficientStorage:
		return model.CodeParamQuotaExceeded
	}
	if status >= 500 {
		return model.CodeNetReset
	}
	return model.CodeCloudBusinessUnmapped
}

// copyWithProgress 把 src 拷到 dst 并按节点回报进度（done = 已读字节数）。
//
// 节流原则（与引擎约定一致）：驱动层不做时间节流（引擎统一做 500ms 节流），
// 也不必每 chunk 都回调 —— 按 64KB 粒度回调即可。
func copyWithProgress(dst io.Writer, src io.ReadCloser, size int64, onDone func(int64)) (int64, error) {
	if onDone == nil {
		return io.Copy(dst, src)
	}
	_ = size // size 仅用于文档语义（ExpectedSize 校验在调用方）
	var done int64
	var total int64
	buf := make([]byte, 64*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
			done += int64(n)
			onDone(done)
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

// seekTo 把 MFile 读取器定位到区间起点（MFile 同时是 Seeker 时才可区间读）。
func seekTo(rc io.ReadCloser, offset int64) error {
	s, ok := rc.(io.Seeker)
	if !ok {
		return model.E(model.CodeDriverUnsupported, "读取器不支持 Seek，无法区间下载")
	}
	if _, err := s.Seek(offset, io.SeekStart); err != nil {
		return model.Wrap(model.CodeSysInternal, err, "Seek 失败")
	}
	return nil
}
