// handlers_files.go：文件浏览与操作（T-09）。
//
// 上传用 raw body + ?path=（不走 multipart：浏览器 fetch 直接 PUT 文件流，
// 少一层编码；Content-Length 即文件大小，与暂存盘写入数严格校验）。

package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// handleListFiles GET /files?path=&cursor=&limit=。
func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	path, err := requirePath(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	page := model.Page{
		Cursor: queryParam(r, "cursor"),
		Limit:  queryInt(r, "limit", 200, 1000),
	}
	res, err := s.svc.ListFiles(r.Context(), path, page)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// 空集合契约统一在此处兜底：契约（openapi /files 的 entries）声明为
	// 数组，空目录必须是 [] 而非 null。各驱动实现（mock/webdav 等）构造
	// ListResult 时 Entries 可能为 nil，若不归一化会序列化成 "entries":null。
	// 把这条义务收敛到出口一处，避免 4 个驱动各自重复维护。
	if res == nil {
		res = &model.ListResult{Entries: []model.CloudEntry{}, Total: 0}
	}
	if res.Entries == nil {
		res.Entries = []model.CloudEntry{}
	}
	WriteOK(w, r, res)
}

// handleStatFile GET /files/stat?path=。
func (s *Server) handleStatFile(w http.ResponseWriter, r *http.Request) {
	path, err := requirePath(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	ent, err := s.svc.StatFile(r.Context(), path)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, ent)
}

// handleUpload POST /files/upload?path=（raw body）。
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	path, err := requirePath(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if r.Body == nil {
		WriteError(w, r, model.E(model.CodeParamInvalid, "请求体为空"))
		return
	}
	size := r.ContentLength
	taskID, err := s.svc.SpoolUpload(r.Context(), path, size, r.Body)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	writeJSONStatus(w, r, http.StatusAccepted, map[string]any{
		"taskId": taskID,
		"status": "queued",
	})
}

// handleDownload GET /files/download?path=（流式转发，浏览器"另存为"）。
//
// 注意：此端点不占传输队列（直接驱动流），适合小文件/预览；
// 大文件后台下载应走 POST /transfers 建任务。
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	path, err := requirePath(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// 先取元数据：404 在流开始前就要返回，否则浏览器会下载一个含错误 JSON 的文件。
	ent, err := s.svc.StatFile(r.Context(), path)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if ent.IsDir {
		WriteError(w, r, model.E(model.CodeParamCloudNotDir, "%s 是目录", path))
		return
	}

	// Stat 已完成（上方），404/目录错误在响应头之前返回；此处只管流式转发。
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if ent.Size >= 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", ent.Size))
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(
		`attachment; filename*=UTF-8''%s`, url.PathEscape(downloadName(path))))
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	_, err = s.svc.DownloadStream(r.Context(), path, newFlushWriter(w, flusher, canFlush))
	if err != nil {
		// 响应头已发出，只能断连（浏览器显示下载中断）。
		_ = err
	}
}

// downloadName 从虚拟路径取末段作为下载文件名。
func downloadName(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 && i+1 < len(path) {
		return path[i+1:]
	}
	return "download.bin"
}

// handleMkdir POST /files/mkdir（body: {"path": "..."}）。
func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Path == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 path 字段"))
		return
	}
	ent, err := s.svc.Mkdir(r.Context(), body.Path)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	writeJSONStatus(w, r, http.StatusCreated, ent)
}

// handleRename POST /files/rename（body: {"path": "...", "newName": "..."}）。
func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path    string `json:"path"`
		NewName string `json:"newName"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Path == "" || body.NewName == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 path 或 newName 字段"))
		return
	}
	if err := s.svc.RenameFile(r.Context(), body.Path, body.NewName); err != nil {
		WriteError(w, r, err)
		return
	}
	writeMsg(w, r, "已重命名")
}

// handleDeleteFile DELETE /files（body: {"path": "..."}）。
//
// 用 body 而不是查询参数：删除路径可能含特殊字符，且 DELETE 带 body 是
// openapi 1.3.0 已定义的形态。CSRF 头已在中间件强制。
func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Path == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 path 字段"))
		return
	}
	if err := s.svc.DeleteFile(r.Context(), body.Path); err != nil {
		WriteError(w, r, err)
		return
	}
	s.auditWrite(r, model.AuditFileDelete, body.Path, "single")
	w.WriteHeader(http.StatusNoContent)
}

// flushWriter 包装 http.ResponseWriter：每块写完就 flush（浏览器实时落盘）。
type flushWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	enabled bool
}

// newFlushWriter 构造。
func newFlushWriter(w http.ResponseWriter, f http.Flusher, enabled bool) *flushWriter {
	return &flushWriter{w: w, flusher: f, enabled: enabled}
}

// Write 实现 io.Writer。
func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.enabled && fw.flusher != nil && n > 0 {
		fw.flusher.Flush()
	}
	return n, err
}
