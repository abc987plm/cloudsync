// 本文件承载假驱动的"内容传输"方法（Upload/Download/DownloadRange/分片会话）。

package mock

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

func (d *Driver) Upload(ctx context.Context, sess driver.UploadSession, r io.ReaderAt) (*model.CloudEntry, error) {
	if err := d.inject(ctx, "Upload"); err != nil {
		return nil, err
	}
	if sess.Size < 0 {
		return nil, model.ErrSizeUnknown
	}
	buf := make([]byte, sess.Size)
	if sess.Size > 0 {
		if _, err := r.ReadAt(buf, 0); err != nil && err != io.EOF {
			return nil, model.Wrap(model.CodeLocalFileLocked, err, "读取源文件失败")
		}
	}
	d.ensureParents(sess.Path.RelPath)
	ent := &model.CloudEntry{
		Name: sess.Path.Base(), Size: sess.Size, SizeKnown: true,
		Mtime: d.now().UnixMilli(), CloudID: "id:" + sess.Path.RelPath,
	}
	d.mu.Lock()
	d.entries[sess.Path.RelPath] = &entry{ent: *ent, content: buf}
	d.mu.Unlock()
	return ent, nil
}

// Download 实现 driver.Driver。
func (d *Driver) Download(ctx context.Context, p model.CloudPath, w io.Writer, opts driver.DownloadOptions) error {
	if err := d.inject(ctx, "Download"); err != nil {
		return err
	}
	d.mu.RLock()
	e, ok := d.entries[p.RelPath]
	d.mu.RUnlock()
	if !ok {
		return model.E(model.CodeCloudNotFound, "mock: 不存在 %s", p.RelPath)
	}
	if e.ent.IsDir {
		return model.E(model.CodeParamCloudNotDir, "mock: %s 是目录", p.RelPath)
	}
	content := e.content
	if content == nil {
		content = make([]byte, e.ent.Size)
	}
	if opts.Range != nil {
		if !opts.Range.Valid() || opts.Range.End() > int64(len(content)) {
			return model.E(model.CodeParamOutOfRange, "mock: Range 越界")
		}
		content = content[opts.Range.Start:opts.Range.End()]
	}
	n, err := w.Write(content)
	if err != nil {
		return model.Wrap(model.CodeLocalDiskFull, err, "写入目标失败")
	}
	if opts.Progress != nil {
		opts.Progress(int64(n))
	}
	return nil
}

// DownloadRange 实现 driver.Driver。
func (d *Driver) DownloadRange(ctx context.Context, p model.CloudPath, offset, length int64, dst []byte) (int, error) {
	if err := d.inject(ctx, "DownloadRange"); err != nil {
		return 0, err
	}
	if !d.caps.SupportsRange {
		return 0, model.ErrUnsupported
	}
	d.mu.RLock()
	e, ok := d.entries[p.RelPath]
	d.mu.RUnlock()
	if !ok {
		return 0, model.E(model.CodeCloudNotFound, "mock: 不存在 %s", p.RelPath)
	}
	size := e.ent.Size
	if offset < 0 || offset > size || offset+length > size {
		return 0, model.E(model.CodeParamOutOfRange, "mock: 区间越界 offset=%d len=%d size=%d", offset, length, size)
	}
	if int64(len(dst)) < length {
		return 0, model.E(model.CodeParamOutOfRange, "mock: 目标缓冲过小")
	}
	if e.content != nil {
		copy(dst[:length], e.content[offset:offset+length])
	} else {
		for i := int64(0); i < length; i++ {
			dst[i] = 0
		}
	}
	return int(length), nil
}

