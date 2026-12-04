// 本文件承载 WebDAV 的传输：整文件 PUT 上传、Range 下载与上传会话占位。
//
// WebDAV 的传输模型与"分片上传"类云盘有本质区别：
//   - 上传：RFC 4918 的 PUT 是**原子整文件替换**，没有分片、没有会话、没有秒传。
//     因此 CreateUploadSession 只返回一个"无会话"的占位，
//     ResumeUploadSession 永远返回 false（无法续传，只能从 0 重来）；
//   - 下载：Range 是可选能力。支持时按区间读（断点续传有效），
//     不支持时服务器会忽略 Range 并回 200 + 全量 Body —— 此时必须
//     主动 markDegraded，否则断点续传会变成"每次续传都全量重下"。

package webdav

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

// uploadSessionID 是"无会话"上传的占位 ID。
const uploadSessionID = "single-shot"

// progressReader 是上传侧进度包装（每次重试重新构造，计数从 0 起）。
type progressReader struct {
	r    io.Reader
	sent int64
	fn   func(int64)
}

// Read 实现 io.Reader。
func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.sent += int64(n)
		if p.fn != nil {
			p.fn(p.sent)
		}
	}
	return n, err
}

// progressWriter 是下载侧进度包装。
type progressWriter struct {
	w    io.Writer
	done int64
	fn   func(int64)
}

// Write 实现 io.Writer。
func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if n > 0 {
		p.done += int64(n)
		if p.fn != nil {
			p.fn(p.done)
		}
	}
	return n, err
}

// Upload 实现 driver.Driver：整文件 PUT。
//
// plan 校验是防御性的：能力声明 SupportsMultipart=false，引擎本不该给出
// 多分片方案；真给了就是上游 bug，必须立刻报错而不是"假装分片"把文件传坏。
func (d *Driver) Upload(ctx context.Context, sess driver.UploadSession, r io.ReaderAt) (*model.CloudEntry, error) {
	cli, err := d.requireClient()
	if err != nil {
		return nil, err
	}
	rel, err := cloudRel(sess.Path)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		return nil, model.E(model.CodeParamInvalid, "上传目标不能是账号根")
	}
	if sess.Size < 0 {
		return nil, model.ErrSizeUnknown.WithMsg(
			"WebDAV 上传前必须知道文件大小（大小未知时先 Stat 本地文件）")
	}
	if sess.Plan.ChunkCount > 1 || (sess.Plan.Mode != model.PlanSingleShot && sess.Plan.ChunkCount > 0) {
		return nil, model.E(model.CodeDriverUnsupported,
			"WebDAV 不支持分片上传（plan.mode=%s, chunks=%d）",
			sess.Plan.Mode, sess.Plan.ChunkCount)
	}
	if r == nil && sess.Size > 0 {
		return nil, model.E(model.CodeParamInvalid, "上传内容为空但大小非零（size=%d）", sess.Size)
	}

	var factory func() (io.ReadCloser, error)
	if sess.Size > 0 {
		factory = func() (io.ReadCloser, error) {
			sr := io.NewSectionReader(r, 0, sess.Size)
			return io.NopCloser(&progressReader{r: sr, fn: sess.Progress}), nil
		}
	}
	hdr, err := cli.put(ctx, rel, sess.Size, factory)
	if err != nil {
		return nil, err
	}
	// 上传成功：父目录的枚举缓存必须失效，否则"刚上传的文件刷新看不到"
	//（正确性依赖这一步，不能等 TTL 自然过期）。目标若是覆盖已有的同名文件同理。
	d.invalidateDir(parentRel(rel))
	ent, statErr := cli.propfindOne(ctx, rel)
	if statErr != nil {
		// PUT 成功但 PROPFIND 暂时读不到（少数最终一致的实现）：
		// 用本地已知信息构造条目，绝不因为"元数据读不到"把成功的上传判失败。
		ent = &model.CloudEntry{
			Name:      baseName(rel),
			Size:      sess.Size,
			SizeKnown: true,
			Mtime:     d.now().UnixMilli(),
			CloudID:   rel,
		}
	}
	if ent.Hash == "" {
		if etag := trimETag(hdr.Get("ETag")); etag != "" {
			ent.Hash = etag
			ent.HashAlgo = "etag"
		}
	}
	return ent, nil
}

// Download 实现 driver.Driver：整文件（或区间）下载到 w。
func (d *Driver) Download(ctx context.Context, p model.CloudPath, w io.Writer, opts driver.DownloadOptions) error {
	cli, err := d.requireClient()
	if err != nil {
		return err
	}
	rel, err := cloudRel(p)
	if err != nil {
		return err
	}
	if w == nil {
		return model.E(model.CodeParamInvalid, "下载目标 Writer 不得为空")
	}
	rng := opts.Range
	if rng != nil && !rng.Valid() {
		return model.E(model.CodeParamOutOfRange, "非法区间: start=%d length=%d", rng.Start, rng.Length)
	}

	resp, err := cli.get(ctx, rel, rng)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	default:
		raw, _ := readBody(resp, 8<<10)
		return mapStatusError("GET", resp.StatusCode, resp.Header, raw)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()

	var reader io.Reader = resp.Body
	if rng != nil && rng.Valid() {
		if resp.StatusCode == http.StatusOK {
			// 服务器忽略 Range：自己跳过前 offset 字节，并记下降级。
			d.markDegraded(AspectRange,
				"服务端忽略了 Range 请求（回 200 全量 Body）",
				"断点续传退化为整文件重下；并发下载降为 1；预取与水合降级")
			if _, skipErr := io.CopyN(io.Discard, resp.Body, rng.Start); skipErr != nil {
				return model.Wrap(model.CodeNetReset, skipErr,
					"跳过 %d 字节失败（服务器忽略了 Range）", rng.Start)
			}
		}
		reader = io.LimitReader(resp.Body, rng.Length)
	}
	pw := &progressWriter{w: w, fn: opts.Progress}
	n, copyErr := io.Copy(pw, reader)
	if copyErr != nil {
		if ctx.Err() != nil {
			return normalizeCtxErr(ctx, copyErr)
		}
		return model.Wrap(model.CodeNetReset, copyErr, "下载中断（已接收 %d 字节）", n)
	}
	if opts.ExpectedSize > 0 && n != opts.ExpectedSize {
		return model.E(model.CodeNetReset,
			"下载字节数不符：期望 %d 实得 %d", opts.ExpectedSize, n)
	}
	return nil
}