// CreateUploadSession 实现 driver.Driver。
func (d *Driver) CreateUploadSession(ctx context.Context, p model.CloudPath, size int64, plan model.Plan) (model.UploadSessionData, error) {
	if err := d.inject(ctx, "CreateUploadSession"); err != nil {
		return model.UploadSessionData{}, err
	}
	if !d.caps.SupportsMultipart {
		return model.UploadSessionData{}, model.ErrUnsupported
	}
	id := fmt.Sprintf("sess-%d", d.now().UnixNano())
	data := model.UploadSessionData{
		CloudPath:  p.RelPath,
		Size:       size,
		ChunkSize:  plan.ChunkSize,
		ChunkCount: plan.ChunkCount,
		UploadID:   id,
		Parts:      map[int32]string{},
		CreatedAt:  d.now().UnixMilli(),
		ExpiresAt:  d.now().Add(time.Hour).UnixMilli(),
	}
	d.mu.Lock()
	d.sessions[id] = &session{data: data, parts: map[int32][]byte{}}
	d.mu.Unlock()
	return data, nil
}

// PutPart 实现 driver.PutParter。
func (d *Driver) PutPart(ctx context.Context, data model.UploadSessionData, partNo int32, offset int64, buf []byte) (string, error) {
	if err := d.inject(ctx, "PutPart"); err != nil {
		return "", err
	}
	d.mu.Lock()
	sess, ok := d.sessions[data.UploadID]
	if ok {
		sess.parts[partNo] = append([]byte(nil), buf...)
	}
	d.mu.Unlock()
	if !ok {
		return "", model.E(model.CodeCloudNotFound, "mock: 上传会话不存在 %s", data.UploadID)
	}
	return fmt.Sprintf("etag-%d", partNo), nil
}

// ResumeUploadSession 实现 driver.Driver。
func (d *Driver) ResumeUploadSession(ctx context.Context, data model.UploadSessionData, p model.CloudPath, size int64) (bool, error) {
	if err := d.inject(ctx, "ResumeUploadSession"); err != nil {
		return false, err
	}
	d.mu.RLock()
	sess, ok := d.sessions[data.UploadID]
	d.mu.RUnlock()
	if !ok {
		return false, nil
	}
	return sess.data.Size == size && sess.data.CloudPath == p.RelPath, nil
}

// CompleteUpload 实现 driver.Driver。
func (d *Driver) CompleteUpload(ctx context.Context, data model.UploadSessionData) (*model.CloudEntry, error) {
	if err := d.inject(ctx, "CompleteUpload"); err != nil {
		return nil, err
	}
	d.mu.Lock()
	sess, ok := d.sessions[data.UploadID]
	if ok {
		delete(d.sessions, data.UploadID)
	}
	d.mu.Unlock()
	if !ok {
		return nil, model.E(model.CodeCloudNotFound, "mock: 上传会话不存在 %s", data.UploadID)
	}
	total := 0
	for _, part := range sess.parts {
		total += len(part)
	}
	content := make([]byte, 0, total)
	for i := int32(0); i < sess.data.ChunkCount; i++ {
		content = append(content, sess.parts[i]...)
	}
	d.ensureParents(sess.data.CloudPath)
	ent := model.CloudEntry{
		Name: baseName(sess.data.CloudPath), Size: int64(len(content)), SizeKnown: true,
		Mtime: d.now().UnixMilli(), CloudID: "id:" + sess.data.CloudPath,
	}
	d.putEntry(sess.data.CloudPath, ent, content)
	return &ent, nil
}

// AbortUpload 实现 driver.Driver。
func (d *Driver) AbortUpload(ctx context.Context, data model.UploadSessionData) error {
	if err := d.inject(ctx, "AbortUpload"); err != nil {
		return err
	}
	d.mu.Lock()
	delete(d.sessions, data.UploadID)
	d.mu.Unlock()
	return nil
}

// FileCount 返回当前条目数（断言用）。
func (d *Driver) FileCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.entries)
}

// sessionCount 返回活跃上传会话数（断言用）。
func (d *Driver) sessionCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.sessions)
}

// joinRel 拼接账号内相对路径。
func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// 编译期断言。
var (
	_ driver.Driver    = (*Driver)(nil)
	_ driver.PutParter = (*Driver)(nil)
)