// DownloadRange 实现 driver.Driver：区间读入内存（供挂载盘随机读使用）。
func (d *Driver) DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (int, error) {
	cli, err := d.requireClient()
	if err != nil {
		return 0, err
	}
	rel, err := cloudRel(p)
	if err != nil {
		return 0, err
	}
	if offset < 0 || length < 0 {
		return 0, model.E(model.CodeParamOutOfRange, "offset/length 不得为负")
	}
	if length == 0 {
		return 0, nil
	}
	if int64(len(dst)) < length {
		return 0, model.E(model.CodeParamOutOfRange,
			"目标缓冲 %d 字节小于请求长度 %d", len(dst), length)
	}

	resp, err := cli.get(ctx, rel, &model.ByteRange{Start: offset, Length: length})
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		// 服务器忽略 Range：跳过前 offset 字节后自取 length 字节。
		d.markDegraded(AspectRange,
			"服务端忽略了 Range 请求（回 200 全量 Body）",
			"随机读退化为整文件重下；断点续传失效；并发下载降为 1")
		if _, skipErr := io.CopyN(io.Discard, resp.Body, offset); skipErr != nil {
			return 0, model.Wrap(model.CodeNetReset, skipErr, "跳过 %d 字节失败", offset)
		}
	default:
		raw, _ := readBody(resp, 8<<10)
		return 0, mapStatusError("GET", resp.StatusCode, resp.Header, raw)
	}
	n, readErr := io.ReadFull(resp.Body, dst[:length])
	if readErr != nil {
		if ctx.Err() != nil {
			return n, normalizeCtxErr(ctx, readErr)
		}
		if readErr == io.ErrUnexpectedEOF || readErr == io.EOF {
			return n, model.E(model.CodeCloudBusinessUnmapped,
				"区间读取提前结束：期望 %d 实得 %d（offset=%d）", length, n, offset)
		}
		return n, model.Wrap(model.CodeNetReset, readErr, "区间读取失败（offset=%d）", offset)
	}
	return n, nil
}

// CreateUploadSession 实现 driver.Driver。
//
// WebDAV 没有服务端会话，这里返回一个"占位会话"：它的唯一用途是让上层
// 的断点续传状态机有东西可存（并记录 CloudPath/Size 以便重启后对齐）。
func (d *Driver) CreateUploadSession(ctx context.Context, p model.CloudPath, size int64, plan model.Plan) (model.UploadSessionData, error) {
	rel, err := cloudRel(p)
	if err != nil {
		return model.UploadSessionData{}, err
	}
	if rel == "" {
		return model.UploadSessionData{}, model.E(model.CodeParamInvalid, "上传目标不能是账号根")
	}
	now := d.now()
	return model.UploadSessionData{
		CloudPath:  rel,
		Size:       size,
		ChunkSize:  plan.ChunkSize,
		ChunkCount: plan.ChunkCount,
		UploadID:   uploadSessionID,
		CreatedAt:  now.UnixMilli(),
		ExpiresAt:  now.Add(24 * time.Hour).UnixMilli(),
	}, nil
}

// ResumeUploadSession 实现 driver.Driver。
//
// 恒返回 false：WebDAV 的 PUT 是原子操作，没有"已上传的分片"可复用，
// 断点续传在上传方向上退化为"整文件重传"。返回 false 而不是报错，
// 是为了让上层的状态机走"重启任务"分支而不是"任务失败"分支。
func (d *Driver) ResumeUploadSession(ctx context.Context, data model.UploadSessionData, p model.CloudPath, size int64) (bool, error) {
	return false, nil
}

// CompleteUpload 实现 driver.Driver。
//
// 因为 Upload 已经用一次 PUT 完成全部写入，这里没有"提交"动作可做；
// 返回一个由会话数据构造的条目，避免上层对 nil 做解引用。
func (d *Driver) CompleteUpload(ctx context.Context, data model.UploadSessionData) (*model.CloudEntry, error) {
	if data.CloudPath == "" {
		return nil, model.E(model.CodeParamInvalid, "上传会话缺少 CloudPath")
	}
	return &model.CloudEntry{
		Name:      baseName(data.CloudPath),
		Size:      data.Size,
		SizeKnown: data.Size >= 0,
		Mtime:     d.now().UnixMilli(),
		CloudID:   data.CloudPath,
	}, nil
}

// AbortUpload 实现 driver.Driver：无会话可弃，直接成功（幂等）。
func (d *Driver) AbortUpload(ctx context.Context, data model.UploadSessionData) error {
	return nil
}
